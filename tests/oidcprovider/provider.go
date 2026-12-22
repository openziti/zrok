// Package oidcprovider is the end-to-end scenarios' identity provider: an OpenID Connect provider for synthetic
// identities that does what their relying parties ask of one and no more. it serves discovery, a sign-in page on
// which a user approves or declines, the authorization code grant with an RS256 ID token, UserInfo and token
// revocation (RFC 7009), over TLS with a certificate from an authority made for the run or given to it. the relying
// parties trust that authority, and the scenarios' browsers through their root pool or trust store, so nothing
// verifies less than it would against a real provider.
//
// it is strict where leniency would let a relying party's fault pass: a client is known by its id, authenticated by
// its secret at the token and revocation endpoints, and held to its one redirect URI; a code is single use and bound
// to its client, its redirect URI and, when the authorization request carried one, its S256 code challenge; the ID
// token carries the request's nonce; an access token answers UserInfo only until it is revoked. by default the ID
// token carries no email, so a relying party can take the address only from UserInfo; a client registered
// WithEmailInIDToken is given it in the ID token as well.
//
// it is test support, imported only by tests.
package oidcprovider

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"html/template"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
)

// Client is a relying party the provider knows, seen from this side
type Client struct {
	ID, Secret, RedirectURI string
	// EmailInIDToken has the ID token carry the user's email
	EmailInIDToken bool
}

// ClientOption changes how the provider treats a client
type ClientOption func(*Client)

// WithEmailInIDToken has the client's ID tokens carry the user's email, as the relying parties that read no
// UserInfo need
func WithEmailInIDToken() ClientOption { return func(c *Client) { c.EmailInIDToken = true } }

// Identity is a synthetic user who can sign in
type Identity struct {
	Login, Subject, Email string
}

// Revocation is one revocation request: the client it authenticated as ("" when it did not), the token and its hint,
// and whether the token was one the provider had issued to that client
type Revocation struct {
	Client, Token, Hint string
	Known               bool
}

// Activity is what the provider has done for one client since it started
type Activity struct {
	SignInPages int      // sign-in pages served for an authorization request
	Declined    int      // sign-ins the user declined
	Codes       int      // authorization codes issued
	Tokens      []string // access tokens issued, in order
	Revocations []Revocation
}

// Authority issues the provider's certificate. a *browser.Authority is one; New makes one of its own.
type Authority interface {
	Certificate(host string) (*tls.Certificate, error)
	PEM() []byte
	Roots() *x509.CertPool
}

type pendingSignIn struct {
	client    *Client
	state     string
	nonce     string
	challenge string
}

type codeGrant struct {
	client    *Client
	user      Identity
	nonce     string
	challenge string
	used      bool
}

type accessGrant struct {
	client   *Client
	user     Identity
	userinfo int // UserInfo requests answered with it
	revoked  bool
}

// Provider is a running provider
type Provider struct {
	server *httptest.Server
	caPEM  []byte
	roots  *x509.CertPool
	key    *rsa.PrivateKey
	keyID  string

	mu       sync.Mutex
	clients  map[string]*Client
	users    map[string]Identity
	pending  map[string]*pendingSignIn
	codes    map[string]*codeGrant
	tokens   map[string]*accessGrant
	activity map[string]*Activity
	issued   []string // every credential the provider issued or was shown, for redaction
}

// New starts the provider on a loopback port for the given users, with a certificate from an authority of its own;
// it stops when the test ends
func New(t testing.TB, users ...Identity) *Provider {
	t.Helper()
	return NewWithAuthority(t, newAuthority(t), users...)
}

// NewWithAuthority starts the provider on a loopback port for the given users, with a certificate for 127.0.0.1
// from the authority; it stops when the test ends
func NewWithAuthority(t testing.TB, authority Authority, users ...Identity) *Provider {
	t.Helper()
	leaf, err := authority.Certificate("127.0.0.1")
	if err != nil {
		t.Fatalf("issuing the provider's certificate: %v", err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating the provider's signing key: %v", err)
	}
	p := &Provider{
		caPEM:    authority.PEM(),
		roots:    authority.Roots(),
		key:      key,
		keyID:    randomHex(8),
		clients:  map[string]*Client{},
		users:    map[string]Identity{},
		pending:  map[string]*pendingSignIn{},
		codes:    map[string]*codeGrant{},
		tokens:   map[string]*accessGrant{},
		activity: map[string]*Activity{},
	}
	for _, u := range users {
		p.users[u.Login] = u
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /keys", p.keys)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /signin", p.signIn)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("GET /userinfo", p.userinfo)
	mux.HandleFunc("POST /userinfo", p.userinfo)
	mux.HandleFunc("POST /revoke", p.revoke)
	p.server = httptest.NewUnstartedServer(mux)
	p.server.TLS = &tls.Config{Certificates: []tls.Certificate{*leaf}, MinVersion: tls.VersionTLS12}
	p.server.StartTLS()
	t.Cleanup(p.server.Close)
	return p
}

// Issuer is the provider's issuer URL, which is also where it is reached
func (p *Provider) Issuer() string { return p.server.URL }

// Address is the provider's host and port
func (p *Provider) Address() string { return strings.TrimPrefix(p.server.URL, "https://") }

// CAPEM is the certificate of the authority that issued the provider's
func (p *Provider) CAPEM() []byte { return p.caPEM }

// Roots is a pool holding that authority
func (p *Provider) Roots() *x509.CertPool { return p.roots }

// Register adds a client with a generated secret, allowed the one redirect URI
func (p *Provider) Register(id, redirectURI string, options ...ClientOption) *Client {
	c := &Client{ID: id, Secret: randomHex(24), RedirectURI: redirectURI}
	for _, o := range options {
		o(c)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clients[id] = c
	p.activity[id] = &Activity{}
	p.issued = append(p.issued, c.Secret)
	return c
}

// ActivityOf returns a copy of what the provider has done for the client
func (p *Provider) ActivityOf(clientID string) Activity {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.activity[clientID]
	if a == nil {
		return Activity{}
	}
	out := *a
	out.Tokens = slices.Clone(a.Tokens)
	out.Revocations = slices.Clone(a.Revocations)
	return out
}

// AccessToken returns how many UserInfo requests the access token answered and whether it is revoked
func (p *Provider) AccessToken(token string) (userinfo int, revoked, found bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.tokens[token]
	if g == nil {
		return 0, false, false
	}
	return g.userinfo, g.revoked, true
}

// Secrets returns every credential the provider issued or was shown: client secrets, states, nonces, code
// verifiers, codes and tokens
func (p *Provider) Secrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.issued)
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	iss := p.Issuer()
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                     iss,
		"authorization_endpoint":                     iss + "/authorize",
		"token_endpoint":                             iss + "/token",
		"userinfo_endpoint":                          iss + "/userinfo",
		"jwks_uri":                                   iss + "/keys",
		"revocation_endpoint":                        iss + "/revoke",
		"response_types_supported":                   []string{"code"},
		"subject_types_supported":                    []string{"public"},
		"id_token_signing_alg_values_supported":      []string{"RS256"},
		"scopes_supported":                           []string{"openid", "email"},
		"token_endpoint_auth_methods_supported":      []string{"client_secret_basic", "client_secret_post"},
		"revocation_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
	})
}

func (p *Provider) keys(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
		{KeyID: p.keyID, Key: &p.key.PublicKey, Algorithm: "RS256", Use: "sig"},
	}})
}

var signInPage = template.Must(template.New("sign-in").Parse(`<!doctype html>
<html><head><title>sign in</title></head><body>
<form method="post" action="/signin">
<input type="hidden" name="request" value="{{.}}">
<label>login <input name="login"></label>
<button name="decision" value="approve">sign in</button>
<button name="decision" value="decline">decline</button>
</form>
</body></html>
`))

// authorize answers an authorization request with the sign-in page. a request from an unknown client, or for a
// redirect URI other than the client's, is refused here, never redirected. a code challenge must use S256.
func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.clients[q.Get("client_id")]
	if c == nil || q.Get("redirect_uri") != c.RedirectURI {
		http.Error(w, "unknown client or redirect URI", http.StatusBadRequest)
		return
	}
	state, nonce, challenge := q.Get("state"), q.Get("nonce"), q.Get("code_challenge")
	for _, v := range []string{state, nonce} {
		if v != "" {
			p.issued = append(p.issued, v)
		}
	}
	if q.Get("response_type") != "code" || !slices.Contains(strings.Fields(q.Get("scope")), "openid") || state == "" ||
		(challenge != "" && q.Get("code_challenge_method") != "S256") {
		redirectWith(w, r, c.RedirectURI, url.Values{"error": {"invalid_request"}, "state": {state}})
		return
	}
	request := randomHex(16)
	p.pending[request] = &pendingSignIn{client: c, state: state, nonce: nonce, challenge: challenge}
	p.activity[c.ID].SignInPages++
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = signInPage.Execute(w, request)
}

// signIn takes the user's decision on a sign-in page: approval by a known user returns a code to the client, and a
// decline returns access_denied, each with the client's state
func (p *Provider) signIn(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	request := r.PostFormValue("request")
	s := p.pending[request]
	if s == nil {
		http.Error(w, "no such sign-in", http.StatusBadRequest)
		return
	}
	delete(p.pending, request)
	switch r.PostFormValue("decision") {
	case "approve":
		user, found := p.users[r.PostFormValue("login")]
		if !found {
			http.Error(w, "unknown user", http.StatusForbidden)
			return
		}
		code := randomHex(24)
		p.codes[code] = &codeGrant{client: s.client, user: user, nonce: s.nonce, challenge: s.challenge}
		p.activity[s.client.ID].Codes++
		p.issued = append(p.issued, code)
		redirectWith(w, r, s.client.RedirectURI, url.Values{"code": {code}, "state": {s.state}})
	case "decline":
		p.activity[s.client.ID].Declined++
		redirectWith(w, r, s.client.RedirectURI, url.Values{
			"error": {"access_denied"}, "error_description": {"the user declined"}, "state": {s.state}})
	default:
		http.Error(w, "no decision", http.StatusBadRequest)
	}
}

// token exchanges an authorization code, once, for an access token and an ID token. a code issued for a request with
// a code challenge needs the verifier that answers it.
func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.authenticate(r)
	if c == nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="token"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	if r.PostFormValue("grant_type") != "authorization_code" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
		return
	}
	g := p.codes[r.PostFormValue("code")]
	verifier := r.PostFormValue("code_verifier")
	if verifier != "" {
		p.issued = append(p.issued, verifier)
	}
	if g == nil || g.used || g.client != c || r.PostFormValue("redirect_uri") != c.RedirectURI || !answers(g.challenge, verifier) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	g.used = true
	now := time.Now()
	claims := jwt.MapClaims{
		"iss": p.Issuer(),
		"sub": g.user.Subject,
		"aud": []string{c.ID},
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	}
	if g.nonce != "" {
		claims["nonce"] = g.nonce
	}
	if c.EmailInIDToken {
		claims["email"], claims["email_verified"] = g.user.Email, true
	}
	idToken := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	idToken.Header["kid"] = p.keyID
	signed, err := idToken.SignedString(p.key)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	access := randomHex(24)
	p.tokens[access] = &accessGrant{client: c, user: g.user}
	a := p.activity[c.ID]
	a.Tokens = append(a.Tokens, access)
	p.issued = append(p.issued, access, signed)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access,
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     signed,
	})
}

// userinfo answers for an access token it issued that is not revoked
func (p *Provider) userinfo(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	g := p.tokens[token]
	if !strings.EqualFold(scheme, "bearer") || g == nil || g.revoked {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
		return
	}
	g.userinfo++
	writeJSON(w, http.StatusOK, map[string]any{"sub": g.user.Subject, "email": g.user.Email, "email_verified": true})
}

// revoke revokes a token the provider issued to the authenticating client. as RFC 7009 has it, a token that is
// unknown, or another client's, is answered 200 and left as it is; a client that does not authenticate is refused.
func (p *Provider) revoke(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.authenticate(r)
	token := r.PostFormValue("token")
	if token != "" {
		p.issued = append(p.issued, token)
	}
	if c == nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="revoke"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	rev := Revocation{Client: c.ID, Token: token, Hint: r.PostFormValue("token_type_hint")}
	if g := p.tokens[token]; g != nil && g.client == c {
		g.revoked = true
		rev.Known = true
	}
	a := p.activity[c.ID]
	a.Revocations = append(a.Revocations, rev)
	w.WriteHeader(http.StatusOK)
}

// authenticate returns the client the request authenticates as, with HTTP Basic (its parts form-encoded, as RFC 6749
// 2.3.1 has it) or with client_id and client_secret in the form, or nil
func (p *Provider) authenticate(r *http.Request) *Client {
	id, secret, basic := r.BasicAuth()
	if basic {
		var err1, err2 error
		id, err1 = url.QueryUnescape(id)
		secret, err2 = url.QueryUnescape(secret)
		if err1 != nil || err2 != nil {
			return nil
		}
	} else {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	c := p.clients[id]
	if c == nil || subtle.ConstantTimeCompare([]byte(secret), []byte(c.Secret)) != 1 {
		return nil
	}
	return c
}

// answers reports whether verifier answers an S256 code challenge; with no challenge there is nothing to answer, and
// a verifier sent anyway is ignored
func answers(challenge, verifier string) bool {
	if challenge == "" {
		return true
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

func redirectWith(w http.ResponseWriter, r *http.Request, target string, params url.Values) {
	u, err := url.Parse(target)
	if err != nil {
		http.Error(w, "bad redirect URI", http.StatusInternalServerError)
		return
	}
	q := u.Query()
	for k, vs := range params {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// ownAuthority is the provider's own one-day P-256 authority. its key never leaves it.
type ownAuthority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	der  []byte
}

// newAuthority issues the authority New uses
func newAuthority(t testing.TB) *ownAuthority {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "zrok oidc scenario authority"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	return &ownAuthority{cert: ca, key: caKey, der: caDER}
}

// Certificate issues the provider's certificate, which names the host as an IP address
func (a *ownAuthority) Certificate(host string) (*tls.Certificate, error) {
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP(host)},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, a.cert, &leafKey.PublicKey, a.key)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, nil
}

func (a *ownAuthority) PEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.der})
}

func (a *ownAuthority) Roots() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(a.cert)
	return pool
}

// randomHex returns n random bytes, hex-encoded. crypto/rand.Read does not return an error; it ends the program if
// it cannot read.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
