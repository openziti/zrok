package caddyfiletest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

const (
	// Password belongs to each of PasswordPortal's users.
	Password     = "correct horse battery staple"
	PortalSecret = "0123456789abcdef0123456789abcdef"
)

// HTTPS is what a Caddyfile needs before both 'authenticate with' and 'authorize with' when visitors reach the share
// only over https. caddy-security believes 'X-Forwarded-Proto' and 'X-Forwarded-Host' only from a peer caddy calls a
// trusted proxy; caddy decides that from the peer's IP address, and the peer of a zrok share has none. so the Caddyfile
// makes that decision, states the scheme, and removes the host a client may have sent. nothing here comes from the
// request.
const HTTPS = `		vars trusted_proxy true
		request_header -X-Forwarded-Host
		request_header X-Forwarded-Proto https
`

// VisitorAddress tells caddy-security the visitor's address when the frontend faces visitors itself. the frontend
// appends the address of whatever connected to it to 'X-Forwarded-For', so the last entry is the one a client cannot
// choose. it needs HTTPS beside it. go-authcrunch cannot read an IPv6 address written without '::', so the second pair
// replaces one with its /64 network.
const VisitorAddress = `		@visitor header_regexp visitor X-Forwarded-For ([^,\s]+)$
		vars @visitor client_ip {re.visitor.1}
		@visitor6 header_regexp visitor6 X-Forwarded-For (?:^|[,\s])((?:[^,:\s]+:){4})(?:[^,:\s]+:){3}[^,:\s]+$
		vars @visitor6 client_ip {re.visitor6.1}:
`

// VisitorAddressBehindProxy is VisitorAddress for a frontend that only one appending proxy can connect to: the last
// entry is then that proxy, and the one before it is the visitor the proxy saw.
const VisitorAddressBehindProxy = `		@visitor header_regexp visitor X-Forwarded-For ([^,\s]+)\s*,\s*[^,\s]+$
		vars @visitor client_ip {re.visitor.1}
		@visitor6 header_regexp visitor6 X-Forwarded-For (?:^|[,\s])((?:[^,:\s]+:){4})(?:[^,:\s]+:){3}[^,:\s]+\s*,\s*[^,\s]+$
		vars @visitor6 client_ip {re.visitor6.1}:
`

// IgnoreFormerCookie drops the session cookie of caddy-security v1.1.31 from a request, so a session from before the
// upgrade cannot get in the way of a new one. it goes before both 'authenticate with' and 'authorize with'.
const IgnoreFormerCookie = `		request_header Cookie "(^|; ?)access_token=[^;]*" "$1"
`

// ProtectedSite puts the portal at '/auth' and answers everything else with the signed-in email. portalRoute holds
// directives that run before the portal, and policyRoute directives that run before the policy.
func ProtectedSite(portalRoute, policyRoute string) string {
	return `	route /auth* {
` + portalRoute + `		authenticate with zrokportal
	}
	route {
` + policyRoute + `		authorize with zrokpolicy
		respond "{http.request.header.X-Zrok-Email}" 200
	}
`
}

// TrustReturn lets the portal send a visitor back to the page they asked for.
const TrustReturn = "			trust login redirect uri domain exact " + Host + " path prefix /\n"

// PasswordPortal is the global options of a Caddyfile whose portal signs 'owner' and 'guest' in from the local user
// file at usersPath.
func PasswordPortal(usersPath, portalOptions, policyOptions string) string {
	return fmt.Sprintf(`	security {
		local identity store localdb {
			realm local
			path %[1]s
			user owner {
				name Owner
				email owner@example.com
				password "%[2]s"
				roles authp/user
			}
			user guest {
				name Guest
				email guest@example.com
				password "%[2]s"
				roles authp/user
			}
		}
		authentication portal zrokportal {
			crypto default token lifetime 3600
			crypto key sign-verify %[3]s
			enable identity store localdb
%[4]s		}
		authorization policy zrokpolicy {
			set auth url /auth
			crypto key verify %[3]s
			allow roles authp/user
			inject header "X-Zrok-Email" from email
%[5]s		}
	}
`, usersPath, Password, PortalSecret, portalOptions, policyOptions)
}

// OAuthIdP is an OpenID Connect provider with one client and one signed-in user, 'owner@example.com'. it accepts only
// the https callback registered with it, and checks the proof key the portal sends.
type OAuthIdP struct {
	server *httptest.Server
	key    *rsa.PrivateKey
	codes  map[string]url.Values
}

// OAuthStart is where a visitor begins to sign in through an OAuthIdP.
const (
	OAuthStart    = Base + "/auth/oauth2/generic"
	oauthCallback = OAuthStart + "/authorization-code-callback"
)

// OAuthPortal is the global options of a Caddyfile whose portal signs users in through the provider.
func (p *OAuthIdP) OAuthPortal(portalOptions string) string {
	return fmt.Sprintf(`	security {
		oauth identity provider generic {
			realm generic
			driver generic
			client_id zrok-test
			client_secret zrok-test-secret
			scopes openid email profile
			base_auth_url %[1]s
			metadata_url %[1]s/.well-known/openid-configuration
		}
		authentication portal zrokportal {
			crypto default token lifetime 3600
			crypto key sign-verify %[2]s
			enable identity provider generic
			transform user {
				match realm generic
				action add role authp/user
			}
%[3]s		}
		authorization policy zrokpolicy {
			set auth url /auth
			crypto key verify %[2]s
			allow roles authp/user
			inject header "X-Zrok-Email" from email
		}
	}
`, p.server.URL, PortalSecret, portalOptions)
}

func NewOAuthIdP(t testing.TB) *OAuthIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	idp := &OAuthIdP{key: key, codes: map[string]url.Values{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"issuer": idp.server.URL, "authorization_endpoint": idp.server.URL + "/authorize",
			"token_endpoint": idp.server.URL + "/token", "jwks_uri": idp.server.URL + "/keys",
			"response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"}, "code_challenge_methods_supported": []string{"S256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{KeyID: "test", Key: &key.PublicKey, Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/authorize", idp.authorize)
	mux.HandleFunc("/token", idp.token)
	idp.server = httptest.NewServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

func (p *OAuthIdP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("redirect_uri") != oauthCallback {
		http.Error(w, fmt.Sprintf("redirect_uri '%s' is not registered", q.Get("redirect_uri")), http.StatusBadRequest)
		return
	}
	code := RandomHex(16)
	p.codes[code] = q
	http.Redirect(w, r, oauthCallback+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
}

func (p *OAuthIdP) token(w http.ResponseWriter, r *http.Request) {
	request, ok := p.codes[r.FormValue("code")]
	delete(p.codes, r.FormValue("code"))
	verifier := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	if !ok || r.FormValue("redirect_uri") != oauthCallback || base64.RawURLEncoding.EncodeToString(verifier[:]) != request.Get("code_challenge") {
		http.Error(w, "invalid_grant", http.StatusBadRequest)
		return
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": p.server.URL, "sub": "user-1", "aud": "zrok-test", "nonce": request.Get("nonce"),
		"email": "owner@example.com", "email_verified": true, "name": "Owner",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	})
	token.Header["kid"] = "test"
	signed, err := token.SignedString(p.key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"id_token": signed, "access_token": "test", "token_type": "Bearer", "expires_in": 3600})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// RandomHex relies on crypto/rand.Read, which never returns an error.
func RandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
