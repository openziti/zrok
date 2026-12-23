//go:build linux

package integrationworkflow

import (
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// examplesRepo is a scratch checkout holding the real examples harness, the fake examples in place of the real
// ones, and a venv whose python3 is the host's with stub SDK modules on its path. the fake public examples serve as
// their share's frontend on port, and record every request they receive in frontendLog.
type examplesRepo struct {
	dir, stubs, tmp, frontendLog string
	port                         int
}

// frontendPortNext hands each case its own port for the simulated frontend
var frontendPortNext atomic.Int64

// frontendPort returns a loopback port for a case's simulated frontend, which a fake example binds later. the port is
// taken below the ephemeral ranges (from 32768 on Linux), so a port-0 bind in the meantime, such as the harness's
// target, is never given it. the counter keeps concurrent cases apart, and the process id concurrent test binaries.
func frontendPort(t *testing.T) int {
	t.Helper()
	const base, span = 20000, 12000
	start := int64(os.Getpid()) * 131
	for i := 0; i < span; i++ {
		port := base + int((start+frontendPortNext.Add(1))%span)
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		_ = l.Close()
		return port
	}
	t.Fatal("no free port for the simulated frontend")
	return 0
}

func newExamplesRepo(t *testing.T) *examplesRepo {
	t.Helper()
	tmp := t.TempDir()
	r := &examplesRepo{dir: filepath.Join(tmp, "repo"), stubs: filepath.Join(tmp, "stubs"), tmp: filepath.Join(tmp, "tmp"),
		frontendLog: filepath.Join(tmp, "frontend.log"), port: frontendPort(t)}
	examples := filepath.Join(r.dir, "sdk", "python", "examples")
	copyFile(t, filepath.Join(repoRoot(t), "sdk", "python", "examples", "test-examples.bash"), filepath.Join(examples, "test-examples.bash"))
	copyTree(t, filepath.Join("testdata", "examples"), examples)
	copyTree(t, filepath.Join("testdata", "stubs"), r.stubs)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	if python, err = filepath.Abs(python); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.dir, "sdk", "python", ".venv", "bin", "python3"),
		"#!/usr/bin/env bash\nPYTHONPATH='"+r.stubs+"' PYTHONDONTWRITEBYTECODE=1 exec '"+python+"' \"$@\"\n", 0o755)
	if err := os.MkdirAll(r.tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	// a failed-cleanup case leaves a directory without write permission; restore it so the test's own cleanup works
	t.Cleanup(func() {
		_ = filepath.WalkDir(tmp, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(path, 0o755)
			}
			return nil
		})
	})
	return r
}

func (r *examplesRepo) run(t *testing.T, vars map[string]string) result {
	t.Helper()
	env := map[string]string{
		"PATH":                           pathWith(t),
		"HOME":                           filepath.Join(r.tmp, "..", "outer-home"),
		"LANG":                           "C.UTF-8",
		"TMPDIR":                         r.tmp,
		"ZROK2_API_ENDPOINT":             "http://controller.invalid:18080",
		"ZROK2_ADMIN_TOKEN":              syntheticAdminToken,
		"ZROK2_FRONTEND_SCHEME":          "http",
		"ZROK2_FRONTEND_PORT":            fmt.Sprint(r.port),
		"FAKE_FRONTEND_LOG":              r.frontendLog,
		"ZROK2_EXAMPLES_READY_TIMEOUT":   "5",
		"ZROK2_EXAMPLES_STOP_TIMEOUT":    "3",
		"ZROK2_EXAMPLES_REQUEST_TIMEOUT": "2",
	}
	for k, v := range vars {
		if v == "" {
			delete(env, k)
		} else {
			env[k] = v
		}
	}
	var list []string
	for k, v := range env {
		list = append(list, k+"="+v)
	}
	res := run(t, r.dir, list, 90*time.Second, "bash", filepath.Join("sdk", "python", "examples", "test-examples.bash"))
	assertNoSecrets(t, res.output)
	return res
}

// requests returns the requests the fake frontends received, one line each
func (r *examplesRepo) requests(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(r.frontendLog)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// leftovers lists what the harness left in its temporary directory
func (r *examplesRepo) leftovers(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(r.tmp)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestExamplesHarness(t *testing.T) {
	requireTools(t, "bash", "python3", "curl", "od", "cmp")
	// both public examples report bare host names; the harness reaches each through the frontend at its scheme and port
	delivered := func(t *testing.T, r *examplesRepo, res result) {
		assertContains(t, res.output,
			fmt.Sprintf("proxy: endpoint 'proxytok.public.localhost' at 'http://proxytok.public.localhost:%d/'", r.port),
			fmt.Sprintf("http-server: endpoint 'httpservertok.public.localhost' at 'http://httpservertok.public.localhost:%d/'", r.port))
		assertContains(t, r.requests(t),
			fmt.Sprintf("proxy host=proxytok.public.localhost:%d path=/health\n", r.port),
			fmt.Sprintf("http-server host=httpservertok.public.localhost:%d path=/\n", r.port))
	}
	// the example's endpoint was refused before anything was requested from it, and its own log was shown, prefixed
	refused := func(name string) func(t *testing.T, r *examplesRepo, res result) {
		return func(t *testing.T, r *examplesRepo, res result) {
			assertContains(t, res.output, "----- "+name+": ")
			for _, line := range strings.Split(r.requests(t), "\n") {
				if strings.HasPrefix(line, name+" ") {
					t.Errorf("the harness sent a request for a refused endpoint: '%s'", oneLine(line))
				}
			}
		}
	}
	cases := []struct {
		name    string
		vars    map[string]string
		prepare func(t *testing.T, r *examplesRepo)
		pass    bool
		wants   []string
		keeps   bool // the harness is expected to leave its directory behind
		check   func(t *testing.T, r *examplesRepo, res result)
	}{
		{name: "every example delivers", pass: true, check: delivered, wants: []string{
			"PASS: proxy: the public share returned the target's content",
			"PASS: http-server: the public share returned the example's response",
			"PASS: pastebin: pastefrom received the exact content from copyto",
			"PASS: pastebin: copyto stopped",
			"test-examples: PASSED",
		}},
		{name: "proxy reports several endpoints", vars: map[string]string{"FAKE_PROXY": "several-endpoints"}, pass: true, check: delivered,
			wants: []string{"test-examples: PASSED"}},
		{name: "missing admin token", vars: map[string]string{"ZROK2_ADMIN_TOKEN": ""}, wants: []string{"must both be set"}},
		{name: "missing endpoint", vars: map[string]string{"ZROK2_API_ENDPOINT": ""}, wants: []string{"must both be set"}},
		{name: "missing frontend scheme", vars: map[string]string{"ZROK2_FRONTEND_SCHEME": ""}, wants: []string{"ZROK2_FRONTEND_SCHEME must be http or https, not ''"}},
		{name: "unsupported frontend scheme", vars: map[string]string{"ZROK2_FRONTEND_SCHEME": "ftp"}, wants: []string{"ZROK2_FRONTEND_SCHEME must be http or https, not 'ftp'"}},
		{name: "missing frontend port", vars: map[string]string{"ZROK2_FRONTEND_PORT": ""}, wants: []string{"ZROK2_FRONTEND_PORT must be a port number from 1 to 65535, not ''"}},
		{name: "frontend port zero", vars: map[string]string{"ZROK2_FRONTEND_PORT": "0"}, wants: []string{"not '0'"}},
		{name: "frontend port out of range", vars: map[string]string{"ZROK2_FRONTEND_PORT": "65536"}, wants: []string{"not '65536'"}},
		{name: "frontend port not a number", vars: map[string]string{"ZROK2_FRONTEND_PORT": "80a"}, wants: []string{"not '80a'"}},
		{name: "missing venv", prepare: func(t *testing.T, r *examplesRepo) {
			_ = os.RemoveAll(filepath.Join(r.dir, "sdk", "python", ".venv"))
		}, wants: []string{"python not found"}},
		{name: "missing native sdk", prepare: func(t *testing.T, r *examplesRepo) {
			_ = os.Remove(filepath.Join(r.stubs, "openziti.py"))
		}, wants: []string{"lacks the SDK or an example requirement", "No module named 'openziti'"}},
		{name: "proxy frontend unreachable", vars: map[string]string{"FAKE_PROXY": "unreachable"}, wants: []string{
			"proxy: delivery failed: 'http://proxytok.public.localhost:", "returned no response", "----- proxy: err.log -----"}},
		{name: "proxy frontend serves another host", vars: map[string]string{"FAKE_PROXY": "wrong-host"}, wants: []string{
			"proxy: delivery failed:", "returned no response"}},
		{name: "proxy returns other content", vars: map[string]string{"FAKE_PROXY": "wrong-content"}, wants: []string{
			"proxy: delivery failed:", "returned a different body", "----- proxy: err.log -----"}},
		{name: "proxy reports no endpoint", vars: map[string]string{"FAKE_PROXY": "no-endpoint"}, check: refused("proxy"),
			wants: []string{"proxy: empty endpoint list: the share has no frontend endpoint"}},
		{name: "proxy reports an empty first endpoint", vars: map[string]string{"FAKE_PROXY": "empty-endpoint"}, check: refused("proxy"),
			wants: []string{"proxy: malformed endpoint ''"}},
		{name: "proxy reports a url", vars: map[string]string{"FAKE_PROXY": "url-endpoint"}, check: refused("proxy"),
			wants: []string{"proxy: malformed endpoint 'http://proxytok.public.localhost:"}},
		{name: "proxy reports an address", vars: map[string]string{"FAKE_PROXY": "address-endpoint"}, check: refused("proxy"),
			wants: []string{"proxy: malformed endpoint '127.0.0.1'"}},
		{name: "proxy reports its target", vars: map[string]string{"FAKE_PROXY": "target-endpoint"}, check: refused("proxy"),
			wants: []string{"proxy: malformed endpoint 'http://127.0.0.1:"}},
		{name: "proxy reports a hostile endpoint", vars: map[string]string{"FAKE_PROXY": "hostile-endpoint"}, check: refused("proxy"),
			wants: []string{"proxy: malformed endpoint '[redacted]?[2J::warning::injected.proxytok.public.localhost'"}},
		{name: "https frontend", vars: map[string]string{"ZROK2_FRONTEND_SCHEME": "https"}, wants: []string{
			"proxy: endpoint 'proxytok.public.localhost' at 'https://proxytok.public.localhost:", "proxy: delivery failed: 'https://proxytok.public.localhost:"}},
		{name: "proxy crashes", vars: map[string]string{"FAKE_PROXY": "crash"}, wants: []string{"proxy: exited with status 3 before it was ready", "simulated failure"}},
		{name: "proxy never ready", vars: map[string]string{"FAKE_PROXY": "hang"}, wants: []string{"proxy: not ready after 5s"}},
		{name: "proxy exits after reporting", vars: map[string]string{"FAKE_PROXY": "exit-early"}, wants: []string{"test-examples: FAILED"}},
		{name: "proxy ignores stop", vars: map[string]string{"FAKE_PROXY": "ignore-sigint"}, wants: []string{"proxy: did not stop within 3s of SIGINT and was killed"}},
		{name: "proxy prints the admin token", vars: map[string]string{"FAKE_PROXY": "leak-token"}, wants: []string{"admin token [redacted]"}},
		{name: "http-server unreachable", vars: map[string]string{"FAKE_HTTP_SERVER": "unreachable"}, wants: []string{
			"http-server: delivery failed: 'http://httpservertok.public.localhost:", "returned no response"}},
		{name: "http-server returns other content", vars: map[string]string{"FAKE_HTTP_SERVER": "wrong-content"}, wants: []string{
			"http-server: delivery failed:", "returned a different body"}},
		{name: "http-server reports no endpoint", vars: map[string]string{"FAKE_HTTP_SERVER": "no-endpoint"}, check: refused("http-server"),
			wants: []string{"http-server: empty endpoint list: the share has no frontend endpoint"}},
		{name: "http-server reports a url", vars: map[string]string{"FAKE_HTTP_SERVER": "url-endpoint"}, check: refused("http-server"),
			wants: []string{"http-server: malformed endpoint 'http://httpservertok.public.localhost:"}},
		{name: "http-server crashes", vars: map[string]string{"FAKE_HTTP_SERVER": "crash"}, wants: []string{"http-server: exited with status 3 before it was ready"}},
		{name: "copyto serves other content", vars: map[string]string{"FAKE_COPYTO": "wrong-content"}, wants: []string{"pastefrom-1: received", "do not match",
			"----- pastefrom-1: pastefrom-1.err -----", "----- copyto: copyto.err -----"}},
		{name: "copyto truncates", vars: map[string]string{"FAKE_COPYTO": "truncate"}, wants: []string{"pastefrom-1: received", "do not match"}},
		{name: "copyto crashes", vars: map[string]string{"FAKE_COPYTO": "crash"}, wants: []string{"copyto: exited with status 3 before it was ready",
			"----- copyto: copyto.err -----", "simulated failure"}},
		{name: "copyto exits after reporting", vars: map[string]string{"FAKE_COPYTO": "exit-after-ready"}, wants: []string{
			"----- copyto: copyto.err -----", "simulated listener failure", "copyto: exited with status 1 before pastefrom-1 finished",
			"pastefrom-1: exited with status 1"}},
		{name: "copyto never ready", vars: map[string]string{"FAKE_COPYTO": "hang"}, wants: []string{"copyto: not ready after 5s"}},
		{name: "copyto ignores stop", vars: map[string]string{"FAKE_COPYTO": "ignore-stop"}, wants: []string{"copyto: did not stop within 3s of its last connection and was killed"}},
		{name: "pastefrom fails", vars: map[string]string{"FAKE_PASTEFROM": "fail"}, wants: []string{"pastefrom-1: exited with status 1", "unable to create access",
			"----- copyto: copyto.err -----"}},
		{name: "pastefrom hangs", vars: map[string]string{"FAKE_PASTEFROM": "hang"}, wants: []string{"pastefrom-1: did not finish within 5s"}},
		{name: "temporary files cannot be removed", vars: map[string]string{"FAKE_PROXY": "lock-home"}, keeps: true, wants: []string{
			"PASS: pastebin: copyto stopped", "cleanup: unable to remove", "test-examples: FAILED",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newExamplesRepo(t)
			if c.prepare != nil {
				c.prepare(t, r)
			}
			res := r.run(t, c.vars)
			if (res.status == 0) != c.pass {
				t.Fatalf("status %d, want pass=%v", res.status, c.pass)
			}
			assertContains(t, res.output, c.wants...)
			if !c.pass {
				assertContains(t, res.output, "test-examples: FAILED")
			}
			if c.check != nil {
				c.check(t, r, res)
			}
			if left := r.leftovers(t); !c.keeps && len(left) > 0 {
				t.Errorf("the harness left '%s' in its temporary directory", oneLine(strings.Join(left, "', '")))
			}
		})
	}
}
