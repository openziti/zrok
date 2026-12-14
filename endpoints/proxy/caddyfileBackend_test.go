package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	mathrand "math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/klauspost/compress/zstd"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/acme"
)

// startCaddyfileBackend runs a share owner's Caddyfile through the caddy backend mode, the
// path taken by 'zrok2 share --backend-mode caddy'. the site binds a loopback address where a
// share would bind '{{ .ZrokBindAddress }}', so no ziti listener or controller is needed. caddy
// state is kept in a temporary home, and the local CA is never installed into a trust store.
func startCaddyfileBackend(t *testing.T, globalOptions, siteBody string) (string, *CaddyfileBackend) {
	t.Helper()
	return startCaddyfileBackendAt(t, freeLoopbackAddr(t), globalOptions, siteBody)
}

// startCaddyfileBackendAt is startCaddyfileBackend for a Caddyfile that has to name its own
// address.
func startCaddyfileBackendAt(t *testing.T, addr, globalOptions, siteBody string) (string, *CaddyfileBackend) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))

	cfg := fmt.Sprintf(`{
	admin off
	persist_config off
	skip_install_trust
	storage file_system %s
	log {
		output discard
	}
%s}

http://%s {
	bind 127.0.0.1
%s
}
`, filepath.Join(home, "storage"), globalOptions, addr, siteBody)
	path := filepath.Join(home, "Caddyfile")
	require.NoError(t, os.WriteFile(path, caddyfile.Format([]byte(cfg)), 0600))

	backend, err := NewCaddyfileBackend(&CaddyfileBackendConfig{CaddyfilePath: path, Shr: &sdk.Share{Token: "caddyfiletest"}})
	require.NoError(t, err)
	require.NoError(t, backend.Run())
	t.Cleanup(func() { _ = backend.Stop() })
	return "http://" + addr, backend
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

// compressibleBody mixes repeated text with deterministic noise, so both the match finder and
// the entropy coders of each encoder carry data.
func compressibleBody() []byte {
	rng := mathrand.New(mathrand.NewSource(7))
	var buf bytes.Buffer
	for i := 0; buf.Len() < 256*1024; i++ {
		fmt.Fprintf(&buf, "line %d: zrok shares a caddyfile backend through the caddy share mode\n", i%97)
		noise := make([]byte, 64)
		for j := range noise {
			noise[j] = byte('a' + rng.Intn(26))
		}
		buf.Write(noise)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// TestCaddyfileBackendEncodesResponses covers the 'encode' directive, which compresses
// responses with github.com/klauspost/compress (gzip and zstd).
func TestCaddyfileBackendEncodesResponses(t *testing.T) {
	root := t.TempDir()
	body := compressibleBody()
	require.NoError(t, os.WriteFile(filepath.Join(root, "index.txt"), body, 0600))
	base, _ := startCaddyfileBackend(t, "", fmt.Sprintf("\troot * %s\n\tencode zstd gzip\n\tfile_server\n", root))

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 10 * time.Second}
	for _, tc := range []struct{ acceptEncoding, contentEncoding string }{
		{"zstd", "zstd"},
		{"gzip", "gzip"},
		{"", ""},
	} {
		t.Run("accept-encoding "+tc.acceptEncoding, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, base+"/index.txt", nil)
			require.NoError(t, err)
			if tc.acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", tc.acceptEncoding)
			}
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, tc.contentEncoding, resp.Header.Get("Content-Encoding"))
			require.Contains(t, resp.Header.Values("Vary"), "Accept-Encoding")
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			var decoded []byte
			switch tc.contentEncoding {
			case "zstd":
				require.Equal(t, []byte{0x28, 0xb5, 0x2f, 0xfd}, raw[:4], "zstd frame magic")
				dec, err := zstd.NewReader(nil)
				require.NoError(t, err)
				defer dec.Close()
				decoded, err = dec.DecodeAll(raw, nil)
				require.NoError(t, err)
			case "gzip":
				// the standard library decoder checks the klauspost encoder independently.
				zr, err := gzip.NewReader(bytes.NewReader(raw))
				require.NoError(t, err)
				decoded, err = io.ReadAll(zr)
				require.NoError(t, err)
			default:
				decoded = raw
			}
			if tc.contentEncoding != "" {
				require.Less(t, len(raw), len(body)/2)
			}
			require.Equal(t, body, decoded)
		})
	}
}

// TestCaddyfileBackendRollsZstdAccessLog covers rolled access logs compressed with zstd by
// caddy's file log writer, which uses the github.com/klauspost/compress encoder.
func TestCaddyfileBackendRollsZstdAccessLog(t *testing.T) {
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "access.log")
	base, backend := startCaddyfileBackend(t, "", fmt.Sprintf(`	log {
		output file %s {
			roll_interval 1s
			roll_compression zstd
			roll_keep 10
		}
		format json
	}
	respond "logged" 200
`, logPath))
	// rolled files are compressed in the background; let that finish before the directory goes.
	t.Cleanup(func() {
		_ = backend.Stop()
		waitForRolledLogs(t, logDir)
	})

	client := &http.Client{Timeout: 10 * time.Second}
	get := func(path string) {
		resp, err := client.Get(base + path)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	get("/roll-first")
	deadline := time.Now().Add(15 * time.Second)
	for {
		time.Sleep(1100 * time.Millisecond)
		get("/roll-next")
		if found := findInZstdBackups(t, logDir, "/roll-first"); found {
			return
		}
		if time.Now().After(deadline) {
			entries, _ := os.ReadDir(logDir)
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("no zstd backup holding the first request; log directory has %v", names)
		}
	}
}

// waitForRolledLogs waits until no rolled log in dir is still uncompressed or mid-compression.
func waitForRolledLogs(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		pending, err := filepath.Glob(filepath.Join(dir, "access-*.log"))
		require.NoError(t, err)
		partial, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
		require.NoError(t, err)
		if len(pending)+len(partial) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("rolled logs still compressing: %v %v", pending, partial)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// findInZstdBackups decodes every completed '.zst' backup in dir and reports whether one holds
// marker. a backup still being written fails to decode and is checked again on the next pass.
func findInZstdBackups(t *testing.T, dir, marker string) bool {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "access-*.zst"))
	require.NoError(t, err)
	dec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer dec.Close()
	for _, m := range matches {
		raw, err := os.ReadFile(m)
		require.NoError(t, err)
		decoded, err := dec.DecodeAll(raw, nil)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(string(decoded)), "\n") {
			var entry struct {
				Request struct {
					URI string `json:"uri"`
				} `json:"request"`
			}
			if json.Unmarshal([]byte(line), &entry) == nil && entry.Request.URI == marker {
				return true
			}
		}
	}
	return false
}

// plainHTTPTransport sends the https links written by the ACME server over plain http, as a
// zrok frontend does when it terminates TLS in front of a share.
type plainHTTPTransport struct{ next http.RoundTripper }

func (p plainHTTPTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme = "http"
	return p.next.RoundTrip(r)
}

// TestCaddyfileBackendServesAcmeServer covers the 'acme_server' directive, whose ACME API is
// routed by github.com/go-chi/chi/v5. a standard ACME client walks the routes that carry
// account, order, authorization and challenge identifiers in the path.
func TestCaddyfileBackendServesAcmeServer(t *testing.T) {
	base, _ := startCaddyfileBackend(t, "", "\tacme_server\n")
	httpClient := &http.Client{Transport: plainHTTPTransport{next: http.DefaultTransport}, Timeout: 10 * time.Second}
	prefix := base + "/acme/local"

	t.Run("routing", func(t *testing.T) {
		resp, err := httpClient.Get(prefix + "/directory")
		require.NoError(t, err)
		var dir map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&dir))
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		for _, k := range []string{"newNonce", "newAccount", "newOrder", "revokeCert", "keyChange"} {
			require.Contains(t, dir, k)
		}

		resp, err = httpClient.Head(prefix + "/new-nonce")
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NotEmpty(t, resp.Header.Get("Replay-Nonce"))

		resp, err = httpClient.Get(prefix + "/new-nonce")
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		require.NotEmpty(t, resp.Header.Get("Replay-Nonce"))

		// a POST-only route with a path parameter, and a path with no route.
		resp, err = httpClient.Get(prefix + "/account/not-an-account")
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)

		resp, err = httpClient.Get(prefix + "/no-such-route")
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("client", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		client := &acme.Client{Key: key, DirectoryURL: prefix + "/directory", HTTPClient: httpClient}

		dir, err := client.Discover(ctx)
		require.NoError(t, err)
		require.Equal(t, "https://"+strings.TrimPrefix(prefix, "http://")+"/new-order", dir.OrderURL)

		account, err := client.Register(ctx, &acme.Account{Contact: []string{"mailto:owner@example.com"}}, acme.AcceptTOS)
		require.NoError(t, err)
		require.Equal(t, acme.StatusValid, account.Status)
		account, err = client.GetReg(ctx, account.URI)
		require.NoError(t, err)
		require.Equal(t, []string{"mailto:owner@example.com"}, account.Contact)

		order, err := client.AuthorizeOrder(ctx, acme.DomainIDs("zrok-share.internal"))
		require.NoError(t, err)
		require.Equal(t, acme.StatusPending, order.Status)
		require.Len(t, order.AuthzURLs, 1)

		fetched, err := client.GetOrder(ctx, order.URI)
		require.NoError(t, err)
		require.Equal(t, order.Identifiers, fetched.Identifiers)

		authz, err := client.GetAuthorization(ctx, order.AuthzURLs[0])
		require.NoError(t, err)
		require.Equal(t, "zrok-share.internal", authz.Identifier.Value)
		require.Equal(t, acme.StatusPending, authz.Status)
		require.NotEmpty(t, authz.Challenges)

		for _, ch := range authz.Challenges {
			got, err := client.GetChallenge(ctx, ch.URI)
			require.NoError(t, err)
			require.Equal(t, ch.Type, got.Type)
			require.Equal(t, ch.Token, got.Token)
			require.Equal(t, acme.StatusPending, got.Status)
		}
	})
}
