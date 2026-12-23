package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openziti/zrok/v2/internal/caddyfiletest"
	"github.com/stretchr/testify/require"
)

func TestCaddyfileBackendServesInternationalizedHostname(t *testing.T) {
	const unicodeHost = "bücher.example.test"
	const asciiHost = "xn--bcher-kva.example.test"
	addr := freeLoopbackAddr(t)
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)

	logPath := caddyfiletest.Run(t, caddyfileShare.Backend, "https://"+asciiHost+":"+port, "127.0.0.1", "\tauto_https disable_redirects\n", fmt.Sprintf(
		"\ttls {\n\t\tissuer internal\n\t\ton_demand\n\t}\n\t@books host %s\n\trespond @books books\n", unicodeHost))
	rootPEM, err := os.ReadFile(filepath.Join(filepath.Dir(logPath), "storage", "pki", "authorities", "local", "root.crt"))
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(rootPEM))

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{RootCAs: roots},
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get("https://" + asciiHost + ":" + port)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "books", string(body))
}

func TestCaddyfileBackendRejectsEmptyPunycodeLabel(t *testing.T) {
	requireCaddyfileHostnameConversionError(t, "xn--.example.test")
}

func TestCaddyfileBackendRejectsOverlongUnicodeLabel(t *testing.T) {
	const maxPunycodeRunes = 256
	hostname := strings.Repeat("ü", maxPunycodeRunes+1) + ".example.test"
	requireCaddyfileHostnameConversionError(t, hostname)
}

func requireCaddyfileHostnameConversionError(t *testing.T, hostname string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "Caddyfile")
	file := fmt.Sprintf(`{
	admin off
	persist_config off
	skip_install_trust
	storage file_system %q
}

http://%s {
	@invalid host %s
	respond @invalid books
}
`, dir, freeLoopbackAddr(t), hostname)
	require.NoError(t, os.WriteFile(path, []byte(file), 0600))
	backend, err := newCaddyfileTestBackend(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Stop() })
	require.ErrorContains(t, backend.Run(), fmt.Sprintf("converting hostname '%s' to ASCII", hostname))
}
