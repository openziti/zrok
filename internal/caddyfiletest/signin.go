package caddyfiletest

import (
	"net/http"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// foreignHost appears only in headers a hostile client sends.
const foreignHost = "elsewhere.example.net"

// hostileHeaders claim that the request reached another host over http, from another address.
func hostileHeaders() http.Header {
	return http.Header{
		"Forwarded":          {"for=192.0.2.50;proto=http;host=" + foreignHost},
		"X-Forwarded-For":    {"192.0.2.50"},
		"X-Forwarded-Host":   {foreignHost},
		"X-Forwarded-Port":   {"8080"},
		"X-Forwarded-Prefix": {"/" + foreignHost},
		"X-Forwarded-Proto":  {"http"},
		"X-Real-Ip":          {"192.0.2.50"},
	}
}

// SignIn checks that a share with HTTPS before its portal and its policy signs visitors in by password, OpenID Connect
// and SAML, and out again, without an http listener: a visitor asks for a protected page, and every address the share
// sends them to is an https address on the share. what the visitor's client claims about itself changes none of them.
func SignIn(t *testing.T, kind Kind) {
	const page = Base + "/private?a=1"
	for _, method := range []struct {
		name string
		// start shares the portal and returns how a visitor signs in from its login page.
		start func(t *testing.T, ingress Ingress) (*Share, func(*testing.T, *Visitor, *Response) *Response)
	}{
		{"password", func(t *testing.T, ingress Ingress) (*Share, func(*testing.T, *Visitor, *Response) *Response) {
			share := Start(t, kind, ingress, PasswordPortal(filepath.Join(t.TempDir(), "users.json"), TrustReturn, ""), ProtectedSite(HTTPS, HTTPS))
			return share, func(t *testing.T, v *Visitor, _ *Response) *Response { return v.SubmitPassword(t, "owner", Password) }
		}},
		{"openid connect", func(t *testing.T, ingress Ingress) (*Share, func(*testing.T, *Visitor, *Response) *Response) {
			idp := NewOAuthIdP(t)
			share := Start(t, kind, ingress, idp.OAuthPortal(TrustReturn), ProtectedSite(HTTPS, HTTPS))
			return share, func(t *testing.T, v *Visitor, login *Response) *Response {
				authorize := v.Open(t, login.Link(t, OAuthStart))
				require.Equal(t, http.StatusFound, authorize.StatusCode)
				callback := v.Open(t, authorize.Header.Get("Location"))
				require.Equal(t, http.StatusFound, callback.StatusCode, callback.Text)
				return v.Open(t, callback.Header.Get("Location"))
			}
		}},
		{"saml", func(t *testing.T, ingress Ingress) (*Share, func(*testing.T, *Visitor, *Response) *Response) {
			idp := NewSAMLIdP(t)
			share := idp.Start(t, kind, ingress, "generic", "", HTTPS)
			return share, func(t *testing.T, v *Visitor, login *Response) *Response {
				tx := idp.BeginWith(t, share, v, login.Link(t, SAMLACS("generic")))
				require.Equal(t, SAMLACS("generic"), tx.Request.AssertionConsumerServiceURL)
				return tx.Answer(t, idp.SignedAssertion(t, tx, "owner@example.com"))
			}
		}},
	} {
		for name, ingress := range Ingresses {
			t.Run(method.name+"/"+name, func(t *testing.T) {
				share, signIn := method.start(t, ingress)
				for _, client := range []struct {
					name   string
					header http.Header
				}{{"browser", http.Header{}}, {"hostile client", hostileHeaders()}} {
					t.Run(client.name, func(t *testing.T) {
						visitor := share.Visitor(t)
						visitor.Header = client.header

						sent := visitor.Open(t, page)
						require.Equal(t, http.StatusFound, sent.StatusCode)
						next, err := url.Parse(sent.Header.Get("Location"))
						require.NoError(t, err)
						require.Equal(t, page, next.Query().Get("redirect_url"))
						login, _ := visitor.Follow(t, sent)
						require.Equal(t, http.StatusOK, login.StatusCode)

						landing, hops := visitor.Follow(t, signIn(t, visitor, login))
						require.Equal(t, http.StatusOK, landing.StatusCode)
						for _, hop := range hops {
							require.Regexp(t, "^"+Base+"/", hop)
						}
						require.Equal(t, page, landing.Request.URL.String())
						require.Equal(t, "owner@example.com", landing.Text)
						require.Equal(t, "owner@example.com", visitor.SignedInAs(t))
						require.Empty(t, share.Visitor(t).SignedInAs(t), "another visitor is signed in")

						visitor.Follow(t, visitor.Open(t, Base+"/auth/logout"))
						require.Empty(t, visitor.SignedInAs(t))
					})
				}
			})
		}
	}
}

// Throttling checks that a share told its visitors' addresses limits failed passwords by visitor. go-authcrunch blocks
// an address after five failures, together with its /24 when it is a public IPv4 address. the visitors in each case are
// the guesser, a neighbour the same limit covers, and two others.
func Throttling(t *testing.T, kind Kind) {
	for name, ingress := range Ingresses {
		for _, from := range []struct {
			family                                 string
			guesser, neighbour, visitor, elsewhere string
		}{
			{"ipv4", "203.0.113.9", "203.0.113.77", DefaultVisitor, "192.0.2.50"},
			{"ipv6", "2001:db8:1:2:a:b:c:d", "2001:db8:1:2:3:4:5:6", "2001:db8:1:3:a:b:c:d", "2001:db8:2::1"},
		} {
			t.Run(name+"/"+from.family, func(t *testing.T) {
				directives := HTTPS + VisitorAddress
				if ingress == TLSProxy {
					directives = HTTPS + VisitorAddressBehindProxy
				}
				// the policy does not need the visitor's address.
				share := Start(t, kind, ingress, PasswordPortal(filepath.Join(t.TempDir(), "users.json"), TrustReturn, ""), ProtectedSite(directives, HTTPS))
				signIn := func(t *testing.T, v *Visitor, user string) {
					t.Helper()
					v.Follow(t, v.SubmitPassword(t, user, Password))
					require.Equal(t, user+"@example.com", v.SignedInAs(t))
				}
				limited := func(t *testing.T, v *Visitor, user string) {
					t.Helper()
					require.Equal(t, http.StatusTooManyRequests, v.SubmitPassword(t, user, Password).StatusCode)
					require.Empty(t, v.SignedInAs(t))
				}

				signedIn := share.VisitorFrom(t, from.neighbour)
				signIn(t, signedIn, "guest")

				// each guess claims another address, as a client that wants to escape the limit would.
				for _, claim := range []string{"192.0.2.1", "198.51.100.1", "2001:db8:9:9:9:9:9:9", "192.0.2.2, 192.0.2.3", "not an address"} {
					v := share.VisitorFrom(t, from.guesser)
					v.Header = http.Header{"X-Forwarded-For": {claim}, "X-Real-Ip": {claim}, "Forwarded": {"for=" + claim}}
					require.Equal(t, http.StatusUnauthorized, v.SubmitPassword(t, "owner", "not the password").StatusCode)
				}

				check := func(t *testing.T) {
					limited(t, share.VisitorFrom(t, from.guesser), "owner")
					limited(t, share.VisitorFrom(t, from.guesser), "guest")
					// the limit covers the guesser's network, and not a session already open in it.
					limited(t, share.VisitorFrom(t, from.neighbour), "guest")
					require.Equal(t, "guest@example.com", signedIn.SignedInAs(t))
					// elsewhere, the other user and the one whose password was guessed at sign in.
					signIn(t, share.VisitorFrom(t, from.visitor), "guest")
					signIn(t, share.VisitorFrom(t, from.elsewhere), "owner")
					// claiming an address that is not limited does not help.
					v := share.VisitorFrom(t, from.guesser)
					v.Header = http.Header{"X-Forwarded-For": {from.elsewhere}, "X-Real-Ip": {from.elsewhere}}
					limited(t, v, "owner")
				}
				t.Run("first connection", check)

				before := share.Listener.Connections.Load()
				share.Listener.DropConnections()
				t.Run("another connection", check)
				require.Greater(t, share.Listener.Connections.Load(), before)
			})
		}
	}
}
