//go:build linux

package proxyscenario

// the end-to-end proxy and telemetry scenario, run against a live instance by dangerous.linux.bash, which gives it the
// instance's admin secret, the address of the instance's frontend, a copy of that frontend's configuration and
// identity, and the candidate's installed zrok2. it creates a synthetic account, enables an environment for it with
// the candidate's own CLI in a disposable home, and from that CLI runs public Caddyfile shares that reverse proxy to a
// synthetic service on loopback:
//
//   - forwarding: one share, reached through a TLS-enabled 'zrok2 access dynamicProxy' of the scenario's own, over
//     HTTP/1.1 and over HTTP/2; a control runs the HTTP/2 check through a TLS front that negotiates only HTTP/1.1,
//     which must fail it;
//   - telemetry: one traced and metered share exporting as it goes to the scenario's collector over TLS;
//   - local: one traced share with 'share public --force-local', whose final trace is held until it is interrupted;
//   - agent: the candidate's agent, with the telemetry settings in its environment, and three traced shares with
//     'share public --force-agent', each released through 'zrok2 agent release share': the first with the collector
//     accepting, the second with it refusing past the agent's graceful-stop allowance, the third with it accepting
//     again.
//
// every share is released and the controller must then list none, the agent is stopped, and once the environment is
// disabled the controller must list no environment for the account. the account is retained, as the inventory's
// 'scenario' class.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-openapi/runtime"
	httptransport "github.com/go-openapi/runtime/client"
	"github.com/michaelquigley/df/dd"
	"github.com/openziti/zrok/v2/internal/proxytest"
	"github.com/openziti/zrok/v2/rest_client_zrok"
	"github.com/openziti/zrok/v2/rest_client_zrok/admin"
	"github.com/openziti/zrok/v2/rest_client_zrok/metadata"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/tests/browser"
)

const (
	shareWait     = 60 * time.Second
	routingWait   = 90 * time.Second
	shareStop     = 30 * time.Second
	requestWait   = 20 * time.Second
	telemetryWait = 30 * time.Second
	logLines      = 40
	// how long the collector refuses from the start of the agent's release: past the agent's 5 s graceful-stop
	// allowance for a public share's worker, with a margin
	refuseAtLeast = 8 * time.Second
	// the healthy scenario's traffic
	meteredRequests = 3
	// the checks the scenario runs: forwarding (3 per protocol and the control), telemetry (spans and metrics), the
	// local final trace, and the agent's final trace, retry and restored export
	checkCount = 2*3 + 1 + 2 + 1 + 3
)

var (
	endpointPattern = regexp.MustCompile(`following endpoints:(?:\\n|\s)+([a-z0-9][a-z0-9.-]*)`)
	versionPattern  = regexp.MustCompile(`v\d+\.\d+\.\d+\S* \[[0-9a-f]+\]`)
)

// settings is what dangerous.linux.bash gives the scenario
type settings struct {
	apiEndpoint    string
	adminToken     string
	binary         string
	frontend       string // the instance's frontend, host:port
	frontendConfig string // a copy of its configuration
	frontendHome   string // a home holding a copy of its identity
}

func loadSettings(t *testing.T) *settings {
	t.Helper()
	if os.Getenv("ZROK2_PROXY_BINARY") == "" {
		t.Skip("ZROK2_PROXY_BINARY not set; the proxy and telemetry scenario runs only through dangerous.linux.bash")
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
		apiEndpoint:    strings.TrimSuffix(get("ZROK2_API_ENDPOINT"), "/"),
		adminToken:     get("ZROK2_ADMIN_TOKEN"),
		binary:         get("ZROK2_PROXY_BINARY"),
		frontend:       get("ZROK2_PROXY_FRONTEND"),
		frontendConfig: get("ZROK2_PROXY_FRONTEND_CONFIG"),
		frontendHome:   get("ZROK2_PROXY_FRONTEND_HOME"),
	}
	if len(missing) > 0 {
		t.Fatalf("the scenario's configuration is incomplete: '%v' not set", strings.Join(missing, "', '"))
	}
	if info, err := os.Stat(s.binary); err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("'%v' is not an executable file", s.binary)
	}
	return s
}

// scenario is one run's state
type scenario struct {
	*settings
	h            *harness
	zrok         *rest_client_zrok.Zrok
	run, marker  string
	accountToken string
	home         string
	envZId       string
	digest       string
	version      string
	work         string // private: configurations, the frontend's certificate and key, its log
	authority    *browser.Authority
	collector    *collector
	service      *proxytest.Backend
	plain        *http.Client
}

func TestProxyScenario(t *testing.T) {
	s := loadSettings(t)
	sc := &scenario{settings: s, h: newHarness(os.Getenv("ZROK2_PROXY_REPORT"))}
	sc.h.red.add(s.adminToken)
	api, err := url.Parse(s.apiEndpoint)
	if err != nil || api.Host == "" {
		t.Fatalf("ZROK2_API_ENDPOINT '%v' is not a URL", s.apiEndpoint)
	}
	transport := httptransport.New(api.Host, "/api/v2", []string{api.Scheme})
	transport.Producers["application/zrok.v1+json"] = runtime.JSONProducer()
	transport.Consumers["application/zrok.v1+json"] = runtime.JSONConsumer()
	sc.zrok = rest_client_zrok.New(transport, nil)
	sc.run = fmt.Sprint(time.Now().UnixNano())
	sc.marker = "proxy-scenario-" + randomHex(6)
	sc.plain = &http.Client{Timeout: requestWait, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}

	sc.verifyBinary(t)
	sc.enable(t)
	sc.prepare(t)

	t.Run("forwarding", sc.forwarding)
	t.Run("telemetry", sc.telemetry)
	t.Run("local", func(t *testing.T) { sc.h.check(t, "final trace", sc.localFinal) })
	t.Run("agent", sc.agent)
	sc.h.requireAll(t, checkCount)
}

// verifyBinary records the candidate's digest and the version it reports
func (sc *scenario) verifyBinary(t *testing.T) {
	t.Helper()
	digest, err := fileDigest(sc.binary)
	if err != nil {
		sc.h.fail(t, "reading '%v': %v", sc.binary, err)
	}
	sc.digest = digest
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sc.binary, "version")
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		sc.h.fail(t, "'%v version' failed: %v", sc.binary, err)
	}
	if sc.version = versionPattern.FindString(string(out)); sc.version == "" {
		sc.h.fail(t, "'%v version' reports no version", sc.binary)
	}
	sc.h.logf(t, "the candidate is '%v', SHA-256 '%v', reporting '%v'", sc.binary, sc.digest, sc.version)
}

func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// requireCandidate fails unless pid runs the candidate's binary, by path and by digest
func (sc *scenario) requireCandidate(t *testing.T, what string, pid int) process {
	t.Helper()
	p, err := identify(pid)
	if err != nil {
		sc.h.fail(t, "identifying %v (pid '%d'): %v", what, pid, err)
	}
	digest, err := fileDigest(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		sc.h.fail(t, "reading the executable of %v (pid '%d'): %v", what, pid, err)
	}
	if abs, _ := filepath.Abs(sc.binary); p.exe != abs || digest != sc.digest {
		sc.h.fail(t, "%v (pid '%d') runs '%v', SHA-256 '%v', not the candidate '%v', SHA-256 '%v'", what, pid, p.exe, digest, abs, sc.digest)
	}
	return p
}

// env is the environment of every zrok2 the scenario runs: its disposable home and the instance's endpoint, and
// nothing of the step's own, the admin secret included. a share process or the agent gets telemetry settings besides.
func (sc *scenario) env() []string {
	return []string{"HOME=" + sc.home, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "ZROK2_API_ENDPOINT=" + sc.apiEndpoint}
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

// enable creates the synthetic account, which is retained, and enables an environment for it with the candidate's CLI
// in a disposable home; the environment is disabled when the test ends, after everything else is released
func (sc *scenario) enable(t *testing.T) {
	t.Helper()
	email := fmt.Sprintf("scenario-%s-proxy@zrok.internal", sc.run)
	password := randomHex(16) + "Aa1!"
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

	// the agent's socket is in the home, and a socket's path is limited to 108 bytes
	home, err := os.MkdirTemp("", "zps-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	sc.home = home
	if out, err := sc.command(2*time.Minute, "enable", sc.accountToken, "--headless", "--description", "proxy scenario"); err != nil {
		sc.h.fail(t, "'zrok2 enable' failed: %v; its output, redacted:\n%s", err, sc.h.red.redact(lastLines(out, logLines)))
	}
	// from here an environment may exist, whatever follows
	t.Cleanup(func() { sc.disable(t) })
	var env environmentFile
	if err := dd.BindFromJSON(&env, filepath.Join(sc.home, ".zrok2", "environment.json")); err != nil || env.ZitiIdentity == "" {
		sc.h.fail(t, "'zrok2 enable' left no environment in its home (%v)", err)
	}
	sc.envZId = env.ZitiIdentity
	if e := sc.environment(t); e == nil {
		sc.h.fail(t, "the controller lists no environment '%v' for the account", sc.envZId)
	}
	sc.h.logf(t, "'zrok2 enable' enabled the environment '%v' in a disposable home", sc.envZId)
}

// environmentFile is what the scenario reads of the environment 'zrok2 enable' writes
type environmentFile struct {
	ZitiIdentity string `dd:"ziti_identity"`
}

// disable disables the environment with the CLI and requires the controller to list none for the account
func (sc *scenario) disable(t *testing.T) {
	if out, err := sc.command(2*time.Minute, "disable"); err != nil {
		sc.h.errorf(t, "'zrok2 disable' failed: %v; its output:\n%s", err, lastLines(out, logLines))
		return
	}
	overview, err := sc.overview()
	if err != nil {
		sc.h.errorf(t, "reading the account's overview: %v", err)
		return
	}
	if n := len(overview.Environments); n != 0 {
		t.Errorf("after 'zrok2 disable' the controller lists %d environments for the account", n)
		return
	}
	sc.h.logf(t, "'zrok2 disable' succeeded; the controller lists no environment for the account")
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

// listed returns the controller's public caddy share in the environment whose token is token or, when token is
// empty, whose endpoint names host; nil when there is none
func (sc *scenario) listed(t *testing.T, token, host string) *rest_model_zrok.Share {
	t.Helper()
	e := sc.environment(t)
	if e == nil {
		return nil
	}
	for _, s := range e.Shares {
		if token != "" && s.ShareToken == token {
			return s
		}
		if token == "" {
			for _, endpoint := range s.FrontendEndpoints {
				if hostOf(endpoint) == host {
					return s
				}
			}
		}
	}
	return nil
}

// hostOf returns the host an endpoint names, whether it is given as a host or a URL
func hostOf(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		endpoint = u.Host
	}
	if h, _, err := net.SplitHostPort(endpoint); err == nil {
		endpoint = h
	}
	return strings.ToLower(endpoint)
}

// prepare starts the scenario's own fixtures: the authority, the collector and the synthetic service
func (sc *scenario) prepare(t *testing.T) {
	t.Helper()
	sc.work = t.TempDir()
	var err error
	if sc.authority, err = browser.NewAuthority("zrok proxy scenario authority"); err != nil {
		t.Fatal(err)
	}
	if sc.collector, err = newCollector(sc.authority, sc.work); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.collector.Close)
	sc.service = proxytest.NewBackend(t)
	// the service's event stream is held open until its client goes away; a stream the path in between never ends
	// would hold the service's Close, so the connections are closed first (cleanups run last first)
	t.Cleanup(sc.service.CloseClientConnections)
	sc.h.logf(t, "the synthetic service listens at '%v'; the collector at '%v', over TLS only, with a certificate from '%v'",
		sc.service.Listener.Addr(), sc.collector.URL, sc.authority.Name)
}

// serviceTraceparent returns the trace context the service received with the request marked marker
func (sc *scenario) serviceTraceparent(marker string) string {
	for _, r := range sc.service.Requests() {
		if r.Header.Get(markerHeader) == marker {
			return r.Header.Get("traceparent")
		}
	}
	return ""
}

// localShare is a 'zrok2 share public --force-local' the scenario runs
type localShare struct {
	*child
	token, host string
	stopped     bool
}

// startLocal shares a Caddyfile of text with 'zrok2 share public --force-local', with extra added to its environment,
// and waits until the controller lists it and the instance's frontend routes it. its stop is the test's cleanup.
func (sc *scenario) startLocal(t *testing.T, label, text string, extra []string) *localShare {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Caddyfile")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	ch, err := startChild(label, sc.binary, sc.home, append(sc.env(), extra...),
		"share", "public", path, "--backend-mode", "caddy", "--headless", "--force-local")
	if err != nil {
		sc.h.fail(t, "starting the '%v' share: %v", label, err)
	}
	ls := &localShare{child: ch}
	t.Cleanup(func() { sc.stopLocal(t, ls) })
	host, err := ch.await(endpointPattern, shareWait)
	if err != nil {
		sc.h.fail(t, "the '%v' share: %v; its output, redacted:\n%s", label, err, sc.h.red.redact(ch.tail(logLines)))
	}
	ls.host = host
	shr := sc.listed(t, "", host)
	if shr == nil || shr.BackendMode != "caddy" || shr.ShareMode != "public" {
		sc.h.fail(t, "the controller lists no public 'caddy' share at '%v' in the environment '%v'", host, sc.envZId)
	}
	ls.token = shr.ShareToken
	sc.requireCandidate(t, fmt.Sprintf("the '%v' share", label), ch.cmd.Process.Pid)
	sc.awaitRoute(t, label, host, ch)
	sc.h.logf(t, "'zrok2 share public --force-local' (pid '%d', the candidate) shares '%v' at '%v'; the frontend routes it", ch.cmd.Process.Pid, ls.token, host)
	return ls
}

// stopLocal interrupts a local share, which must exit cleanly, and requires the controller to list it no longer; it
// returns how long the share took to stop
func (sc *scenario) stopLocal(t *testing.T, ls *localShare) time.Duration {
	if ls.stopped {
		return 0
	}
	ls.stopped = true
	how, clean, took := ls.stop(shareStop)
	if !clean {
		sc.h.errorf(t, "the '%v' share stopped: '%v'; its output, redacted:\n%s", ls.name, how, ls.tail(logLines))
		return took
	}
	if ls.token != "" && sc.listed(t, ls.token, "") != nil {
		sc.h.errorf(t, "after the '%v' share stopped, the controller still lists '%v'", ls.name, ls.token)
		return took
	}
	sc.h.logf(t, "the '%v' share stopped in %v: '%v'; the controller no longer lists '%v'", ls.name, took.Round(time.Millisecond), how, ls.token)
	return took
}

// awaitRoute waits until the instance's frontend serves the service at the share's host
func (sc *scenario) awaitRoute(t *testing.T, label, host string, ch *child) {
	t.Helper()
	deadline := time.Now().Add(routingWait)
	last := "no answer"
	for {
		if ch != nil && ch.exited() {
			sc.h.fail(t, "the '%v' share exited (%v); its output, redacted:\n%s", label, ch.cmd.ProcessState, sc.h.red.redact(ch.tail(logLines)))
		}
		req, _ := http.NewRequest(http.MethodGet, "http://"+sc.frontend+"/hello", nil)
		req.Host = host
		req.Header.Set(markerHeader, sc.marker+"-route")
		resp, err := sc.plain.Do(req)
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && string(body) == "hello" {
				return
			}
			last = fmt.Sprintf("HTTP %d", resp.StatusCode)
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			sc.h.fail(t, "the frontend at '%v' did not route '%v' to the '%v' share within %v; last: %v", sc.frontend, host, label, routingWait, last)
		}
		time.Sleep(2 * time.Second)
	}
}

// forwarding runs the forwarding checks for each protocol through the scenario's TLS frontend, and the fall back
// control through a front that negotiates only HTTP/1.1
func (sc *scenario) forwarding(t *testing.T) {
	ls := sc.startLocal(t, "forward", caddyfile(sc.service.Listener.Addr().String(), false, false), nil)
	address, stop := sc.startTLSFrontend(t, ls.host)
	_, port, _ := net.SplitHostPort(address)
	base := "https://" + net.JoinHostPort(ls.host, port)
	for _, p := range protocols {
		f := &forwarding{client: tlsClient(p, address, sc.authority.Roots()), base: base, service: sc.service, proto: p, marker: sc.marker + "-forward", wait: requestWait}
		t.Run(p.name, func(t *testing.T) {
			for _, c := range f.checks() {
				sc.h.check(t, c.name, func(*testing.T) (problems, string) { return c.run() })
			}
		})
	}

	front, err := browser.NewFront(sc.authority, sc.frontend, nil, ls.host)
	if err != nil {
		sc.h.fail(t, "starting the HTTP/1.1 front: %v", err)
	}
	f := &forwarding{client: tlsClient(http2, front.Address, sc.authority.Roots()), base: "https://" + net.JoinHostPort(ls.host, front.Port()),
		service: sc.service, proto: http2, marker: sc.marker + "-fallback", wait: requestWait}
	sc.h.control(t, "fallback", "a TLS front that speaks only HTTP/1.1, before the instance's frontend", f.response, fallbackCaught)
	_ = front.Close()

	stop()
	sc.stopLocal(t, ls)
}

// startTLSFrontend starts the scenario's TLS dynamicProxy with a certificate for host, and waits until it routes host
// to the service; it returns the frontend's address and its stop, which is also the test's cleanup
func (sc *scenario) startTLSFrontend(t *testing.T, host string) (string, func()) {
	t.Helper()
	d, err := loadDeployedFrontend(sc.frontendConfig)
	if err != nil {
		sc.h.fail(t, "%v", err)
	}
	sc.h.red.add(d.amqpPassword())
	listen, err := freeAddress()
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(sc.work, "frontend.crt"), filepath.Join(sc.work, "frontend.key")
	if err := writeServerCertificate(sc.authority, host, certPath, keyPath); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(sc.work, "frontend.yml")
	if err := writeConfiguration(config, newTLSFrontendConfiguration(d, listen, identityPath(sc.frontendHome, d.Identity), certPath, keyPath)); err != nil {
		t.Fatal(err)
	}
	p, err := startFrontend(sc.binary, sc.frontendHome, sc.work, config, filepath.Join(sc.work, "frontend.log"))
	if err != nil {
		sc.h.fail(t, "starting the TLS frontend: %v", err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			how := p.stop()
			sc.h.logf(t, "the TLS frontend stopped: '%v'", how)
		})
	}
	t.Cleanup(stop)
	failed := func(format string, args ...any) {
		t.Helper()
		sc.h.fail(t, "%v; the frontend's output, redacted:\n%s", fmt.Sprintf(format, args...), sc.h.red.redact(p.tail(logLines)))
	}
	if err := p.awaitTLS(listen, host, sc.authority.Roots()); err != nil {
		failed("%v", err)
	}
	sc.requireCandidate(t, "the TLS frontend", p.cmd.Process.Pid)

	// routing: the frontend loads its mappings from the controller and its own AMQP queue
	_, port, _ := net.SplitHostPort(listen)
	f := &forwarding{client: tlsClient(http1, listen, sc.authority.Roots()), base: "https://" + net.JoinHostPort(host, port), service: sc.service,
		proto: http1, marker: sc.marker + "-route", wait: requestWait}
	deadline := time.Now().Add(routingWait)
	for {
		if p.exited() {
			failed("the TLS frontend exited (%v)", p.cmd.ProcessState)
		}
		found, _ := f.response()
		if len(found) == 0 {
			break
		}
		if time.Now().After(deadline) {
			failed("the TLS frontend at '%v' did not route '%v' within %v; last: %v", listen, host, routingWait, strings.Join(found, "; "))
		}
		time.Sleep(2 * time.Second)
	}
	sc.h.logf(t, "'zrok2 access dynamicProxy' (pid '%d', the candidate) terminates TLS at '%v' with a certificate for '%v' from the scenario's authority, and routes it",
		p.cmd.Process.Pid, listen, host)
	return listen, stop
}

// telemetry runs a traced and metered share that exports as it goes, sends it marked requests, and checks the spans
// and the metrics the collector accepted
func (sc *scenario) telemetry(t *testing.T) {
	ls := sc.startLocal(t, "telemetry", caddyfile(sc.service.Listener.Addr().String(), true, true), telemetryEnv(sc.collector, liveDelay, liveEvery))
	var sent []traced
	for i := 1; i <= meteredRequests; i++ {
		tr := newTraced(fmt.Sprintf("%v-telemetry-%d", sc.marker, i))
		if err := tr.send(sc.plain, sc.frontend, ls.host, meteredMethod); err != nil {
			sc.h.fail(t, "sending the marked request '%v': %v", tr.marker, err)
		}
		sent = append(sent, tr)
	}
	sc.h.check(t, "spans", func(*testing.T) (problems, string) {
		return poll(telemetryWait, func() (problems, string) { return checkSpans(sc.collector.snapshot(), sent, sc.serviceTraceparent) })
	})
	sc.h.check(t, "metrics", func(*testing.T) (problems, string) {
		return poll(telemetryWait, func() (problems, string) { return checkMetrics(sc.collector.snapshot(), len(sent)) })
	})
	sc.stopLocal(t, ls)
}

// poll runs fn until it finds no problem or within has passed, and returns its last outcome
func poll(within time.Duration, fn func() (problems, string)) (problems, string) {
	deadline := time.Now().Add(within)
	for {
		p, line := fn()
		if len(p) == 0 || time.Now().After(deadline) {
			return p, line
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// localFinal shares with 'share public --force-local' and its telemetry queued, sends a final traced request, and
// interrupts the share, which must deliver the trace to the collector as it stops
func (sc *scenario) localFinal(t *testing.T) (problems, string) {
	ls := sc.startLocal(t, "final-local", caddyfile(sc.service.Listener.Addr().String(), true, false), telemetryEnv(sc.collector, queuedDelay, queuedDelay))
	tr := newTraced(sc.marker + "-final-local")
	var p problems
	if err := tr.send(sc.plain, sc.frontend, ls.host, http.MethodGet); err != nil {
		p.add("sending the final request: %v", err)
		return p, ""
	}
	if p = checkQueued(sc.collector.snapshot(), tr); len(p) > 0 {
		return p, ""
	}
	took := sc.stopLocal(t, ls)
	if p = checkDelivered(sc.collector.snapshot(), tr); len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("the final trace '%v' had not reached the collector when the share was interrupted; the share stopped in %v, and the collector had accepted it",
		tr.traceID, took.Round(time.Millisecond))
}

// agent starts the candidate's agent with the telemetry settings, queued, in its environment, and runs the three agent
// checks against it
func (sc *scenario) agent(t *testing.T) {
	a := sc.startAgent(t)
	sc.h.check(t, "final trace", func(t *testing.T) (problems, string) { return sc.agentFinal(t, a, "final-agent") })
	sc.h.check(t, "retry", func(t *testing.T) (problems, string) { return sc.agentRetry(t, a) })
	sc.h.check(t, "restored", func(t *testing.T) (problems, string) { return sc.agentFinal(t, a, "restored") })
	sc.stopAgent(t, a)
}

// startAgent starts the candidate's agent in the scenario's environment, and requires it to report the candidate's
// version and to run the candidate's binary
func (sc *scenario) startAgent(t *testing.T) *agentProcess {
	t.Helper()
	env := append(sc.env(), telemetryEnv(sc.collector, queuedDelay, queuedDelay)...)
	ch, err := startChild("agent", sc.binary, sc.home, env, "agent", "start")
	if err != nil {
		sc.h.fail(t, "starting the agent: %v", err)
	}
	client, conn, err := connectAgent(sc.home)
	if err != nil {
		_, _, _ = ch.stop(agentStop)
		sc.h.fail(t, "connecting to the agent: %v", err)
	}
	a := &agentProcess{child: ch, client: client, conn: conn}
	t.Cleanup(func() { sc.stopAgent(t, a) })
	v, err := a.awaitVersion()
	if err != nil {
		sc.h.fail(t, "%v; its output, redacted:\n%s", err, sc.h.red.redact(ch.tail(logLines)))
	}
	if v != sc.version {
		sc.h.fail(t, "the agent reports '%v', not the candidate's '%v'", v, sc.version)
	}
	sc.requireCandidate(t, "the agent", ch.cmd.Process.Pid)
	sc.h.logf(t, "the agent (pid '%d') runs the candidate and reports '%v'; its environment, which its workers inherit, holds the telemetry settings, queued until a worker stops",
		ch.cmd.Process.Pid, v)
	return a
}

// stopAgent interrupts the agent, which must exit cleanly
func (sc *scenario) stopAgent(t *testing.T, a *agentProcess) {
	if a.stopped {
		return
	}
	a.stopped = true
	_ = a.conn.Close()
	how, clean, took := a.stop(agentStop)
	if !clean {
		sc.h.errorf(t, "the agent stopped: '%v'; its output, redacted:\n%s", how, a.tail(logLines))
		return
	}
	sc.h.logf(t, "the agent stopped in %v: '%v'", took.Round(time.Millisecond), how)
}

// agentShare is a share the agent holds for the scenario
type agentShare struct {
	label, token, host string
	worker             process
	released           bool
}

// shareThroughAgent asks the agent for a traced public share with 'share public --force-agent', and waits until the
// agent reports it active, the controller lists it, its worker is identified as the agent's child running the
// candidate, and the instance's frontend routes it. its release is the test's cleanup, if the test does not release it.
func (sc *scenario) shareThroughAgent(t *testing.T, a *agentProcess, label string) *agentShare {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Caddyfile")
	if err := os.WriteFile(path, []byte(caddyfile(sc.service.Listener.Addr().String(), true, false)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := sc.command(2*time.Minute, "share", "public", path, "--backend-mode", "caddy", "--force-agent"); err != nil {
		sc.h.fail(t, "'zrok2 share public --force-agent' failed: %v; its output, redacted:\n%s", err, sc.h.red.redact(lastLines(out, logLines)))
	}
	detail, err := a.awaitShare(path)
	if err != nil {
		sc.h.fail(t, "after 'zrok2 share public --force-agent' returned: %v", err)
	}
	s := &agentShare{label: label, token: detail.GetToken(), host: hostOf(detail.GetFrontendEndpoint()[0])}
	t.Cleanup(func() {
		if !s.released {
			if out, err := sc.command(time.Minute, "agent", "release", "share", s.token); err != nil {
				sc.h.errorf(t, "releasing '%v' when the test ended: %v; %v", s.token, err, oneLine(out, 200))
			}
		}
	})
	if shr := sc.listed(t, s.token, ""); shr == nil || shr.BackendMode != "caddy" || shr.ShareMode != "public" {
		sc.h.fail(t, "the controller lists no public 'caddy' share '%v' in the environment '%v'", s.token, sc.envZId)
	}
	w, args, err := findWorker(a.cmd.Process.Pid, s.token)
	if err != nil {
		sc.h.fail(t, "%v", err)
	}
	sc.requireCandidate(t, fmt.Sprintf("the worker of '%v'", s.token), w.pid)
	s.worker = w
	sc.awaitRoute(t, label, s.host, nil)
	sc.h.logf(t, "'zrok2 share public --force-agent' returned once the agent took the share; the agent holds '%v' at '%v', active, and its child (pid '%d', the candidate) '%v' serves it; the frontend routes it",
		s.token, s.host, w.pid, strings.Join(args[1:4], " "))
	return s
}

// release releases the share through 'zrok2 agent release share', watching from start whether its worker runs. it
// returns how long the release took, what was seen of the worker, and what the command returned.
func (sc *scenario) release(s *agentShare, start time.Time) (time.Duration, observation, error, string) {
	stop := make(chan struct{})
	seen := watch(s.worker, start, stop)
	out, err := sc.command(time.Minute, "agent", "release", "share", s.token)
	elapsed := time.Since(start)
	if err == nil {
		s.released = true
	}
	var o observation
	select {
	case o = <-seen:
	case <-time.After(5 * time.Second):
		close(stop)
		o = <-seen
	}
	return elapsed, o, err, out
}

// notGone describes a worker that was not confirmed gone
func notGone(w process, o observation) string {
	if o.err != nil {
		return fmt.Sprintf("the worker (pid '%d') could not be inspected after the release, so its exit is not established: %v", w.pid, o.err)
	}
	return fmt.Sprintf("the worker (pid '%d') was still running after the release", w.pid)
}

// controllerHolds adds a problem if the agent's status still lists the share, and reports whether the controller
// still lists it
func (sc *scenario) controllerHolds(t *testing.T, a *agentProcess, s *agentShare, p *problems) bool {
	held, err := a.holds(s.token)
	if err != nil {
		p.add("reading the agent's status: %v", err)
	} else if held {
		p.add("the agent still lists '%v'", s.token)
	}
	return sc.listed(t, s.token, "") != nil
}

// agentFinal shares through the agent, sends a final traced request, and releases the share, whose worker must
// deliver the trace to the collector as it stops
func (sc *scenario) agentFinal(t *testing.T, a *agentProcess, label string) (problems, string) {
	s := sc.shareThroughAgent(t, a, label)
	tr := newTraced(sc.marker + "-" + label)
	var p problems
	if err := tr.send(sc.plain, sc.frontend, s.host, http.MethodGet); err != nil {
		p.add("sending the final request: %v", err)
		return p, ""
	}
	if p = checkQueued(sc.collector.snapshot(), tr); len(p) > 0 {
		return p, ""
	}
	elapsed, seen, err, out := sc.release(s, time.Now())
	if err != nil {
		p.add("'zrok2 agent release share' failed after %v: %v; %v", elapsed.Round(time.Millisecond), err, oneLine(out, 200))
	}
	if seen.after < 0 {
		p.add("%v", notGone(s.worker, seen))
	}
	if sc.controllerHolds(t, a, s, &p) {
		p.add("the controller still lists '%v' after the release", s.token)
	}
	p = append(p, checkDelivered(sc.collector.snapshot(), tr)...)
	if len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("the final trace '%v' had not reached the collector when the share was released; the release took %v, the worker was gone %v after it began, the collector had accepted the trace, and neither the agent (pid '%d') nor the controller lists '%v'",
		tr.traceID, elapsed.Round(time.Millisecond), seen.after.Round(10*time.Millisecond), a.cmd.Process.Pid, s.token)
}

// agentRetry shares through the agent, sends a final traced request, and releases the share while the collector
// refuses every export, from the start of the release until past the agent's graceful-stop allowance; every refusal
// falls within the window measured from start
func (sc *scenario) agentRetry(t *testing.T, a *agentProcess) (problems, string) {
	s := sc.shareThroughAgent(t, a, "retry")
	tr := newTraced(sc.marker + "-retry")
	var p problems
	if err := tr.send(sc.plain, sc.frontend, s.host, http.MethodGet); err != nil {
		p.add("sending the final request: %v", err)
		return p, ""
	}
	if p = checkQueued(sc.collector.snapshot(), tr); len(p) > 0 {
		return p, ""
	}
	start := time.Now()
	sc.collector.setRefusing(true)
	elapsed, seen, err, out := sc.release(s, start)
	if wait := time.Until(start.Add(refuseAtLeast)); wait > 0 {
		time.Sleep(wait)
	}
	refusedFor := time.Since(start)
	sc.collector.setRefusing(false)
	if err != nil {
		err = fmt.Errorf("%v; %v", err, oneLine(out, 200))
	}
	o := retryOutcome{released: err, elapsed: elapsed, worker: s.worker, seen: seen, refusedFor: refusedFor}
	o.refused, o.accepted, o.firstAttempt = attempts(sc.collector.snapshot(), tr.traceID, start)
	o.shareListed = sc.controllerHolds(t, a, s, &p)
	found, line := o.evaluate()
	p = append(p, found...)
	if len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("agent (pid '%d'), '%v': %v", a.cmd.Process.Pid, s.token, line)
}

// lockedBuffer collects a child's output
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
