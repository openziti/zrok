//go:build linux

package listingscenario

// the end-to-end directory listing scenario, run against a live instance by dangerous.linux.bash, which gives it the
// instance's admin secret, the address of the instance's frontend, the candidate's installed zrok2, and the browser
// and certutil to use. it creates a synthetic account, enables an environment for it with the candidate's own CLI in
// a disposable home, and from that CLI runs two public shares of synthetic content:
//
//   - 'zrok2 share public <dir> --backend-mode web', the web backend's default listing;
//   - 'zrok2 share public <Caddyfile> --backend-mode caddy', whose Caddyfile serves its directory with
//     'file_server browse' and no template of its own, Caddy's default listing as zrok sets it.
//
// a headless Chromium with a fresh profile reaches each share by its own host name, over HTTPS, through the test's
// front: a TLS reverse proxy on loopback whose certificates come from an authority the browser trusts in its
// disposable home, and which forwards every request to the instance's frontend. the frontend routes each request
// over the OpenZiti network to the share's backend, so every check exercises the real path; nothing reaches a
// share's Caddy directly. the checks and fault controls are in checks_test.go and harness_test.go.
//
// the share workers are stopped with SIGINT and must exit cleanly, the controller must then list no share in the
// environment, and once the environment is disabled, no environment for the account. the account is retained, as the
// inventory's 'scenario' class.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-openapi/runtime"
	httptransport "github.com/go-openapi/runtime/client"
	"github.com/openziti/zrok/v2/rest_client_zrok"
	"github.com/openziti/zrok/v2/rest_client_zrok/admin"
	"github.com/openziti/zrok/v2/rest_client_zrok/metadata"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/tests/browser"
)

const (
	// the bound on a share reporting its endpoint, and on the frontend routing it
	shareWait   = 60 * time.Second
	routingWait = 90 * time.Second
	stopWait    = 30 * time.Second
	logLines    = 40
)

var (
	backends        = []string{"web", "caddy"}
	endpointPattern = regexp.MustCompile(`following endpoints:(?:\\n|\s)+([a-z0-9][a-z0-9.-]*)`)
	versionPattern  = regexp.MustCompile(`v\d+\.\d+\.\d+\S* \[[0-9a-f]+\]`)
)

// settings is what dangerous.linux.bash gives the scenario
type settings struct {
	apiEndpoint string
	adminToken  string
	binary      string
	frontend    string
	browser     string
	certutil    string
}

func loadSettings(t *testing.T) *settings {
	t.Helper()
	if os.Getenv("ZROK2_LISTING_BINARY") == "" {
		t.Skip("ZROK2_LISTING_BINARY not set; the directory listing scenario runs only through dangerous.linux.bash")
	}
	var missing []string
	get := func(name string) string {
		v := os.Getenv(name)
		if v == "" {
			missing = append(missing, name)
		}
		return v
	}
	s := &settings{
		apiEndpoint: strings.TrimSuffix(get("ZROK2_API_ENDPOINT"), "/"),
		adminToken:  get("ZROK2_ADMIN_TOKEN"),
		binary:      get("ZROK2_LISTING_BINARY"),
		frontend:    get("ZROK2_LISTING_FRONTEND"),
		browser:     get("ZROK2_LISTING_BROWSER"),
		certutil:    get("ZROK2_LISTING_CERTUTIL"),
	}
	if len(missing) > 0 {
		t.Fatalf("the scenario's configuration is incomplete: '%v' not set", strings.Join(missing, "', '"))
	}
	for _, f := range []string{s.binary, s.browser, s.certutil} {
		if info, err := os.Stat(f); err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("'%v' is not an executable file", f)
		}
	}
	return s
}

// scenario is one run's state
type scenario struct {
	*settings
	h            *harness
	zrok         *rest_client_zrok.Zrok
	accountToken string
	home         string
	envZId       string
}

func TestDirectoryListingScenario(t *testing.T) {
	s := loadSettings(t)
	sc := &scenario{settings: s, h: newHarness(os.Getenv("ZROK2_LISTING_REPORT"))}
	sc.h.red.add(s.adminToken)
	api, err := url.Parse(s.apiEndpoint)
	if err != nil || api.Host == "" {
		t.Fatalf("ZROK2_API_ENDPOINT '%v' is not a URL", s.apiEndpoint)
	}
	transport := httptransport.New(api.Host, "/api/v2", []string{api.Scheme})
	transport.Producers["application/zrok.v1+json"] = runtime.JSONProducer()
	transport.Consumers["application/zrok.v1+json"] = runtime.JSONConsumer()
	sc.zrok = rest_client_zrok.New(transport, nil)
	run := fmt.Sprint(time.Now().UnixNano())

	sc.h.logf(t, "the shares run '%v', which reports '%v'", s.binary, sc.version(t))
	sc.enable(t, run)

	// both shares run until the test ends. each worker's own cleanup, registered as it starts, stops it after the
	// browser and the front have stopped; this one, registered first, runs after them all (cleanups run last first)
	sites := map[string]*site{}
	t.Cleanup(func() { sc.released(t) })
	for _, backend := range backends {
		c := newContent(t, t.TempDir(), run+"-"+backend)
		host := sc.share(t, backend, c)
		sites[backend] = &site{backend: backend, host: host, content: c}
	}

	var hosts []string
	for _, backend := range backends {
		hosts = append(hosts, sites[backend].host)
	}
	if sc.h.authority, err = browser.NewAuthority("zrok listing scenario authority"); err != nil {
		t.Fatal(err)
	}
	front, err := browser.NewFront(sc.h.authority, s.frontend, nil, hosts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = front.Close()
		for _, host := range hosts {
			sc.h.logf(t, "the front received %d requests for '%v'", front.Requests(host), host)
		}
	})
	for _, backend := range backends {
		sites[backend].front, sites[backend].authority = front, sc.h.authority.Name
	}
	sc.h.browser, err = browser.Launch(browser.Options{Executable: s.browser, Certutil: s.certutil, Authority: sc.h.authority,
		Hosts: append(hosts, certificateControlHost), Dir: t.TempDir()})
	if err != nil {
		sc.h.fail(t, "launching the browser '%v': %v", s.browser, err)
	}
	t.Cleanup(func() {
		pid := sc.h.browser.PID()
		how, err := sc.h.browser.Close()
		if err != nil {
			t.Error(err)
			if out := sc.h.browser.Output(); out != "" {
				t.Logf("the browser's output, its end:\n%s", lastLines(out, logLines))
			}
			return
		}
		sc.h.logf(t, "the browser (process group '%d') stopped: '%v'; none of its processes remain", pid, how)
	})
	sc.h.logf(t, "the browser is '%v', with a fresh profile; the front is at '%v', forwarding to the frontend at '%v'", sc.h.browser.Product(), front.Address, s.frontend)

	sc.h.check(t, "certificate", func() (problems, string) { return checkCertificate(sc.h.browser, front, certificateControlHost) })
	for _, backend := range backends {
		sc.h.site(t, sites[backend])
	}
	sc.h.faults(t, sites["web"], s.frontend)
	sc.h.requireAll(t, 1+len(backends)*(len(views)+2*len(interactions))+len(faults))
}

// version reports what the candidate's binary says it is
func (sc *scenario) version(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sc.binary, "version")
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		return fmt.Sprintf("unknown (%v)", err)
	}
	if v := versionPattern.FindString(string(out)); v != "" {
		return v
	}
	return "unknown"
}

// env is the environment of every zrok2 the scenario runs: its disposable home and the instance's endpoint, and
// nothing of the step's own, the admin secret included
func (sc *scenario) env() []string {
	return []string{"HOME=" + sc.home, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "ZROK2_API_ENDPOINT=" + sc.apiEndpoint}
}

// enable creates the synthetic account, which is retained, and enables an environment for it with the candidate's
// CLI in a disposable home; the environment is disabled when the test ends, after the shares are released
func (sc *scenario) enable(t *testing.T, run string) {
	t.Helper()
	email := fmt.Sprintf("scenario-%s-listing@zrok.internal", run)
	password := fmt.Sprintf("%x", time.Now().UnixNano()) + "Aa1!"
	sc.h.red.add(password)
	req := admin.NewCreateAccountParams()
	req.Body = admin.CreateAccountBody{Email: email, Password: password}
	created, err := sc.zrok.Admin.CreateAccount(req, httptransport.APIKeyAuth("X-TOKEN", "header", sc.adminToken))
	if err != nil {
		sc.h.fail(t, "creating the synthetic account: %v", err)
	}
	if created.Payload == nil || created.Payload.AccountToken == "" {
		sc.h.fail(t, "creating the synthetic account returned no account token")
	}
	sc.accountToken = created.Payload.AccountToken
	sc.h.red.add(sc.accountToken)
	sc.h.logf(t, "synthetic account '%v', retained", email)

	sc.home = t.TempDir()
	if out, err := sc.command(2*time.Minute, "enable", sc.accountToken, "--headless", "--description", "listing scenario"); err != nil {
		sc.h.fail(t, "'zrok2 enable' failed: %v; its output, redacted:\n%s", err, sc.h.red.redact(lastLines(out, logLines)))
	}
	// from here an environment may exist, whatever follows
	t.Cleanup(func() { sc.disable(t) })
	data, err := os.ReadFile(filepath.Join(sc.home, ".zrok2", "environment.json"))
	var env struct {
		ZId string `json:"ziti_identity"`
	}
	if err != nil || json.Unmarshal(data, &env) != nil || env.ZId == "" {
		sc.h.fail(t, "'zrok2 enable' left no environment in its home (%v)", err)
	}
	sc.envZId = env.ZId
	if e := sc.environment(t); e == nil {
		sc.h.fail(t, "the controller lists no environment '%v' for the account", sc.envZId)
	}
	sc.h.logf(t, "'zrok2 enable' enabled the environment '%v' in a disposable home", sc.envZId)
}

// disable disables the environment with the CLI and requires the controller to list none for the account
func (sc *scenario) disable(t *testing.T) {
	if out, err := sc.command(2*time.Minute, "disable"); err != nil {
		t.Error(sc.h.red.redact(fmt.Sprintf("'zrok2 disable' failed: %v; its output:\n%s", err, lastLines(out, logLines))))
		return
	}
	overview, err := sc.overview()
	if err != nil {
		t.Error(sc.h.red.redact(fmt.Sprintf("reading the account's overview: %v", err)))
		return
	}
	if n := len(overview.Environments); n != 0 {
		t.Errorf("after 'zrok2 disable' the controller lists %d environments for the account", n)
		return
	}
	sc.h.logf(t, "'zrok2 disable' succeeded; the controller lists no environment for the account")
}

// command runs the candidate's zrok2 to completion
func (sc *scenario) command(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, sc.binary, args...)
	cmd.Env = sc.env()
	cmd.Dir = sc.home
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (sc *scenario) overview() (*rest_model_zrok.Overview, error) {
	ok, err := sc.zrok.Metadata.Overview(metadata.NewOverviewParams(), httptransport.APIKeyAuth("X-TOKEN", "header", sc.accountToken))
	if err != nil {
		return nil, err
	}
	return ok.Payload, nil
}

// environment returns the controller's view of the scenario's environment, or nil
func (sc *scenario) environment(t *testing.T) *rest_model_zrok.EnvironmentAndResources {
	t.Helper()
	overview, err := sc.overview()
	if err != nil {
		sc.h.fail(t, "reading the account's overview: %v", err)
	}
	for _, e := range overview.Environments {
		if e.Environment != nil && e.Environment.ZID == sc.envZId {
			return e
		}
	}
	return nil
}

// share starts a public share of the content with the backend, from the candidate's CLI, and waits until the
// controller lists it and the frontend routes its host; it returns the share's host
func (sc *scenario) share(t *testing.T, backend string, c *content) string {
	t.Helper()
	target := c.dir
	if backend == "caddy" {
		// no template of its own: the listing is Caddy's default, as zrok sets it
		target = filepath.Join(t.TempDir(), "Caddyfile")
		caddyfile := fmt.Sprintf("{\n\tadmin off\n}\n\nhttp:// {\n\tbind {{ .ZrokBindAddress }}\n\troot * %s\n\tfile_server browse\n}\n", c.dir)
		if err := os.WriteFile(target, []byte(caddyfile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ch := sc.start(t, backend, "share", "public", target, "--backend-mode", backend, "--headless")
	host, err := ch.await(endpointPattern, shareWait)
	if err != nil {
		sc.h.fail(t, "the '%v' share: %v; its output, redacted:\n%s", backend, err, sc.h.red.redact(ch.tail(logLines)))
	}
	e := sc.environment(t)
	var shr *rest_model_zrok.Share
	if e != nil {
		for _, candidate := range e.Shares {
			for _, endpoint := range candidate.FrontendEndpoints {
				if strings.Contains(endpoint, host) {
					shr = candidate
				}
			}
		}
	}
	if shr == nil || shr.BackendMode != backend || shr.ShareMode != "public" {
		sc.h.fail(t, "the controller lists no public '%v' share at '%v' in the environment '%v'", backend, host, sc.envZId)
	}
	sc.awaitRoute(t, backend, host, ch)
	sc.h.logf(t, "'zrok2 share public --backend-mode %v' shares '%v' at '%v'; the frontend routes it", backend, shr.ShareToken, host)
	return host
}

// awaitRoute waits until the frontend serves the share's listing at its host, as a client of the host would ask
func (sc *scenario) awaitRoute(t *testing.T, backend, host string, ch *child) {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	deadline := time.Now().Add(routingWait)
	last := "no answer"
	for {
		if ch.exited() {
			sc.h.fail(t, "the '%v' share exited (%v); its output, redacted:\n%s", backend, ch.cmd.ProcessState, sc.h.red.redact(ch.tail(logLines)))
		}
		req, _ := http.NewRequest(http.MethodGet, "http://"+sc.frontend+"/", nil)
		req.Host = host
		resp, err := client.Do(req)
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.Contains(string(body), "zrok-wordmark") {
				return
			}
			last = fmt.Sprintf("HTTP %d", resp.StatusCode)
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			sc.h.fail(t, "the frontend at '%v' did not serve the '%v' listing at '%v' within %v; last: %v", sc.frontend, backend, host, routingWait, last)
		}
		time.Sleep(2 * time.Second)
	}
}

// stop stops a share worker, which must exit cleanly on SIGINT
func (sc *scenario) stop(t *testing.T, ch *child) {
	how, clean := ch.stop()
	if !clean {
		t.Errorf("the '%v' share stopped: '%v'; its output, redacted:\n%s", ch.name, how, sc.h.red.redact(ch.tail(logLines)))
		return
	}
	sc.h.logf(t, "the '%v' share stopped: '%v'", ch.name, how)
}

// released requires the controller to list no share in the environment, once every worker has stopped
func (sc *scenario) released(t *testing.T) {
	if sc.envZId == "" {
		return
	}
	overview, err := sc.overview()
	if err != nil {
		t.Error(sc.h.red.redact(fmt.Sprintf("reading the account's overview: %v", err)))
		return
	}
	for _, e := range overview.Environments {
		if e.Environment != nil && e.Environment.ZID == sc.envZId && len(e.Shares) != 0 {
			t.Errorf("after its workers stopped, the controller lists %d shares in the environment '%v'", len(e.Shares), sc.envZId)
			return
		}
	}
	sc.h.logf(t, "the controller lists no share in the environment '%v'", sc.envZId)
}

// child is a long-running zrok2 of the scenario's
type child struct {
	name string
	cmd  *exec.Cmd
	out  *lockedBuffer
	done chan struct{}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// start starts the candidate's zrok2 with args, and registers its stop as the test's cleanup before anything else can
// fail; it is killed if the test process dies
func (sc *scenario) start(t *testing.T, name string, args ...string) *child {
	t.Helper()
	ch := &child{name: name, out: &lockedBuffer{}, done: make(chan struct{})}
	ch.cmd = exec.Command(sc.binary, args...)
	ch.cmd.Env = sc.env()
	ch.cmd.Dir = sc.home
	ch.cmd.Stdout = ch.out
	ch.cmd.Stderr = ch.out
	ch.cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := ch.cmd.Start(); err != nil {
		sc.h.fail(t, "starting the '%v' share: %v", name, err)
	}
	go func() {
		_ = ch.cmd.Wait()
		close(ch.done)
	}()
	t.Cleanup(func() { sc.stop(t, ch) })
	return ch
}

func (ch *child) exited() bool {
	select {
	case <-ch.done:
		return true
	default:
		return false
	}
}

// await waits for the first submatch of pattern in the child's output
func (ch *child) await(pattern *regexp.Regexp, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		if m := pattern.FindStringSubmatch(ch.out.String()); m != nil {
			return m[1], nil
		}
		if ch.exited() {
			return "", fmt.Errorf("it exited (%v) before reporting its endpoint", ch.cmd.ProcessState)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("it reported no endpoint within %v", timeout)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// stop sends the child SIGINT, which it alone receives, and waits for it; it is killed if it does not exit in time.
// it reports how the child stopped, and whether that was cleanly: exit status 0 after SIGINT.
func (ch *child) stop() (string, bool) {
	if ch.exited() {
		return fmt.Sprintf("had already exited (%v)", ch.cmd.ProcessState), false
	}
	_ = ch.cmd.Process.Signal(syscall.SIGINT)
	select {
	case <-ch.done:
		return fmt.Sprintf("exited with status %d after SIGINT", ch.cmd.ProcessState.ExitCode()), ch.cmd.ProcessState.ExitCode() == 0
	case <-time.After(stopWait):
		_ = ch.cmd.Process.Kill()
		<-ch.done
		return fmt.Sprintf("did not exit within %v of SIGINT and was killed", stopWait), false
	}
}

func (ch *child) tail(n int) string { return lastLines(ch.out.String(), n) }

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
