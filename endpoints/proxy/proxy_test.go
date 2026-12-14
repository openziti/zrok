package proxy

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/openziti/zrok/v2/internal/proxytest"
	"github.com/openziti/zrok/v2/internal/zititest"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
	"github.com/openziti/zrok/v2/util"
	"github.com/stretchr/testify/require"
)

// TestAccessFrontendForwarding drives the private access frontend's handler, built as NewFrontend builds it, over
// HTTP/1.1 and over TLS with HTTP/2, as `zrok2 access private` serves it without and with TLS.
func TestAccessFrontendForwarding(t *testing.T) {
	backend := proxytest.NewBackend(t)
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)
	zCtx := zititest.NewContext()
	zCtx.AddService("tok1", map[string]interface{}{"auth_scheme": string(sdk.None)}, backendURL.Host)

	handler, err := newFrontendHandler(&FrontendConfig{ShrToken: "tok1", ResponseHeaders: []string{"X-Frame-Options: DENY"}}, zCtx)
	require.NoError(t, err)
	frontends := proxytest.Serve(t, handler)
	proxytest.Forwarding(t, frontends, backend, "localhost:9191", "localhost:9191", func(t *testing.T, seen proxytest.Request) {
		require.Equal(t, "zrok", seen.Header.Get("X-Proxy"))
	})
	for _, f := range frontends {
		resp := f.Get(t, "localhost:9191", "/hello")
		require.Equal(t, "DENY", resp.Header.Get("X-Frame-Options"), f.Name)
	}
	require.NotEmpty(t, zCtx.Dials())
	for _, dialed := range zCtx.Dials() {
		require.Equal(t, "tok1", dialed)
	}
}

// TestAccessFrontendHostNames checks the host names an HTTP/2 client may send to the access frontend. it forwards
// any host to the share, so a Unicode name is converted to ASCII on the way.
func TestAccessFrontendHostNames(t *testing.T) {
	newFrontend := func(t *testing.T) (*zititest.Context, *proxytest.Backend, *proxytest.Frontend) {
		backend := proxytest.NewBackend(t)
		backendURL, err := url.Parse(backend.URL)
		require.NoError(t, err)
		zCtx := zititest.NewContext()
		zCtx.AddService("tok1", map[string]interface{}{"auth_scheme": string(sdk.None)}, backendURL.Host)
		handler, err := newFrontendHandler(&FrontendConfig{ShrToken: "tok1"}, zCtx)
		require.NoError(t, err)
		return zCtx, backend, proxytest.ServeHTTP2(t, handler)
	}

	t.Run("unicode_authority", func(t *testing.T) {
		_, backend, frontend := newFrontend(t)
		status := proxytest.H2Get(t, frontend.Addr(), "bücher.example", "/hello")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "xn--bcher-kva.example", backend.LastRequest(t).Host)
	})

	t.Run("unicode_label_too_long", func(t *testing.T) {
		proxytest.RequireIDNALabelLimit(t)
		zCtx, backend, frontend := newFrontend(t)
		status := proxytest.H2Get(t, frontend.Addr(), proxytest.UnicodeLabel(300)+".example", "/hello")
		require.Equal(t, http.StatusBadGateway, status)
		require.Empty(t, backend.Requests())
		require.Equal(t, []string{"tok1"}, zCtx.Dials())
	})
}

// TestShareBackendForwarding drives the proxy share backend's handler, built as NewBackend builds it, over plain
// HTTP/1.1, as it serves the OpenZiti listener. the share's target is a plain HTTP service, or an HTTPS service that
// negotiates HTTP/2 and whose certificate is accepted with --insecure.
func TestShareBackendForwarding(t *testing.T) {
	for _, target := range []struct {
		name    string
		backend func(*testing.T) *proxytest.Backend
		proto   string
	}{
		{"http_target", proxytest.NewBackend, "HTTP/1.1"},
		{"https_http2_target", proxytest.NewTLSBackend, "HTTP/2.0"},
	} {
		t.Run(target.name, func(t *testing.T) {
			backend := target.backend(t)
			proxy, err := newReverseProxy(&BackendConfig{EndpointAddress: backend.URL, Insecure: true})
			require.NoError(t, err)
			frontend := proxytest.ServeHTTP1(t, util.NewRequestsWrapper(proxy))
			proxytest.Forwarding(t, []*proxytest.Frontend{frontend}, backend, "tok1.share.example.test", "tok1.share.example.test", func(t *testing.T, seen proxytest.Request) {
				require.Equal(t, target.proto, seen.Proto)
				require.Equal(t, "zrok", seen.Header.Get("X-Proxy"))
			})
		})
	}
}

// TestShareBackendRefusesUntrustedTarget checks that without --insecure the backend verifies the target's certificate.
func TestShareBackendRefusesUntrustedTarget(t *testing.T) {
	backend := proxytest.NewTLSBackend(t)
	proxy, err := newReverseProxy(&BackendConfig{EndpointAddress: backend.URL})
	require.NoError(t, err)
	frontend := proxytest.ServeHTTP1(t, util.NewRequestsWrapper(proxy))
	resp := frontend.Get(t, "tok1.share.example.test", "/hello")
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Empty(t, backend.Requests())
}
