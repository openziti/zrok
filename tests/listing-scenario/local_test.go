//go:build linux

package listingscenario

// the local rehearsal of the browser and HTTPS half: the same checks and fault controls as the live scenario, against
// a listing served in this process by Caddy's file_server with the default listing zrok installs, behind the same
// front, in the same browser. it establishes that the checks pass on a correct listing and catch each fault; it is
// not end-to-end evidence, which only the live scenario gives, through the frontend and the OpenZiti network.
//
// it runs only when ZROK2_LISTING_BROWSER and ZROK2_LISTING_CERTUTIL name the browser and certutil to use, and skips
// otherwise: it never looks for a browser itself. the browser keeps its own sandbox, so where that sandbox cannot start,
// as inside another sandbox, the named browser has to make its own arrangement; the test makes none.

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/fileserver"
	_ "github.com/openziti/zrok/v2/endpoints/proxy"
	"github.com/openziti/zrok/v2/tests/browser"
)

const localHost = "listing.scenario.test"

// certificateControlHost is a host the browser resolves to the front, which presents another host's certificate for
// it
const certificateControlHost = "certificate-control.scenario.test"

func TestListingChecksLocally(t *testing.T) {
	executable, certutil := os.Getenv("ZROK2_LISTING_BROWSER"), os.Getenv("ZROK2_LISTING_CERTUTIL")
	if executable == "" || certutil == "" {
		t.Skip("ZROK2_LISTING_BROWSER and ZROK2_LISTING_CERTUTIL not set; the local rehearsal needs a browser and certutil named")
	}
	h := newHarness(os.Getenv("ZROK2_LISTING_REPORT"))
	c := newContent(t, t.TempDir(), "local")
	upstream := serveLocally(t, c.dir)

	var err error
	if h.authority, err = browser.NewAuthority("zrok listing scenario authority"); err != nil {
		t.Fatal(err)
	}
	front, err := browser.NewFront(h.authority, upstream, nil, localHost)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = front.Close() })
	h.browser, err = browser.Launch(browser.Options{Executable: executable, Certutil: certutil, Authority: h.authority,
		Hosts: []string{localHost, certificateControlHost}, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		how, err := h.browser.Close()
		if err != nil {
			t.Error(err)
		}
		t.Logf("the browser stopped: '%v'", how)
	})
	h.logf(t, "'%v' through the front at '%v'", h.browser.Product(), front.Address)

	s := &site{backend: "file_server", host: localHost, front: front, content: c, authority: h.authority.Name}
	h.check(t, "certificate", func() (problems, string) { return checkCertificate(h.browser, front, certificateControlHost) })
	h.site(t, s)
	h.faults(t, s, upstream)
	h.requireAll(t, 1+len(views)+2*len(interactions)+len(faults))
}

// serveLocally serves dir with Caddy's file_server and its browse listing on a loopback port, until the test ends
func serveLocally(t *testing.T, dir string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	cfg := map[string]any{
		"admin":   map[string]any{"disabled": true},
		"logging": map[string]any{"logs": map[string]any{"default": map[string]any{"writer": map[string]any{"output": "discard"}}}},
		"storage": map[string]any{"module": "file_system", "root": filepath.Join(t.TempDir(), "storage")},
		"apps": map[string]any{"http": map[string]any{"servers": map[string]any{"listing": map[string]any{
			"listen": []string{addr},
			"routes": []any{map[string]any{"handle": []any{map[string]any{"handler": "file_server", "root": dir, "browse": map[string]any{}}}}},
		}}}},
	}
	if err := caddy.Load(caddyconfig.JSON(cfg, nil), true); err != nil {
		t.Fatalf("starting caddy: %v", err)
	}
	t.Cleanup(func() {
		if err := caddy.Stop(); err != nil {
			t.Errorf("stopping caddy: %v", err)
		}
	})
	return addr
}
