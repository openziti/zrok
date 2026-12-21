//go:build linux

package oidcscenario

// the scenario's identity provider: an OpenID Connect provider for synthetic identities that does what zrok's
// frontends ask of one and no more. it serves discovery, a sign-in page on which a user approves or declines, the
// authorization code grant with an RS256 ID token, UserInfo and token revocation (RFC 7009), over TLS with a
// certificate from an authority made for the run. the frontends trust that authority through SSL_CERT_FILE and the
// scenario's browser through its root pool, so nothing verifies less than it would against a real provider.
//
// it is strict where leniency would let a frontend's fault pass: a client is known by its id, authenticated by its
// secret at the token and revocation endpoints, and held to its one redirect URI; a code is single use and bound to
// its client and redirect URI; an access token answers UserInfo only until it is revoked. the ID token carries no
// email, so the frontends can take the address only from UserInfo, as they do.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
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

// oidcClient is a relying party the provider knows: one frontend's OIDC provider configuration, seen from this side
type oidcClient struct {
	id, secret, redirectURI string
}

// identity is a synthetic user who can sign in
type identity struct {
	login, subject, email string
}

// revocation is one revocation request: the client it authenticated as ("" when it did not), the token and its hint,
// and whether the token was one the provider had issued to that client
type revocation struct {
	client, token, hint string
	known               bool
}

// activity is what the provider has done for one client since it started
type activity struct {
	signInPages int      // sign-in pages served for an authorization request
	declined    int      // sign-ins the user declined
	codes       int      // authorization codes issued
	tokens      []string // access tokens issued, in order
	revocations []revocation
}

type pendingSignIn struct {
	client *oidcClient
	state  string
}

type codeGrant struct {
	client *oidcClient
	user   identity
	used   bool
}

type accessGrant struct {
	client   *oidcClient
	user     identity
	userinfo int // UserInfo requests answered with it
	revoked  bool
}

type provider struct {
	server *httptest.Server
	caPEM  []byte
	roots  *x509.CertPool
	key    *rsa.PrivateKey
	keyID  string

	mu       sync.Mutex
	clients  map[string]*oidcClient
	users    map[string]identity
	pending  map[string]*pendingSignIn
	codes    map[string]*codeGrant
	tokens   map[string]*accessGrant
	activity map[string]*activity
	issued   []string // every credential the provider issued or was shown, for redaction
}

// newProvider starts the provider on a loopback port for the given users; it stops when the test ends
func newProvider(t *testing.T, users ...identity) *provider {
	t.Helper()
	caPEM, leaf := newAuthority(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating the provider's signing key: %v", err)
	}
	p := &provider{
		caPEM:    caPEM,
		roots:    x509.NewCertPool(),
		key:      key,
		keyID:    randomHex(8),
		clients:  map[string]*oidcClient{},
		users:    map[string]identity{},
		pending:  map[string]*pendingSignIn{},
		codes:    map[string]*codeGrant{},
		tokens:   map[string]*accessGrant{},
		activity: map[string]*activity{},
	}
	if !p.roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("the provider's authority does not parse")
	}
	for _, u := range users {
		p.users[u.login] = u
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
	p.server.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS12}
	p.server.StartTLS()
	t.Cleanup(p.server.Close)
	return p
}

// issuer is the provider's issuer URL, which is also where it is reached
func (p *provider) issuer() string { return p.server.URL }

// address is the provider's host and port
func (p *provider) address() string { return strings.TrimPrefix(p.server.URL, "https://") }

// register adds a client with a generated secret, allowed the one redirect URI
func (p *provider) register(id, redirectURI string) *oidcClient {
	c := &oidcClient{id: id, secret: randomHex(24), redirectURI: redirectURI}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clients[id] = c
	p.activity[id] = &activity{}
	p.issued = append(p.issued, c.secret)
	return c
}

// activityOf returns a copy of what the provider has done for the client
func (p *provider) activityOf(clientID string) activity {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.activity[clientID]
	if a == nil {
		return activity{}
	}
	out := *a
	out.tokens = slices.Clone(a.tokens)
	out.revocations = slices.Clone(a.revocations)
	return out
}

// accessToken returns how many UserInfo requests the access token answered and whether it is revoked
func (p *provider) accessToken(token string) (userinfo int, revoked, found bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.tokens[token]
	if g == nil {
		return 0, false, false
	}
	return g.userinfo, g.revoked, true
}

// secrets returns every credential the provider issued or was shown: client secrets, states, codes and tokens
func (p *provider) secrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.issued)
}

func (p *provider) discovery(w http.ResponseWriter, _ *http.Request) {
	iss := p.issuer()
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

func (p *provider) keys(w http.ResponseWriter, _ *http.Request) {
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
// redirect URI other than the client's, is refused here, never redirected.
func (p *provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.clients[q.Get("client_id")]
	if c == nil || q.Get("redirect_uri") != c.redirectURI {
		http.Error(w, "unknown client or redirect URI", http.StatusBadRequest)
		return
	}
	state := q.Get("state")
	if state != "" {
		p.issued = append(p.issued, state)
	}
	if q.Get("response_type") != "code" || !slices.Contains(strings.Fields(q.Get("scope")), "openid") || state == "" {
		redirectWith(w, r, c.redirectURI, url.Values{"error": {"invalid_request"}, "state": {state}})
		return
	}
	request := randomHex(16)
	p.pending[request] = &pendingSignIn{client: c, state: state}
	p.activity[c.id].signInPages++
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = signInPage.Execute(w, request)
}

// signIn takes the user's decision on a sign-in page: approval by a known user returns a code to the client, and a
// decline returns access_denied, each with the client's state
func (p *provider) signIn(w http.ResponseWriter, r *http.Request) {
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
		p.codes[code] = &codeGrant{client: s.client, user: user}
		p.activity[s.client.id].codes++
		p.issued = append(p.issued, code)
		redirectWith(w, r, s.client.redirectURI, url.Values{"code": {code}, "state": {s.state}})
	case "decline":
		p.activity[s.client.id].declined++
		redirectWith(w, r, s.client.redirectURI, url.Values{
			"error": {"access_denied"}, "error_description": {"the user declined"}, "state": {s.state}})
	default:
		http.Error(w, "no decision", http.StatusBadRequest)
	}
}

// token exchanges an authorization code, once, for an access token and an ID token
func (p *provider) token(w http.ResponseWriter, r *http.Request) {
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
	if g == nil || g.used || g.client != c || r.PostFormValue("redirect_uri") != c.redirectURI {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	g.used = true
	now := time.Now()
	idToken := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer:    p.issuer(),
		Subject:   g.user.subject,
		Audience:  jwt.ClaimStrings{c.id},
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
	})
	idToken.Header["kid"] = p.keyID
	signed, err := idToken.SignedString(p.key)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	access := randomHex(24)
	p.tokens[access] = &accessGrant{client: c, user: g.user}
	a := p.activity[c.id]
	a.tokens = append(a.tokens, access)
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
func (p *provider) userinfo(w http.ResponseWriter, r *http.Request) {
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
	writeJSON(w, http.StatusOK, map[string]any{"sub": g.user.subject, "email": g.user.email, "email_verified": true})
}

// revoke revokes a token the provider issued to the authenticating client. as RFC 7009 has it, a token that is
// unknown, or another client's, is answered 200 and left as it is; a client that does not authenticate is refused.
func (p *provider) revoke(w http.ResponseWriter, r *http.Request) {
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
	rev := revocation{client: c.id, token: token, hint: r.PostFormValue("token_type_hint")}
	if g := p.tokens[token]; g != nil && g.client == c {
		g.revoked = true
		rev.known = true
	}
	a := p.activity[c.id]
	a.revocations = append(a.revocations, rev)
	w.WriteHeader(http.StatusOK)
}

// authenticate returns the client the request authenticates as, with HTTP Basic (its parts form-encoded, as RFC 6749
// 2.3.1 has it) or with client_id and client_secret in the form, or nil
func (p *provider) authenticate(r *http.Request) *oidcClient {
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
	if c == nil || subtle.ConstantTimeCompare([]byte(secret), []byte(c.secret)) != 1 {
		return nil
	}
	return c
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

// newAuthority issues a one-day P-256 authority and, from it, the provider's certificate for 127.0.0.1. the
// authority's key never leaves this function.
func newAuthority(t *testing.T) ([]byte, tls.Certificate) {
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
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}

// randomHex returns n random bytes, hex-encoded. crypto/rand.Read does not return an error; it ends the program if
// it cannot read.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
