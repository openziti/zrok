package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/openziti/zrok/v2/internal/caddyfiletest"
	"github.com/openziti/zrok/v2/internal/zititest"
	"github.com/stretchr/testify/require"
)

const portalHTTPS = caddyfiletest.HTTPS

// startPasswordPortal shares a Caddyfile whose portal signs 'owner' and 'guest' in by password, behind a proxy that
// terminates TLS. directives run before both the portal and the policy.
func startPasswordPortal(t *testing.T, portalOptions, policyOptions, directives string) *caddyfiletest.Share {
	t.Helper()
	global := caddyfiletest.PasswordPortal(filepath.Join(t.TempDir(), "users.json"), portalOptions, policyOptions)
	return caddyfiletest.Start(t, caddyfileShare, caddyfiletest.TLSProxy, global, caddyfiletest.ProtectedSite(directives, directives))
}

func signIn(t *testing.T, visitor *caddyfiletest.Visitor, user string) {
	t.Helper()
	visitor.Follow(t, visitor.SubmitPassword(t, user, caddyfiletest.Password))
	require.Equal(t, user+"@example.com", visitor.SignedInAs(t))
}

func TestCaddyfileSignIn(t *testing.T) { caddyfiletest.SignIn(t, caddyfileShare) }

func TestCaddyfileThrottling(t *testing.T) { caddyfiletest.Throttling(t, caddyfileShare) }

// TestCaddyfilePortalSample covers the sample Caddyfile for share owners, with a web service behind it.
func TestCaddyfilePortalSample(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("service " + r.URL.String()))
	}))
	defer service.Close()
	raw, err := os.ReadFile("../../etc/caddy/authentication_portal.Caddyfile")
	require.NoError(t, err)
	t.Setenv("ZROK_PORTAL_KEY", caddyfiletest.PortalSecret)
	t.Setenv("ZROK_PORTAL_PASSWORD", caddyfiletest.Password)
	t.Setenv("ZROK_PORTAL_USERS", filepath.Join(t.TempDir(), "users.json"))
	share := caddyfiletest.StartFile(t, caddyfileShare, caddyfiletest.DirectTLS, strings.Replace(string(raw), "127.0.0.1:3000", service.Listener.Addr().String(), 1))

	for range 5 {
		require.Equal(t, http.StatusUnauthorized, share.VisitorFrom(t, "203.0.113.9").SubmitPassword(t, "owner", "not the password").StatusCode)
	}
	require.Equal(t, http.StatusTooManyRequests, share.VisitorFrom(t, "203.0.113.9").SubmitPassword(t, "owner", caddyfiletest.Password).StatusCode)

	visitor := share.Visitor(t)
	login, _ := visitor.Follow(t, visitor.Open(t, caddyfiletest.Base+"/page?a=1"))
	require.Equal(t, http.StatusOK, login.StatusCode)
	page, _ := visitor.Follow(t, visitor.SubmitPassword(t, "owner", caddyfiletest.Password))
	require.Equal(t, "service /page?a=1", page.Text)
}

// TestCaddyfilePortalWithoutHTTPS covers a Caddyfile that does not state the scheme everywhere. password sign-in then
// passes through http addresses, and works only where something on port 80 redirects to https.
func TestCaddyfilePortalWithoutHTTPS(t *testing.T) {
	for _, tc := range []struct{ name, portalRoute, hop string }{
		{"nowhere", "", "http://" + caddyfiletest.Host + "/auth/login"},
		// the policy writes the address of the page the portal returns the visitor to.
		{"stated to the portal only", portalHTTPS, "http://" + caddyfiletest.Host + "/private"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global := caddyfiletest.PasswordPortal(filepath.Join(t.TempDir(), "users.json"), caddyfiletest.TrustReturn, "")
			share := caddyfiletest.Start(t, caddyfileShare, caddyfiletest.TLSProxy, global, caddyfiletest.ProtectedSite(tc.portalRoute, ""))
			share.RedirectHTTP(t)
			visitor := share.Visitor(t)
			login, hops := visitor.Follow(t, visitor.Open(t, caddyfiletest.Base+"/private"))
			require.Equal(t, http.StatusOK, login.StatusCode)
			require.Equal(t, http.StatusUnauthorized, visitor.SubmitPassword(t, "owner", "not the password").StatusCode)

			landing, more := visitor.Follow(t, visitor.SubmitPassword(t, "owner", caddyfiletest.Password))
			require.Equal(t, http.StatusOK, landing.StatusCode)
			require.Contains(t, withoutQueries(t, append(hops, more...)), tc.hop)
			require.Equal(t, "owner@example.com", visitor.SignedInAs(t))
		})
	}
}

func withoutQueries(t *testing.T, addresses []string) []string {
	t.Helper()
	var out []string
	for _, address := range addresses {
		u, err := url.Parse(address)
		require.NoError(t, err)
		u.RawQuery = ""
		out = append(out, u.String())
	}
	return out
}

// TestCaddyfilePortalOAuthWithoutHTTPS covers a provider that accepts only the https address registered with it, when
// the Caddyfile does not state the scheme.
func TestCaddyfilePortalOAuthWithoutHTTPS(t *testing.T) {
	idp := caddyfiletest.NewOAuthIdP(t)
	share := caddyfiletest.Start(t, caddyfileShare, caddyfiletest.TLSProxy, idp.OAuthPortal(""), caddyfiletest.ProtectedSite("", ""))
	share.RedirectHTTP(t)
	visitor := share.Visitor(t)
	authorize := visitor.Open(t, caddyfiletest.OAuthStart)
	require.Equal(t, http.StatusFound, authorize.StatusCode)
	refused := visitor.Open(t, authorize.Header.Get("Location"))
	require.Equal(t, http.StatusBadRequest, refused.StatusCode)
	require.Equal(t, "redirect_uri 'http://"+caddyfiletest.Host+"/auth/oauth2/generic/authorization-code-callback' is not registered\n", refused.Text)
}

// TestCaddyfilePortalCookieNames covers the name of the portal's session cookie and the names a policy accepts.
func TestCaddyfilePortalCookieNames(t *testing.T) {
	for _, tc := range []struct {
		name, portalOptions, issued string
		accepted                    []string
	}{
		{"default", "", "AUTHP_ACCESS_TOKEN", []string{"AUTHP_ACCESS_TOKEN", "access_token"}},
		// a Caddyfile whose other parts read 'access_token' keeps that name.
		{"former", "			cookie access token name access_token\n", "access_token", []string{"access_token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			share := startPasswordPortal(t, tc.portalOptions, "", portalHTTPS)
			visitor := share.Visitor(t)
			signIn(t, visitor, "owner")
			u, err := url.Parse(caddyfiletest.Base + "/")
			require.NoError(t, err)
			token := caddyfiletest.FindCookie(visitor.Jar.Cookies(u), tc.issued)
			require.NotNil(t, token, "no '%s' cookie", tc.issued)

			accepts := func(name string) bool {
				other := share.Visitor(t)
				other.SetCookie(u.String(), &http.Cookie{Name: name, Value: token.Value, Path: "/", Secure: true})
				return other.SignedInAs(t) != ""
			}
			for _, name := range tc.accepted {
				require.True(t, accepts(name), name)
			}
			require.False(t, accepts("another_token"))
		})
	}
}

// TestCaddyfilePortalFormerCookie covers a visitor whose browser holds a session cookie of caddy-security v1.1.31,
// 'access_token', where the Caddyfile drops it: the visitor signs in once more, and stays signed in.
func TestCaddyfilePortalFormerCookie(t *testing.T) {
	share := startPasswordPortal(t, "", "", portalHTTPS+caddyfiletest.IgnoreFormerCookie)
	for name, expires := range map[string]time.Duration{"valid": time.Hour, "expired": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			former, err := jwt.NewWithClaims(jwt.SigningMethodHS512, jwt.MapClaims{
				"email": "owner@example.com", "exp": time.Now().Add(expires).Unix(), "iat": time.Now().Add(-2 * time.Hour).Unix(),
				"iss": caddyfiletest.Base + "/auth/login", "origin": "local", "roles": []string{"authp/user"}, "sub": "owner",
			}).SignedString([]byte(caddyfiletest.PortalSecret))
			require.NoError(t, err)
			visitor := share.Visitor(t)
			visitor.SetCookie(caddyfiletest.Base+"/", &http.Cookie{Name: "access_token", Value: former, Path: "/", Secure: true})
			require.Empty(t, visitor.SignedInAs(t))
			signIn(t, visitor, "guest")
		})
	}
}

// TestCaddyfilePortalReadsFormerUserFile covers a local user file written by caddy-security v1.1.31: it loads, and its
// bcrypt password hash still signs the user in. the password in the Caddyfile differs, so only the stored hash can
// accept this one.
func TestCaddyfilePortalReadsFormerUserFile(t *testing.T) {
	const formerPassword = "My@Password123"
	users, err := os.ReadFile("testdata/caddy-security-v1.1.31-users.json")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "users.json")
	require.NoError(t, os.WriteFile(path, users, 0600))

	share := caddyfiletest.Start(t, caddyfileShare, caddyfiletest.TLSProxy, caddyfiletest.PasswordPortal(path, "", ""), caddyfiletest.ProtectedSite(portalHTTPS, portalHTTPS))
	visitor := share.Visitor(t)
	visitor.Follow(t, visitor.SubmitPassword(t, "owner", formerPassword))
	require.Equal(t, "owner@example.com", visitor.SignedInAs(t))
}

// TestCaddyfilePortalSharedThrottling covers the portal's limit on failed passwords where it cannot tell visitors
// apart. five wrong passwords from anyone then keep everyone, whatever their address and user name, from signing in by
// password for five minutes.
func TestCaddyfilePortalSharedThrottling(t *testing.T) {
	// anonymous is a frontend that does not say who its visitors are.
	anonymous := caddyfiletest.Kind{Backend: caddyfileShare.Backend, Frontend: func(zCtx *zititest.Context) (http.Handler, error) {
		handler, err := caddyfileShare.Frontend(zCtx)
		if proxy, ok := handler.(*httputil.ReverseProxy); ok {
			director := proxy.Director
			proxy.Director = func(r *http.Request) {
				director(r)
				r.Header["X-Forwarded-For"] = nil
			}
		}
		return handler, err
	}}
	for _, tc := range []struct {
		name       string
		kind       caddyfiletest.Kind
		directives string
	}{
		{"address not configured", caddyfileShare, portalHTTPS},
		// the last entry is the proxy in front of the frontend.
		{"address of the proxy", caddyfileShare, portalHTTPS + caddyfiletest.VisitorAddress},
		{"address missing", anonymous, portalHTTPS + caddyfiletest.VisitorAddress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global := caddyfiletest.PasswordPortal(filepath.Join(t.TempDir(), "users.json"), "", "")
			share := caddyfiletest.Start(t, tc.kind, caddyfiletest.TLSProxy, global, caddyfiletest.ProtectedSite(tc.directives, tc.directives))
			signedIn := share.Visitor(t)
			signIn(t, signedIn, "guest")

			for range 5 {
				require.Equal(t, http.StatusUnauthorized, share.VisitorFrom(t, "203.0.113.9").SubmitPassword(t, "owner", "not the password").StatusCode)
			}
			require.Equal(t, http.StatusTooManyRequests, share.Visitor(t).SubmitPassword(t, "guest", caddyfiletest.Password).StatusCode)
			require.Equal(t, "guest@example.com", signedIn.SignedInAs(t), "an existing session is locked out")

			// a new connection reports another peer, and is limited all the same.
			share.Listener.DropConnections()
			require.Equal(t, http.StatusTooManyRequests, share.Visitor(t).SubmitPassword(t, "guest", caddyfiletest.Password).StatusCode)
			require.Equal(t, "guest@example.com", signedIn.SignedInAs(t))
		})
	}
}

// TestCaddyfilePortalSourceAddress covers 'validate source address', which ties a session to the address it was issued
// to. unless the Caddyfile supplies the visitor's address, that is the address of the frontend's connection to the
// share, and the session ends when the frontend opens another one.
func TestCaddyfilePortalSourceAddress(t *testing.T) {
	const validate = "			validate source address\n"
	reconnect := func(t *testing.T, share *caddyfiletest.Share, visitor *caddyfiletest.Visitor) *caddyfiletest.Response {
		t.Helper()
		before := share.Listener.Connections.Load()
		share.Listener.DropConnections()
		resp := visitor.Open(t, caddyfiletest.Base+"/private")
		require.Greater(t, share.Listener.Connections.Load(), before)
		return resp
	}

	t.Run("not configured", func(t *testing.T) {
		share := startPasswordPortal(t, "", validate, portalHTTPS)
		visitor := share.Visitor(t)
		signIn(t, visitor, "owner")
		require.NotEqual(t, http.StatusOK, reconnect(t, share, visitor).StatusCode)
	})

	t.Run("configured", func(t *testing.T) {
		share := startPasswordPortal(t, "", validate, portalHTTPS+caddyfiletest.VisitorAddressBehindProxy)
		visitor := share.Visitor(t)
		signIn(t, visitor, "owner")
		require.Equal(t, http.StatusOK, reconnect(t, share, visitor).StatusCode)

		// the same cookies from another address, which also claims to be the visitor's.
		elsewhere := share.VisitorFrom(t, "192.0.2.50")
		u, err := url.Parse(caddyfiletest.Base + "/")
		require.NoError(t, err)
		for _, c := range visitor.Jar.Cookies(u) {
			elsewhere.SetCookie(u.String(), &http.Cookie{Name: c.Name, Value: c.Value, Path: "/", Secure: true})
		}
		elsewhere.Header = http.Header{"X-Forwarded-For": {caddyfiletest.DefaultVisitor}, "X-Real-Ip": {caddyfiletest.DefaultVisitor}}
		require.NotEqual(t, http.StatusOK, elsewhere.Open(t, caddyfiletest.Base+"/private").StatusCode)
		require.Equal(t, "owner@example.com", visitor.SignedInAs(t))
	})
}
