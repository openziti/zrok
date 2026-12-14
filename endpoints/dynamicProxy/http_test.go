package dynamicProxy

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/openziti/zrok/v2/controller/dynamicProxyController"
	"github.com/openziti/zrok/v2/internal/proxytest"
	"github.com/openziti/zrok/v2/internal/zititest"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
	"github.com/stretchr/testify/require"
)

// dynamicFrontend builds the listener's handler as Link does, with each mapping name routed to share 'tok1' served by
// backend, and serves it over HTTP/1.1 and over TLS with HTTP/2.
func dynamicFrontend(t *testing.T, backend *proxytest.Backend, names ...string) (*zititest.Context, []*proxytest.Frontend) {
	t.Helper()
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)
	zCtx := zititest.NewContext()
	zCtx.AddService("tok1", map[string]interface{}{"auth_scheme": string(sdk.None)}, backendURL.Host)

	var held []*dynamicProxyController.FrontendMapping
	for i, name := range names {
		held = append(held, fm(int64(i+1), name, "tok1"))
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
	require.NoError(t, l.initializeHandler())
	return zCtx, proxytest.Serve(t, l.handler)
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
