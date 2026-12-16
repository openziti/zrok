// Package caddyfiletest runs a share owner's Caddyfile behind a zrok frontend handler, with everything on loopback, so
// the sign-in of a caddy-security authentication portal can be exercised as a visitor's browser sees it.
//
// a visitor speaks TLS to the frontend, or to a proxy that terminates TLS in front of it. the frontend forwards plain
// HTTP to caddy over a connection whose peer address, like that of a ziti connection, is not an IP address. nothing
// listens on port 80 unless a test asks for it.
package caddyfiletest

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/openziti/zrok/v2/internal/zititest"
	"github.com/stretchr/testify/require"
)

const (
	// Host is the share's host name, and ShareToken its first label, which is how a public frontend finds the share.
	Host       = "share.example.com"
	ShareToken = "share"
	Base       = "https://" + Host
)

// Backend is the caddy backend of 'zrok2 share --backend-mode caddy'.
type Backend interface {
	Run() error
	Stop() error
}

// Kind supplies the two ends of a share. this package cannot build them itself, because the packages that do test
// themselves with it.
type Kind struct {
	// Backend builds the backend for the Caddyfile at path.
	Backend func(path string) (Backend, error)
	// Frontend builds the frontend's handler, with ShareToken available from zCtx.
	Frontend func(zCtx *zititest.Context) (http.Handler, error)
}

// Ingress is what stands between a visitor and the frontend.
type Ingress int

const (
	// DirectTLS has the frontend terminate TLS itself. a visitor's headers reach it unchanged.
	DirectTLS Ingress = iota
	// TLSProxy terminates TLS in front of the frontend. it sets 'X-Forwarded-Proto' and 'X-Forwarded-Port', appends the
	// visitor's address to 'X-Forwarded-For', and leaves every other header as the visitor sent it.
	TLSProxy
)

// Ingresses names each Ingress for subtests.
var Ingresses = map[string]Ingress{"direct TLS": DirectTLS, "TLS proxy": TLSProxy}

const (
	// DefaultVisitor is the address of a visitor from Visitor.
	DefaultVisitor = "198.51.100.7"
	tlsProxyAddr   = "10.0.0.5"
)

// Share is a running share.
type Share struct {
	Listener *PeerListener
	logPath  string
	front    string
	plain    string
	visitors sync.Map // the client side of a visitor's connection -> the visitor's address
}

// Run starts a Caddyfile with one site in a temporary home and returns the path of the caddy log.
func Run(t testing.TB, newBackend func(path string) (Backend, error), site, bind, globalOptions, siteBody string) string {
	t.Helper()
	return runFile(t, newBackend, fmt.Sprintf(`{
	admin off
%s}

%s {
	bind %s
%s
}
`, globalOptions, site, bind, siteBody))
}

// runFile starts a Caddyfile that turns the admin endpoint off, and keeps everything caddy writes in a temporary home.
func runFile(t testing.TB, newBackend func(path string) (Backend, error), text string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))

	logPath := filepath.Join(home, "caddy.log")
	const adminOff = "	admin off\n"
	require.Equal(t, 1, strings.Count(text, adminOff))
	text = strings.Replace(text, adminOff, fmt.Sprintf(`	admin off
	persist_config off
	skip_install_trust
	storage file_system %s
	log {
		output file %s
	}
`, filepath.Join(home, "storage"), logPath), 1)
	path := filepath.Join(home, "Caddyfile")
	require.NoError(t, os.WriteFile(path, caddyfile.Format([]byte(text)), 0600))

	backend, err := newBackend(path)
	require.NoError(t, err)
	require.NoError(t, backend.Run())
	t.Cleanup(func() { _ = backend.Stop() })
	return logPath
}

// Start shares a Caddyfile with one site through the kind's frontend.
func Start(t testing.TB, kind Kind, ingress Ingress, globalOptions, siteBody string) *Share {
	t.Helper()
	return serve(t, kind, ingress, Run(t, kind.Backend, "http://", peerBind, globalOptions, siteBody))
}

// StartFile shares a whole Caddyfile, as a share owner writes it, through the kind's frontend.
func StartFile(t testing.TB, kind Kind, ingress Ingress, text string) *Share {
	t.Helper()
	const bind = "{{ .ZrokBindAddress }}"
	require.Contains(t, text, bind)
	return serve(t, kind, ingress, runFile(t, kind.Backend, strings.ReplaceAll(text, bind, peerBind)))
}

// serve puts the kind's frontend, and the ingress, in front of the Caddyfile that was started last.
func serve(t testing.TB, kind Kind, ingress Ingress, logPath string) *Share {
	t.Helper()
	share := &Share{logPath: logPath, Listener: lastPeerListener.Load()}

	zCtx := zititest.NewContext()
	zCtx.AddService(ShareToken, map[string]interface{}{"auth_scheme": "none"}, share.Listener.Addr().String())
	handler, err := kind.Frontend(zCtx)
	require.NoError(t, err)

	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visitor, _ := share.visitors.Load(r.RemoteAddr)
		r.RemoteAddr = net.JoinHostPort(visitor.(string), "40000")
		if ingress == TLSProxy {
			forwarded := append(r.Header.Values("X-Forwarded-For"), visitor.(string))
			r.Header.Set("X-Forwarded-For", strings.Join(forwarded, ", "))
			r.Header.Set("X-Forwarded-Proto", "https")
			r.Header.Set("X-Forwarded-Port", "443")
			r.RemoteAddr = net.JoinHostPort(tlsProxyAddr, "50000")
			r.TLS = nil
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	share.front = front.Listener.Addr().String()
	return share
}

// RedirectHTTP makes the share answer on port 80 with a redirect to https, as some frontends are set up to. without it
// a visitor cannot follow an 'http://' address, and one anywhere in a response fails the test.
func (s *Share) RedirectHTTP(t testing.TB) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusMovedPermanently)
	}))
	t.Cleanup(plain.Close)
	s.plain = plain.Listener.Addr().String()
}

// LogSize marks a position in the caddy log for LoggedSince.
func (s *Share) LogSize(t testing.TB) int64 {
	t.Helper()
	info, err := os.Stat(s.logPath)
	require.NoError(t, err)
	return info.Size()
}

func (s *Share) LoggedSince(t testing.TB, mark int64) string {
	t.Helper()
	raw, err := os.ReadFile(s.logPath)
	require.NoError(t, err)
	return string(raw[mark:])
}
