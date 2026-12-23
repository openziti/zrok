package dynamicProxy

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/openziti/zrok/v2/controller/dynamicProxyController"
	"github.com/openziti/zrok/v2/endpoints/proxy"
	"github.com/openziti/zrok/v2/internal/caddyfiletest"
	"github.com/openziti/zrok/v2/internal/proxytest"
	"github.com/openziti/zrok/v2/internal/zititest"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
	"github.com/stretchr/testify/require"
)

// dynamicFrontend routes each mapping name to share 'tok1' served by backend, and serves the listener's handler over HTTP/1.1 and over TLS with HTTP/2.
func dynamicFrontend(t *testing.T, backend *proxytest.Backend, names ...string) (*zititest.Context, []*proxytest.Frontend) {
	t.Helper()
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)
	zCtx := zititest.NewContext()
	zCtx.AddService("tok1", map[string]interface{}{"auth_scheme": string(sdk.None)}, backendURL.Host)

	handler, err := dynamicHandler(zCtx, "tok1", names...)
	require.NoError(t, err)
	return zCtx, proxytest.Serve(t, handler)
}

// dynamicHandler builds the listener's handler as Link does, with each mapping name routed to share token.
func dynamicHandler(zCtx *zititest.Context, token string, names ...string) (http.Handler, error) {
	var held []*dynamicProxyController.FrontendMapping
	for i, name := range names {
		held = append(held, fm(int64(i+1), name, token))
	}
	// newHttpListener builds the same transport from the identity's context.
	zDialCtx := zitiDialContext{ctx: zCtx}
	zTransport := http.DefaultTransport.(*http.Transport).Clone()
	zTransport.DialContext = zDialCtx.Dial
	l := &httpListener{
		cfg:        &config{FrontendToken: "fe"},
		zCtx:       zCtx,
		zTransport: zTransport,
		mappings:   newTestMappings(&fakeSource{responses: []fakeResponse{{}}}, held...),
	}
	if err := l.initializeHandler(); err != nil {
		return nil, err
	}
	return l.handler, nil
}

func TestDynamicFrontendForwarding(t *testing.T) {
	backend := proxytest.NewBackend(t)
	_, frontends := dynamicFrontend(t, backend, "app.example.test")
	proxytest.Forwarding(t, frontends, backend, "app.example.test", "app.example.test", func(t *testing.T, seen proxytest.Request) {
		require.Equal(t, "zrok", seen.Header.Get("X-Proxy"))
	})
}

func TestDynamicFrontendHostNames(t *testing.T) {
	t.Run("port_in_host", func(t *testing.T) {
		backend := proxytest.NewBackend(t)
		_, frontends := dynamicFrontend(t, backend, "app.example.test")
		for _, f := range frontends {
			resp := f.Get(t, "app.example.test:8443", "/hello")
			require.Equal(t, http.StatusOK, resp.StatusCode, f.Name)
			require.Equal(t, "app.example.test:8443", backend.LastRequest(t).Host, f.Name)
		}
	})

	t.Run("unmapped_host", func(t *testing.T) {
		backend := proxytest.NewBackend(t)
		zCtx, frontends := dynamicFrontend(t, backend, "app.example.test")
		for _, f := range frontends {
			resp := f.Get(t, "other.example.test", "/hello")
			require.Equal(t, http.StatusNotFound, resp.StatusCode, f.Name)
		}
		require.Empty(t, zCtx.Dials())
		require.Empty(t, backend.Requests())
	})

	t.Run("punycode_name", func(t *testing.T) {
		// a browser sends an internationalized domain name in its ASCII form, which is the form a mapping names.
		backend := proxytest.NewBackend(t)
		_, frontends := dynamicFrontend(t, backend, "app.xn--bcher-kva.example")
		for _, f := range frontends {
			resp := f.Get(t, "app.xn--bcher-kva.example", "/hello")
			require.Equal(t, http.StatusOK, resp.StatusCode, f.Name)
			require.Equal(t, "app.xn--bcher-kva.example", backend.LastRequest(t).Host, f.Name)
		}
	})
}

// caddyfileShare is a share owner's Caddyfile reached through the dynamic frontend.
var caddyfileShare = caddyfiletest.Kind{
	Backend: func(path string) (caddyfiletest.Backend, error) {
		return proxy.NewCaddyfileBackend(&proxy.CaddyfileBackendConfig{CaddyfilePath: path, Shr: &sdk.Share{Token: caddyfiletest.ShareToken}})
	},
	Frontend: func(zCtx *zititest.Context) (http.Handler, error) {
		return dynamicHandler(zCtx, caddyfiletest.ShareToken, caddyfiletest.Host)
	},
}

func TestDynamicFrontendCaddyfileSignIn(t *testing.T) { caddyfiletest.SignIn(t, caddyfileShare) }

func TestDynamicFrontendCaddyfileThrottling(t *testing.T) {
	caddyfiletest.Throttling(t, caddyfileShare)
}
