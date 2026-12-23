package publicProxy

import (
	"net"
	"net/http"
	"net/url"
	"testing"

	"github.com/openziti/zrok/v2/endpoints/proxy"
	"github.com/openziti/zrok/v2/internal/caddyfiletest"
	"github.com/openziti/zrok/v2/internal/proxytest"
	"github.com/openziti/zrok/v2/internal/zititest"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
	"github.com/stretchr/testify/require"
)

// publicFrontend builds the frontend's handler as NewHTTP does, with share 'tok1' served by backend, and serves it
// over HTTP/1.1 and over TLS with HTTP/2.
func publicFrontend(t *testing.T, hostMatch string, backend *proxytest.Backend) (*zititest.Context, []*proxytest.Frontend) {
	t.Helper()
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)
	zCtx := zititest.NewContext()
	zCtx.AddService("tok1", map[string]interface{}{"auth_scheme": string(sdk.None)}, backendURL.Host)
	handler, err := newHandler(&Config{HostMatch: hostMatch}, zCtx, nil)
	require.NoError(t, err)
	return zCtx, proxytest.Serve(t, handler)
}

func TestPublicFrontendForwarding(t *testing.T) {
	backend := proxytest.NewBackend(t)
	_, frontends := publicFrontend(t, "share.example.test", backend)
	proxytest.Forwarding(t, frontends, backend, "tok1.share.example.test", "tok1.share.example.test", func(t *testing.T, seen proxytest.Request) {
		require.Equal(t, "zrok", seen.Header.Get("X-Proxy"))
	})
}

func TestPublicFrontendHostNames(t *testing.T) {
	t.Run("unknown_share", func(t *testing.T) {
		backend := proxytest.NewBackend(t)
		zCtx, frontends := publicFrontend(t, "share.example.test", backend)
		for _, f := range frontends {
			resp := f.Get(t, "nope.share.example.test", "/hello")
			require.Equal(t, http.StatusNotFound, resp.StatusCode, f.Name)
		}
		require.Empty(t, zCtx.Dials())
		require.Empty(t, backend.Requests())
	})

	t.Run("punycode_domain", func(t *testing.T) {
		// a browser sends an internationalized domain name in its ASCII form.
		backend := proxytest.NewBackend(t)
		_, frontends := publicFrontend(t, "xn--bcher-kva.example", backend)
		for _, f := range frontends {
			resp := f.Get(t, "tok1.xn--bcher-kva.example", "/hello")
			require.Equal(t, http.StatusOK, resp.StatusCode, f.Name)
			require.Equal(t, "tok1.xn--bcher-kva.example", backend.LastRequest(t).Host, f.Name)
		}
	})

	t.Run("unicode_authority", func(t *testing.T) {
		// an HTTP/2 client may send the Unicode form; it resolves the share and is forwarded in ASCII form.
		backend := proxytest.NewBackend(t)
		_, frontends := publicFrontend(t, "bücher.example", backend)
		status := proxytest.H2Get(t, frontends[1].Addr(), "tok1.bücher.example", "/hello")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "tok1.xn--bcher-kva.example", backend.LastRequest(t).Host)
	})

	t.Run("unicode_label_too_long", func(t *testing.T) {
		// no DNS label is longer than 63 octets. a host with a longer Unicode label is refused before it reaches the
		// share, rather than converted at a cost that grows with the square of its length.
		proxytest.RequireIDNALabelLimit(t)
		backend := proxytest.NewBackend(t)
		zCtx, frontends := publicFrontend(t, "share.example.test", backend)
		status := proxytest.H2Get(t, frontends[1].Addr(), "tok1."+proxytest.UnicodeLabel(300)+".share.example.test", "/hello")
		require.Equal(t, http.StatusBadGateway, status)
		require.Empty(t, backend.Requests())
		// the frontend dials the share before it writes the request, so the dial alone shows how far it got.
		require.Equal(t, []string{"tok1"}, zCtx.Dials())
	})
}

func TestPublicFrontendBackendUnreachable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	zCtx := zititest.NewContext()
	zCtx.AddService("tok1", map[string]interface{}{"auth_scheme": string(sdk.None)}, addr)
	handler, err := newHandler(&Config{HostMatch: "share.example.test"}, zCtx, nil)
	require.NoError(t, err)
	for _, f := range proxytest.Serve(t, handler) {
		resp := f.Get(t, "tok1.share.example.test", "/hello")
		require.Equal(t, http.StatusBadGateway, resp.StatusCode, f.Name)
	}
}

// caddyfileShare is a share owner's Caddyfile reached through the public frontend.
var caddyfileShare = caddyfiletest.Kind{
	Backend: func(path string) (caddyfiletest.Backend, error) {
		return proxy.NewCaddyfileBackend(&proxy.CaddyfileBackendConfig{CaddyfilePath: path, Shr: &sdk.Share{Token: caddyfiletest.ShareToken}})
	},
	Frontend: func(zCtx *zititest.Context) (http.Handler, error) {
		return newHandler(&Config{HostMatch: "example.com"}, zCtx, nil)
	},
}

func TestPublicFrontendCaddyfileSignIn(t *testing.T) { caddyfiletest.SignIn(t, caddyfileShare) }

func TestPublicFrontendCaddyfileThrottling(t *testing.T) { caddyfiletest.Throttling(t, caddyfileShare) }
