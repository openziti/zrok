//go:build linux

package integrationworkflow

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// examplesRepo is a scratch checkout holding the real examples harness, the fake examples in place of the real
// ones, and a venv whose python3 is the host's with stub SDK modules on its path.
type examplesRepo struct {
	dir, stubs, tmp string
}

func newExamplesRepo(t *testing.T) *examplesRepo {
	t.Helper()
	tmp := t.TempDir()
	r := &examplesRepo{dir: filepath.Join(tmp, "repo"), stubs: filepath.Join(tmp, "stubs"), tmp: filepath.Join(tmp, "tmp")}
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
	cases := []struct {
		name    string
		vars    map[string]string
		prepare func(t *testing.T, r *examplesRepo)
		pass    bool
		wants   []string
		keeps   bool // the harness is expected to leave its directory behind
	}{
		{name: "every example delivers", pass: true, wants: []string{
			"PASS: proxy: the public share returned the target's content",
			"PASS: http-server: the public share returned the example's response",
			"PASS: pastebin: pastefrom received the exact content from copyto",
			"PASS: pastebin: copyto stopped",
			"test-examples: PASSED",
		}},
		{name: "missing admin token", vars: map[string]string{"ZROK2_ADMIN_TOKEN": ""}, wants: []string{"must both be set"}},
		{name: "missing endpoint", vars: map[string]string{"ZROK2_API_ENDPOINT": ""}, wants: []string{"must both be set"}},
		{name: "missing venv", prepare: func(t *testing.T, r *examplesRepo) {
			_ = os.RemoveAll(filepath.Join(r.dir, "sdk", "python", ".venv"))
		}, wants: []string{"python not found"}},
		{name: "missing native sdk", prepare: func(t *testing.T, r *examplesRepo) {
			_ = os.Remove(filepath.Join(r.stubs, "openziti.py"))
		}, wants: []string{"lacks the SDK or an example requirement", "No module named 'openziti'"}},
		{name: "proxy frontend unreachable", vars: map[string]string{"FAKE_PROXY": "unreachable"}, wants: []string{"proxy: '", "returned no response"}},
		{name: "proxy returns other content", vars: map[string]string{"FAKE_PROXY": "wrong-content"}, wants: []string{"proxy: '", "returned a different body"}},
		{name: "proxy reports no endpoint", vars: map[string]string{"FAKE_PROXY": "no-endpoint"}, wants: []string{"proxy: no frontend endpoint"}},
		{name: "proxy crashes", vars: map[string]string{"FAKE_PROXY": "crash"}, wants: []string{"proxy: exited with status 3 before it was ready", "simulated failure"}},
		{name: "proxy never ready", vars: map[string]string{"FAKE_PROXY": "hang"}, wants: []string{"proxy: not ready after 5s"}},
		{name: "proxy exits after reporting", vars: map[string]string{"FAKE_PROXY": "exit-early"}, wants: []string{"test-examples: FAILED"}},
		{name: "proxy ignores stop", vars: map[string]string{"FAKE_PROXY": "ignore-sigint"}, wants: []string{"proxy: did not stop within 3s of SIGINT and was killed"}},
		{name: "proxy prints the admin token", vars: map[string]string{"FAKE_PROXY": "leak-token"}, wants: []string{"admin token [redacted]"}},
		{name: "http-server unreachable", vars: map[string]string{"FAKE_HTTP_SERVER": "unreachable"}, wants: []string{"http-server: '", "returned no response"}},
		{name: "http-server returns other content", vars: map[string]string{"FAKE_HTTP_SERVER": "wrong-content"}, wants: []string{"returned a different body"}},
		{name: "http-server crashes", vars: map[string]string{"FAKE_HTTP_SERVER": "crash"}, wants: []string{"http-server: exited with status 3 before it was ready"}},
		{name: "copyto serves other content", vars: map[string]string{"FAKE_COPYTO": "wrong-content"}, wants: []string{"pastefrom-1: received", "do not match"}},
		{name: "copyto truncates", vars: map[string]string{"FAKE_COPYTO": "truncate"}, wants: []string{"pastefrom-1: received", "do not match"}},
		{name: "copyto crashes", vars: map[string]string{"FAKE_COPYTO": "crash"}, wants: []string{"copyto: exited with status 3 before it was ready"}},
		{name: "copyto never ready", vars: map[string]string{"FAKE_COPYTO": "hang"}, wants: []string{"copyto: not ready after 5s"}},
		{name: "copyto ignores stop", vars: map[string]string{"FAKE_COPYTO": "ignore-stop"}, wants: []string{"copyto: did not stop within 3s of its last connection and was killed"}},
		{name: "pastefrom fails", vars: map[string]string{"FAKE_PASTEFROM": "fail"}, wants: []string{"pastefrom-1: exited with status 1", "unable to create access"}},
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
				t.Fatalf("status %d, want pass=%v:\n%s", res.status, c.pass, res.output)
			}
			assertContains(t, res.output, c.wants...)
			if !c.pass {
				assertContains(t, res.output, "test-examples: FAILED")
			}
			if left := r.leftovers(t); !c.keeps && len(left) > 0 {
				t.Errorf("the harness left '%s' in its temporary directory", strings.Join(left, "', '"))
			}
		})
	}
}
