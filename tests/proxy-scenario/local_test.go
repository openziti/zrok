//go:build linux

package proxyscenario

// the scenario's checks, held to their faults without an instance. each forwarding check runs against the synthetic
// service through a local TLS front that does what the scenario's frontend must, then through one that breaks one
// thing: negotiates only HTTP/1.1, drops the trailers, buffers the stream, or answers without forwarding. the
// collector is fed by the OpenTelemetry exporters themselves, configured from the environment as a share process is.
// the judgements on exports, the final trace and the agent's release are fed records with one fault each. the worker
// is found and watched as the agent's child would be, with a stand-in the test starts.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openziti/zrok/v2/internal/proxytest"
	"github.com/openziti/zrok/v2/tests/browser"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const localHost = "share.proxy-scenario.test"

// fakeWorkerEnv makes the test binary a stand-in for a share worker: it waits, with whatever command line it was
// given, until its stdin closes
const fakeWorkerEnv = "ZROK2_PROXY_SCENARIO_FAKE_WORKER"

func init() {
	if os.Getenv(fakeWorkerEnv) == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
}

// localFront starts a TLS front for localHost with a certificate from authority, negotiating HTTP/2 and HTTP/1.1,
// that reverse proxies to the service as change leaves it
func localFront(t *testing.T, authority *browser.Authority, service *proxytest.Backend, change func(*httputil.ReverseProxy)) string {
	t.Helper()
	target, _ := url.Parse(service.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	if change != nil {
		change(proxy)
	}
	cert, err := authority.Certificate(localHost)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(proxy)
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	t.Cleanup(srv.CloseClientConnections)
	return srv.Listener.Addr().String()
}

func localForwarding(t *testing.T, authority *browser.Authority, service *proxytest.Backend, address, port string, p protocol) *forwarding {
	return &forwarding{client: tlsClient(p, address, authority.Roots()), base: "https://" + localHost + ":" + port, service: service,
		proto: p, marker: "local-" + randomHex(4), wait: 3 * time.Second}
}

func portOf(address string) string { return address[strings.LastIndex(address, ":")+1:] }

func TestForwardingChecks(t *testing.T) {
	authority, err := browser.NewAuthority("zrok proxy scenario local authority")
	if err != nil {
		t.Fatal(err)
	}
	service := proxytest.NewBackend(t)
	t.Cleanup(service.CloseClientConnections)

	t.Run("a front that forwards everything passes every check over both protocols", func(t *testing.T) {
		address := localFront(t, authority, service, nil)
		for _, p := range protocols {
			f := localForwarding(t, authority, service, address, portOf(address), p)
			for _, c := range f.checks() {
				if found, line := c.run(); len(found) > 0 {
					t.Errorf("'%v' '%v': %v", p.name, c.name, strings.Join(found, "; "))
				} else if !slices.ContainsFunc(p.alpn, func(a string) bool { return strings.HasPrefix(line, "'"+p.proto+"' over '"+a+"'") }) {
					t.Errorf("'%v' '%v' reports '%v'", p.name, c.name, line)
				}
			}
		}
	})

	t.Run("an HTTP/1.1 front fails the HTTP/2 control's check for the fall back alone", func(t *testing.T) {
		front, err := browser.NewFront(authority, service.Listener.Addr().String(), nil, localHost)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = front.Close() })
		f := localForwarding(t, authority, service, front.Address, front.Port(), http2)
		if found, line := expectFault("an HTTP/1.1 front", f.response, fallbackCaught); len(found) > 0 {
			t.Errorf("the control did not pass: %v", strings.Join(found, "; "))
		} else if !strings.Contains(line, "failed as it must") {
			t.Errorf("the control reports '%v'", line)
		}
		// the same front, held to HTTP/1.1, is a working front
		if found, _ := localForwarding(t, authority, service, front.Address, front.Port(), http1).response(); len(found) > 0 {
			t.Errorf("over HTTP/1.1: %v", strings.Join(found, "; "))
		}
	})

	faults := []struct {
		name, check, says string
		change            func(*httputil.ReverseProxy)
	}{
		{"trailers dropped", "trailers", "the trailer", func(rp *httputil.ReverseProxy) {
			rp.ModifyResponse = func(resp *http.Response) error {
				if resp.Request.URL.Path != "/trailers" {
					return nil
				}
				// the service's transport sets the trailers when the body ends, so the body is read before they go
				data, err := io.ReadAll(resp.Body)
				if err != nil {
					return err
				}
				resp.Body = io.NopCloser(strings.NewReader(string(data)))
				resp.Trailer = nil
				resp.Header.Del("Trailer")
				return nil
			}
		}},
		{"stream buffered", "streaming", "did not arrive", func(rp *httputil.ReverseProxy) {
			rp.ModifyResponse = func(resp *http.Response) error {
				data, _ := io.ReadAll(resp.Body)
				resp.Body = io.NopCloser(strings.NewReader(string(data)))
				return nil
			}
		}},
		{"event incomplete", "streaming", "did not arrive complete", func(rp *httputil.ReverseProxy) {
			rp.ModifyResponse = func(resp *http.Response) error {
				if resp.Request.URL.Path == "/events" {
					resp.Body = &incompleteEvent{body: resp.Body}
				}
				return nil
			}
		}},
		{"answered without forwarding", "response", "the service received no request", func(rp *httputil.ReverseProxy) {
			rp.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
				h := http.Header{"X-Backend": {"ok"}}
				return &http.Response{StatusCode: 200, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: h,
					Body: io.NopCloser(strings.NewReader("hello")), Request: r}, nil
			})
		}},
	}
	for _, fault := range faults {
		t.Run(fault.name+" fails the "+fault.check+" check for that alone, over both protocols", func(t *testing.T) {
			address := localFront(t, authority, service, fault.change)
			for _, p := range protocols {
				f := localForwarding(t, authority, service, address, portOf(address), p)
				for _, c := range f.checks() {
					found, _ := c.run()
					if c.name != fault.check {
						continue
					}
					if len(found) == 0 {
						t.Errorf("'%v' '%v' passed", p.name, c.name)
					}
					for _, problem := range found {
						if !strings.Contains(problem, fault.says) {
							t.Errorf("'%v' '%v' failed for another reason: %v", p.name, c.name, problem)
						}
					}
				}
			}
		})
	}
}

// incompleteEvent passes on the service's first event without the blank line that ends it, and then holds the stream
// open as the service does
type incompleteEvent struct {
	body io.ReadCloser
	sent bool
}

func (e *incompleteEvent) Read(p []byte) (int, error) {
	if e.sent {
		return e.body.Read(p)
	}
	whole := make([]byte, len(firstEvent))
	if _, err := io.ReadFull(e.body, whole); err != nil {
		return 0, err
	}
	e.sent = true
	return copy(p, strings.TrimSuffix(string(whole), "\n")), nil
}

func (e *incompleteEvent) Close() error { return e.body.Close() }

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// newLocalCollector starts a collector and points this test's OpenTelemetry environment at it, as a share's is
func newLocalCollector(t *testing.T) *collector {
	t.Helper()
	authority, err := browser.NewAuthority("zrok proxy scenario local authority")
	if err != nil {
		t.Fatal(err)
	}
	c, err := newCollector(authority, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "OTEL_") {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}
	for _, kv := range telemetryEnv(c, liveDelay, liveEvery) {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	// a refused export gives up after two seconds here, not the default ten
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "2000")
	return c
}

func TestCollector(t *testing.T) {
	c := newLocalCollector(t)
	ctx := context.Background()
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(exporter)))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	emit := func(marker string, timeout time.Duration) traced {
		tr := newTraced(marker)
		tid, _ := trace.TraceIDFromHex(tr.traceID)
		sid, _ := trace.SpanIDFromHex(tr.parentID)
		parent := trace.ContextWithRemoteSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, Remote: true}))
		exportCtx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		_, s := provider.Tracer("local").Start(exportCtx, spanName)
		s.SetAttributes(attribute.String("marker", marker))
		s.End()
		return tr
	}

	t.Run("an export the collector accepts is delivered, over TLS, with its context and marker", func(t *testing.T) {
		tr := emit("accepted", 5*time.Second)
		if p := checkDelivered(c.snapshot(), tr); len(p) > 0 {
			t.Error(strings.Join(p, "; "))
		}
		for _, e := range c.snapshot() {
			if e.TLS == "" {
				t.Error("an export came without TLS")
			}
		}
	})

	t.Run("an export the collector refuses is an attempt, not a delivery", func(t *testing.T) {
		c.setRefusing(true)
		start := time.Now()
		tr := emit("refused", 2*time.Second)
		c.setRefusing(false)
		refused, accepted, first := attempts(c.snapshot(), tr.traceID, start)
		if refused == 0 || accepted != 0 || first < 0 {
			t.Errorf("%d refused and %d accepted, the first after %v; want refused, none accepted", refused, accepted, first)
		}
		if p := checkDelivered(c.snapshot(), tr); len(p) == 0 {
			t.Error("a refused export counts as delivered")
		}
		if p := checkQueued(c.snapshot(), tr); len(p) == 0 {
			t.Error("a refused attempt counts as still queued")
		}
	})

	t.Run("a metrics export counts the requests by method and status", func(t *testing.T) {
		exporter, err := otlpmetrichttp.New(ctx)
		if err != nil {
			t.Fatal(err)
		}
		periodic := sdkmetric.NewPeriodicReader(exporter, sdkmetric.WithInterval(time.Hour))
		meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(periodic))
		h, err := meters.Meter("local").Float64Histogram(requestMetric)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < meteredRequests; i++ {
			h.Record(ctx, 0.01, metricAttributes(meteredMethod, "200"))
		}
		h.Record(ctx, 0.01, metricAttributes(http.MethodGet, "200"))
		if err := meters.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		if p, _ := checkMetrics(c.snapshot(), meteredRequests); len(p) > 0 {
			t.Error(strings.Join(p, "; "))
		}
		if p, _ := checkMetrics(c.snapshot(), meteredRequests+1); len(p) == 0 {
			t.Error("a count off by one passes")
		}
	})
}

func metricAttributes(method, code string) metric.RecordOption {
	return metric.WithAttributeSet(attribute.NewSet(attribute.String("method", method), attribute.String("code", code)))
}

func TestTelemetryJudgements(t *testing.T) {
	tr := newTraced("marked")
	good := span{TraceID: tr.traceID, SpanID: "0102030405060708", ParentID: tr.parentID, Name: spanName, Attributes: map[string]string{"marker": tr.marker}}
	accepted := export{Path: "/v1/traces", TLS: "TLS 1.3", Accepted: true, Spans: []span{good}}
	refused := accepted
	refused.Accepted = false
	saw := func(string) string { return "00-" + tr.traceID + "-0102030405060708-01" }

	t.Run("spans", func(t *testing.T) {
		if p, _ := checkSpans([]export{accepted}, []traced{tr}, saw); len(p) > 0 {
			t.Errorf("a good span fails: %v", p)
		}
		wrongParent := accepted
		wrongParent.Spans = []span{good}
		wrongParent.Spans[0].ParentID = "ffffffffffffffff"
		plaintext := accepted
		plaintext.TLS = ""
		for name, c := range map[string]struct {
			exports []export
			saw     func(string) string
		}{
			"only refused":            {[]export{refused}, saw},
			"another parent":          {[]export{wrongParent}, saw},
			"over plaintext":          {[]export{plaintext}, saw},
			"not seen by the service": {[]export{accepted}, func(string) string { return "" }},
		} {
			if p, _ := checkSpans(c.exports, []traced{tr}, c.saw); len(p) == 0 {
				t.Errorf("%v: passes", name)
			}
		}
	})

	t.Run("final trace", func(t *testing.T) {
		if p := checkQueued(nil, tr); len(p) > 0 {
			t.Errorf("nothing exported is not queued: %v", p)
		}
		for name, exports := range map[string][]export{"accepted": {accepted}, "refused": {refused}} {
			if p := checkQueued(exports, tr); len(p) == 0 {
				t.Errorf("a trace already %v counts as queued", name)
			}
		}
		if p := checkDelivered([]export{refused, accepted}, tr); len(p) > 0 {
			t.Errorf("an accepted trace is not delivered: %v", p)
		}
		if p := checkDelivered([]export{refused}, tr); len(p) == 0 {
			t.Error("a refused trace counts as delivered")
		}
	})

	t.Run("the agent's release during a retry", func(t *testing.T) {
		lost := retryOutcome{elapsed: 5200 * time.Millisecond, worker: process{pid: 4242}, seen: observation{after: 5100 * time.Millisecond}, refused: 2,
			firstAttempt: 30 * time.Millisecond, refusedFor: 8 * time.Second}
		if p, line := lost.evaluate(); len(p) > 0 {
			t.Errorf("a lost final batch fails: %v", p)
		} else if !strings.Contains(line, "the final batch was lost") {
			t.Errorf("the outcome reads '%v'", line)
		}
		delivered := lost
		delivered.accepted = 1
		if p, line := delivered.evaluate(); len(p) > 0 || !strings.Contains(line, "delivered") {
			t.Errorf("a delivered final batch: %v, '%v'", p, line)
		}
		for name, c := range map[string]struct {
			change func(*retryOutcome)
			says   string
		}{
			"the worker still running":    {func(o *retryOutcome) { o.seen = observation{after: -1} }, "was still running"},
			"the worker not inspectable":  {func(o *retryOutcome) { o.seen = observation{after: -1, err: os.ErrPermission} }, "its exit is not established"},
			"the share still listed":      {func(o *retryOutcome) { o.shareListed = true }, "still lists the share"},
			"no attempt to export":        {func(o *retryOutcome) { o.refused, o.firstAttempt = 0, -1 }, "refused no export"},
			"only an accepted export":     {func(o *retryOutcome) { o.refused, o.firstAttempt, o.accepted = 0, -1, 1 }, "refused no export"},
			"a refusal before the window": {func(o *retryOutcome) { o.firstAttempt = -10 * time.Millisecond }, "outside the refusal window"},
			"a refusal after the window":  {func(o *retryOutcome) { o.firstAttempt = 9 * time.Second }, "outside the refusal window"},
			"a short refusal window":      {func(o *retryOutcome) { o.refusedFor = time.Second }, "not at least"},
			"the release failing":         {func(o *retryOutcome) { o.released = fmt.Errorf("worker exit is unconfirmed") }, "failed after"},
		} {
			o := lost
			c.change(&o)
			if p, _ := o.evaluate(); len(p) != 1 || !strings.Contains(p[0], c.says) {
				t.Errorf("with %v: %v, not one problem saying '%v'", name, p, c.says)
			}
		}
	})
}

func TestWorkerIdentification(t *testing.T) {
	token := "tok" + randomHex(4)
	cmd := exec.Command(os.Args[0])
	cmd.Args = []string{"zrok2", "share", "public", "--subordinate", "--share-token", token, "-b", "caddy", "/tmp/Caddyfile"}
	cmd.Env = append(os.Environ(), fakeWorkerEnv+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = stdin.Close(); <-exited })

	if _, _, err := findWorker(os.Getpid(), "another"); err == nil {
		t.Error("a worker for another token was found")
	}
	var w process
	deadline := time.Now().Add(5 * time.Second)
	for {
		if w, _, err = findWorker(os.Getpid(), token); err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if w.pid != cmd.Process.Pid || w.ppid != os.Getpid() {
		t.Errorf("found '%d', the child of '%d', not '%d'", w.pid, w.ppid, cmd.Process.Pid)
	}
	if self, _ := os.Executable(); w.exe != self {
		t.Errorf("the worker runs '%v', not '%v'", w.exe, self)
	}

	stop := make(chan struct{})
	seen := watch(w, time.Now(), stop)
	time.Sleep(100 * time.Millisecond)
	close(stop)
	if o := <-seen; o.after >= 0 || o.err != nil {
		t.Errorf("a running worker was seen as %+v", o)
	}

	// a running worker that cannot be inspected is not taken as gone
	readStat = func(int) ([]byte, error) {
		return nil, &fs.PathError{Op: "open", Path: "/proc/stat", Err: os.ErrPermission}
	}
	stop = make(chan struct{})
	seen = watch(w, time.Now(), stop)
	time.Sleep(100 * time.Millisecond)
	close(stop)
	o := <-seen
	if gone, err := w.gone(); gone || !errors.Is(err, os.ErrPermission) {
		t.Errorf("an uninspectable worker reads as gone '%v', with '%v'", gone, err)
	}
	readStat = func(pid int) ([]byte, error) { return os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)) }
	if o.after >= 0 || !errors.Is(o.err, os.ErrPermission) {
		t.Errorf("an uninspectable worker was seen as %+v", o)
	} else if line := notGone(w, o); !strings.Contains(line, "its exit is not established") {
		t.Errorf("an uninspectable worker reads '%v'", line)
	}
	// another process on the worker's PID is not the worker
	if gone, err := (process{pid: w.pid, started: w.started + "0"}).gone(); !gone || err != nil {
		t.Errorf("a reused PID reads as the worker: '%v', '%v'", gone, err)
	}

	start := time.Now()
	seen = watch(w, start, make(chan struct{}))
	_ = stdin.Close()
	<-exited
	select {
	case o := <-seen:
		if o.after < 0 {
			t.Errorf("an exited worker was seen as %+v", o)
		}
	case <-time.After(5 * time.Second):
		t.Error("an exited worker was not seen gone within 5s")
	}
	if gone, err := w.gone(); !gone || err != nil {
		t.Errorf("an exited worker reads as gone '%v', with '%v'", gone, err)
	}
}

func TestTLSFrontendConfiguration(t *testing.T) {
	dir := t.TempDir()
	deployed := filepath.Join(dir, "deployed.yml")
	if err := os.WriteFile(deployed, []byte("v: 1\nfrontend_token: qR7xLm2KpZ9w\nidentity: public\nbind_address: 0.0.0.0:8080\n"+
		"amqp_subscriber:\n  url: amqp://guest:SYNTH@127.0.0.1:5672\n  exchange_name: dynamicProxy\n"+
		"controller:\n  identity_path: /var/lib/zrok2-frontend/.zrok2/identities/public.json\n  service_name: dynamicProxyController\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := loadDeployedFrontend(deployed)
	if err != nil {
		t.Fatal(err)
	}
	if d.amqpPassword() != "SYNTH" {
		t.Errorf("the AMQP password is '%v'", d.amqpPassword())
	}
	authority, err := browser.NewAuthority("zrok proxy scenario local authority")
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath, config := filepath.Join(dir, "frontend.crt"), filepath.Join(dir, "frontend.key"), filepath.Join(dir, "frontend.yml")
	if err := writeServerCertificate(authority, localHost, certPath, keyPath); err != nil {
		t.Fatal(err)
	}
	if err := writeConfiguration(config, newTLSFrontendConfiguration(d, "127.0.0.1:9443", "/home/public.json", certPath, keyPath)); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{certPath, keyPath, config} {
		if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("'%v' is not readable by its owner alone", f)
		}
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: localHost, Roots: authority.Roots()}); err != nil {
		t.Errorf("the frontend's certificate does not verify for '%v': %v", localHost, err)
	}

	// the dynamicProxy's own loader needs a Ziti identity, an AMQP broker and the controller, so the file as written
	// is read back, key by key
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("the configuration is not JSON, and so not YAML: %v", err)
	}
	want := map[string]any{
		"v": float64(1), "frontend_token": "qR7xLm2KpZ9w", "identity": "public", "bind_address": "127.0.0.1:9443", "mapping_refresh_interval": "1m0s",
		"amqp_subscriber": map[string]any{"url": "amqp://guest:SYNTH@127.0.0.1:5672", "exchange_name": "dynamicProxy"},
		"controller":      map[string]any{"identity_path": "/home/public.json", "service_name": "dynamicProxyController"},
		"tls":             map[string]any{"cert_path": certPath, "key_path": keyPath},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the configuration is\n%v\nnot\n%v", got, want)
	}
}
