package browser

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// client returns an HTTP client that trusts the authority alone and dials every host at the front
func client(a *Authority, f *Front) *http.Client {
	return &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: a.Roots()},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, f.Address)
		},
	}}
}

func TestFrontServesItsHostsOverVerifiedTLS(t *testing.T) {
	a, err := NewAuthority("browser test authority")
	if err != nil {
		t.Fatal(err)
	}
	var hosts []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		_, _ = io.WriteString(w, "upstream "+r.URL.Path)
	}))
	defer upstream.Close()
	f, err := NewFront(a, strings.TrimPrefix(upstream.URL, "http://"), nil, "share.example.test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	c := client(a, f)

	resp, err := c.Get(f.URL("share.example.test", "/listing/"))
	if err != nil {
		t.Fatalf("the front's own host: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "upstream /listing/" || resp.TLS == nil || resp.TLS.PeerCertificates[0].Issuer.CommonName != a.Name {
		t.Errorf("the front answered '%s', issued by '%v'", body, resp.TLS.PeerCertificates[0].Issuer.CommonName)
	}
	if len(hosts) != 1 || hosts[0] != "share.example.test:"+f.Port() {
		t.Errorf("the upstream saw the hosts '%v', not the share's with the front's port", hosts)
	}
	if f.Requests("share.example.test") != 1 {
		t.Errorf("the front counted %d requests", f.Requests("share.example.test"))
	}

	// another name is given the share's certificate, which a verifying client refuses
	_, err = c.Get(f.URL("other.example.test", "/"))
	var hostErr x509.HostnameError
	if err == nil || !errors.As(err, &hostErr) {
		t.Errorf("a host the front does not serve was not refused for its certificate: %v", err)
	}
	if len(hosts) != 1 {
		t.Errorf("the upstream was reached for another host")
	}
}

func TestFrontRefusesAnotherHostHeader(t *testing.T) {
	a, err := NewAuthority("browser test authority")
	if err != nil {
		t.Fatal(err)
	}
	reached := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true }))
	defer upstream.Close()
	f, err := NewFront(a, strings.TrimPrefix(upstream.URL, "http://"), nil, "share.example.test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	req, _ := http.NewRequest(http.MethodGet, f.URL("share.example.test", "/"), nil)
	req.Host = "other.example.test"
	resp, err := client(a, f).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest || reached {
		t.Errorf("another Host was answered %d, the upstream reached: %v", resp.StatusCode, reached)
	}
}

func TestFrontTampersWithUnencodedResponses(t *testing.T) {
	a, err := NewAuthority("browser test authority")
	if err != nil {
		t.Fatal(err)
	}
	var encodings []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encodings = append(encodings, r.Header.Get("Accept-Encoding"))
		_, _ = io.WriteString(w, "original")
	}))
	defer upstream.Close()
	f, err := NewFront(a, strings.TrimPrefix(upstream.URL, "http://"), func(resp *http.Response) error {
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(strings.NewReader("tampered"))
		resp.ContentLength = int64(len("tampered"))
		resp.Header.Del("Content-Length")
		return nil
	}, "share.example.test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	req, _ := http.NewRequest(http.MethodGet, f.URL("share.example.test", "/"), nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client(a, f).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "tampered" || len(encodings) != 1 || encodings[0] != "" {
		t.Errorf("the client received '%s', and the upstream was asked for the encodings '%v'", body, encodings)
	}
}

func TestFrontForwardingAndTamperCanBeChanged(t *testing.T) {
	a, err := NewAuthority("browser test authority")
	if err != nil {
		t.Fatal(err)
	}
	var seen []http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Clone())
		_, _ = io.WriteString(w, "original")
	}))
	defer upstream.Close()
	f, err := NewFront(a, strings.TrimPrefix(upstream.URL, "http://"), nil, "share.example.test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	get := func() string {
		t.Helper()
		resp, err := client(a, f).Get(f.URL("share.example.test", "/"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return string(body)
	}
	forwarded := func(h http.Header) bool {
		return h.Get("X-Forwarded-For") != "" || h.Get("X-Forwarded-Host") != "" || h.Get("X-Forwarded-Proto") != ""
	}

	if body := get(); body != "original" || !forwarded(seen[0]) || seen[0].Get("X-Forwarded-Proto") != "https" {
		t.Errorf("by default the client received '%s', and the upstream the headers '%v'", body, seen[0])
	}
	f.SetForwarding(false)
	f.SetTamper(func(resp *http.Response) error {
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(strings.NewReader("tampered"))
		resp.ContentLength = int64(len("tampered"))
		resp.Header.Del("Content-Length")
		return nil
	})
	if body := get(); body != "tampered" || forwarded(seen[1]) {
		t.Errorf("without forwarding and with a tamper the client received '%s', and the upstream the headers '%v'", body, seen[1])
	}
	f.SetForwarding(true)
	f.SetTamper(nil)
	if body := get(); body != "original" || !forwarded(seen[2]) {
		t.Errorf("with both restored the client received '%s', and the upstream the headers '%v'", body, seen[2])
	}
}

func TestAuthorityIssuesForAnAddress(t *testing.T) {
	a, err := NewAuthority("browser test authority")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "address") }))
	cert, err := a.Certificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}}
	server.StartTLS()
	defer server.Close()
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: a.Roots()}}}
	resp, err := c.Get(server.URL)
	if err != nil {
		t.Fatalf("a certificate for '127.0.0.1' was not accepted for it: %v", err)
	}
	_ = resp.Body.Close()
	leaf := resp.TLS.PeerCertificates[0]
	if len(leaf.DNSNames) != 0 || len(leaf.IPAddresses) != 1 {
		t.Errorf("the certificate names '%v' and '%v'", leaf.DNSNames, leaf.IPAddresses)
	}
}
