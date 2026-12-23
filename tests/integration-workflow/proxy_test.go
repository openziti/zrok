//go:build linux

package integrationworkflow

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
)

// the proxy and telemetry step: tests/proxy-scenario/dangerous.linux.bash, run as the Linux job runs it, with its
// host paths pointed into the test's own root, and sudo and go as fakes from testdata/proxy/bin. the fake sudo runs
// cat, and cat alone, on paths under that root. the instance's fixtures are the OIDC step's.

const proxyStepName = "Run proxy and telemetry scenarios"

type proxyRepo struct {
	dir, root, etc, frontendHome, state, runnerTemp, summary string
	frontendConfig, identity                                 string
	fakes                                                    hostFakes
}

func newProxyRepo(t *testing.T) *proxyRepo {
	t.Helper()
	tmp := t.TempDir()
	r := &proxyRepo{
		dir:          filepath.Join(tmp, "repo"),
		root:         tmp,
		etc:          filepath.Join(tmp, "etc", "zrok2"),
		frontendHome: filepath.Join(tmp, "var", "lib", "zrok2-frontend"),
		state:        filepath.Join(tmp, "state"),
		runnerTemp:   filepath.Join(tmp, "runner-temp"),
		summary:      filepath.Join(tmp, "summary.md"),
	}
	for _, d := range []string{r.etc, r.state, r.runnerTemp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root := repoRoot(t)
	script, err := os.ReadFile(filepath.Join(root, "tests", "proxy-scenario", "dangerous.linux.bash"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(script)
	for from, to := range map[string]string{
		"ZROK2_ETC=/etc/zrok2\n":                  "ZROK2_ETC=" + r.etc + "\n",
		"FRONTEND_HOME=/var/lib/zrok2-frontend\n": "FRONTEND_HOME=" + r.frontendHome + "\n",
	} {
		if n := strings.Count(content, from); n != 1 {
			t.Fatalf("the script has %d lines '%s', not 1; this test rewrites it", n, strings.TrimSpace(from))
		}
		content = strings.Replace(content, from, to, 1)
	}
	writeFile(t, filepath.Join(r.dir, "tests", "proxy-scenario", "dangerous.linux.bash"), content, 0o755)
	copyFile(t, filepath.Join(root, "tests", "integration-workflow", "check-results.py"),
		filepath.Join(r.dir, "tests", "integration-workflow", "check-results.py"))
	writeFile(t, filepath.Join(r.etc, "ctrl.yml"), ctrlConfig("    - "+syntheticAdminToken+"\n"), 0o640)
	r.frontendConfig = "v: 1\nfrontend_token: qR7xLm2KpZ9w\nidentity: public\nbind_address: 0.0.0.0:8080\n" +
		"amqp_subscriber:\n  url: amqp://guest:" + syntheticAmqpPassword + "@127.0.0.1:5672\n  exchange_name: dynamicProxy\n" +
		"controller:\n  identity_path: " + filepath.Join(r.frontendHome, ".zrok2", "identities", "public.json") +
		"\n  service_name: dynamicProxyController\nhost_match: zrok.127.0.0.1.sslip.io\n"
	writeFile(t, filepath.Join(r.etc, "frontend.yml"), r.frontendConfig, 0o640)
	r.identity = `{"ztAPI":"https://127.0.0.1:1280","id":{"key":"pem:` + syntheticIdentityKey + `"}}` + "\n"
	writeFile(t, filepath.Join(r.frontendHome, ".zrok2", "identities", "public.json"), r.identity, 0o600)

	fakes, err := filepath.Abs(filepath.Join("testdata", "proxy", "bin"))
	if err != nil {
		t.Fatal(err)
	}
	approved := filepath.Join(tmp, "approved")
	utilities := map[string]string{}
	for _, u := range append(slices.Clone(approvedUtilities), "stat") {
		utilities[u] = ""
	}
	linkCommands(t, approved, utilities)
	r.fakes = hostFakes{dir: fakes, approved: []string{approved}, commands: []string{"sudo", "go"}}
	return r
}

type proxyRun struct {
	status int
	output string
	masks  []string
}

// run runs the workflow step's script with the step's environment, or the script itself with args when given
func (r *proxyRepo) run(t *testing.T, overrides map[string]string, args ...string) proxyRun {
	t.Helper()
	step := loadStep(t, "linux-deploy", proxyStepName)
	recordings, err := filepath.Abs(filepath.Join("testdata", "gotest", "recorded"))
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"PATH":                strings.Join(append([]string{r.fakes.dir}, r.fakes.approved...), string(os.PathListSeparator)),
		"HOME":                t.TempDir(),
		"LANG":                "C.UTF-8",
		"FAKE_STATE":          r.state,
		"FAKE_ROOT":           r.root,
		"FAKE_GO_RECORDINGS":  recordings,
		"GITHUB_STEP_SUMMARY": r.summary,
		"RUNNER_TEMP":         r.runnerTemp,
	}
	for k, v := range step.Env {
		vars[k] = strings.ReplaceAll(v.(string), "${{ runner.temp }}", r.runnerTemp)
	}
	for k, v := range overrides {
		if v == "" {
			delete(vars, k)
		} else {
			vars[k] = v
		}
	}
	var env []string
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	script := filepath.Join(t.TempDir(), "step.sh")
	writeFile(t, script, step.Run, 0o644)
	command := []string{"-e", script}
	if len(args) > 0 {
		command = append([]string{filepath.Join(r.dir, "tests", "proxy-scenario", "dangerous.linux.bash")}, args...)
	}
	var out bytes.Buffer
	status, finished, err := r.fakes.start(t, r.dir, env, 60*time.Second, &out, &out, "bash", command...)
	if err != nil {
		t.Fatalf("the fakes are not in place: %v", err)
	}
	if !finished {
		t.Fatalf("the step did not finish; its output:\n%s", inert(out.String()))
	}
	logOnFailure(t, fmt.Sprintf("the step exited with status %d; its output", status), out.String())
	view, masks := runnerView(t, out.String(), vars["GITHUB_ACTIONS"] == "true")
	for i, line := range runnerLines(view) {
		if c := runnerCommand(line); c != "" && c != "error" {
			t.Errorf("output line %d acts as the workflow command '%s'", i+1, c)
		}
	}
	if refused, err := os.ReadFile(filepath.Join(r.state, "refused")); err == nil {
		t.Errorf("fake sudo refused: %s", oneLine(string(refused)))
	}
	return proxyRun{status: status, output: view, masks: masks}
}

// given returns what the fake go was given, by variable
func (r *proxyRepo) given(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.state, "go.env"))
	if err != nil {
		return nil
	}
	m := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			m[k] = v
		}
	}
	return m
}

func (r *proxyRepo) calls(t *testing.T) string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(r.state, "calls"))
	return string(data)
}

// leftBehind fails the test if the step's temporary directory, and the copies in it, remain
func (r *proxyRepo) leftBehind(t *testing.T) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(r.runnerTemp, "proxy-scenario.??????")); len(left) > 0 {
		t.Errorf("the temporary directory remains: '%s'", strings.Join(left, "', '"))
	}
}

// noCredentials fails the test if the output or step summary shows the admin secret, the AMQP password or the
// identity's key
func (r *proxyRepo) noCredentials(t *testing.T, res proxyRun) {
	t.Helper()
	assertNoSecrets(t, res.output)
	summary, _ := os.ReadFile(r.summary)
	for _, s := range []string{syntheticAdminToken, syntheticAmqpPassword, syntheticIdentityKey} {
		if strings.Contains(res.output, s) || strings.Contains(string(summary), s) {
			t.Errorf("a credential of the fixtures is visible")
		}
	}
}

func TestProxyScenarioStepPlacement(t *testing.T) {
	wf, err := dd.NewFromYAML[integrationWorkflow](filepath.Join(repoRoot(t), ".github", "workflows", "integration-tests.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range wf.Jobs.LinuxDeploy.Steps {
		names = append(names, s.Name)
	}
	at := func(name string) int {
		i := slices.Index(names, name)
		if i < 0 {
			t.Fatalf("the Linux job has no step '%s'", name)
		}
		return i
	}
	// the account step reconfigures and restarts the controller; the proxy scenario runs against it as deployed
	if !(at(portalStepName) < at(proxyStepName) && at(proxyStepName) < at(accountStepName)) {
		t.Errorf("'%s' does not run after '%s' and before '%s': '%s'", proxyStepName, portalStepName, accountStepName, strings.Join(names, "', '"))
	}
	s := loadStep(t, "linux-deploy", proxyStepName)
	if s.If != "" {
		t.Errorf("'%s' runs '%s', not only after every earlier step passed", proxyStepName, s.If)
	}
	if !strings.Contains(s.Run, "tests/proxy-scenario/dangerous.linux.bash --disposable-instance") {
		t.Errorf("'%s' runs '%s'", proxyStepName, oneLine(s.Run))
	}
}

func TestProxyScenarioStep(t *testing.T) {
	requireTools(t, "bash", "python3", "awk", "sha256sum", "stat")

	t.Run("passes, giving the scenario private copies it removes", func(t *testing.T) {
		t.Parallel()
		r := newProxyRepo(t)
		res := r.run(t, nil)
		if res.status != 0 {
			t.Fatalf("status %d", res.status)
		}
		assertContains(t, res.output, "integration results: PASSED", "proxy scenario: PASSED", "what the scenario observed:",
			"    | TestProxyScenario/agent/retry: the worker was gone 5.1s after the release began; the final batch was lost")
		r.noCredentials(t, res)
		r.leftBehind(t)

		got := r.given(t)
		if !strings.Contains(got["args"], "test ./tests/proxy-scenario/ -run ^TestProxyScenario$") || !strings.Contains(got["args"], "-json") {
			t.Errorf("go was run as '%s'", oneLine(got["args"]))
		}
		if got["ZROK2_API_ENDPOINT"] != "http://127.0.0.1:18080" || got["ZROK2_PROXY_BINARY"] != "/usr/bin/zrok2" || got["ZROK2_PROXY_FRONTEND"] != "127.0.0.1:8080" {
			t.Errorf("the scenario was given the endpoint '%s', the binary '%s' and the frontend '%s'",
				got["ZROK2_API_ENDPOINT"], got["ZROK2_PROXY_BINARY"], got["ZROK2_PROXY_FRONTEND"])
		}
		for _, name := range []string{"ZROK2_PROXY_FRONTEND_CONFIG", "ZROK2_PROXY_FRONTEND_HOME", "ZROK2_PROXY_REPORT"} {
			if !strings.HasPrefix(got[name], filepath.Join(r.runnerTemp, "proxy-scenario.")) {
				t.Errorf("'%s' is '%s', not in the step's temporary directory", name, got[name])
			}
		}
		if got["token_sha256"] != digest(syntheticAdminToken) {
			t.Error("the scenario was not given the instance's admin secret")
		}
		if got["workdir_mode"] != "700" || got["config_mode"] != "600" || got["identity_mode"] != "600" {
			t.Errorf("the copies are not private: the directory %s, the configuration %s, the identity %s",
				got["workdir_mode"], got["config_mode"], got["identity_mode"])
		}
		for copied, want := range map[string]string{"frontend.yml": r.frontendConfig, "public.json": r.identity} {
			if data, err := os.ReadFile(filepath.Join(r.state, copied)); err != nil || string(data) != want {
				t.Errorf("the scenario's '%s' is not the instance's: %v", copied, err)
			}
		}
		if calls := r.calls(t); strings.Count(calls, "sudo cat ") != 3 || strings.Count(calls, "\n") != 3 {
			t.Errorf("sudo ran other than the three reads:\n%s", inert(calls))
		}
	})

	t.Run("masks the admin secret on a runner", func(t *testing.T) {
		t.Parallel()
		r := newProxyRepo(t)
		res := r.run(t, map[string]string{"GITHUB_ACTIONS": "true"})
		if res.status != 0 {
			t.Fatalf("status %d", res.status)
		}
		if !slices.Contains(res.masks, syntheticAdminToken) {
			t.Error("the admin secret was not registered for masking")
		}
		r.noCredentials(t, res)
	})

	t.Run("a failed scenario fails, showing its report and redacting the admin secret", func(t *testing.T) {
		t.Parallel()
		r := newProxyRepo(t)
		res := r.run(t, map[string]string{"FAKE_GO": "fail"})
		if res.status == 0 {
			t.Fatal("the step passed")
		}
		assertContains(t, res.output, "integration results: FAILED", "proxy scenario: FAILED", "what the scenario observed:")
		r.noCredentials(t, res)
		r.leftBehind(t)
	})

	for _, mode := range []string{"skip-all", "skip-one", "none", "panic", "timeout", "build-fail"} {
		t.Run("an incomplete scenario fails: "+mode, func(t *testing.T) {
			t.Parallel()
			r := newProxyRepo(t)
			res := r.run(t, map[string]string{"FAKE_GO": mode})
			if res.status == 0 {
				t.Fatal("the step passed")
			}
			assertContains(t, res.output, "proxy scenario: FAILED")
			r.noCredentials(t, res)
			r.leftBehind(t)
		})
	}

	for name, c := range map[string]struct{ missing, says string }{
		"the admin secret":           {"ctrl.yml", "names no admin secret"},
		"the frontend configuration": {"frontend.yml", "could not read the frontend configuration"},
		"the frontend's identity":    {"public.json", "could not read the frontend's identity"},
		"the frontend's port":        {"ZROK2_FRONTEND_PORT", "ZROK2_FRONTEND_PORT must name the port"},
	} {
		t.Run("without "+name+", fails before the scenario", func(t *testing.T) {
			t.Parallel()
			r := newProxyRepo(t)
			var overrides map[string]string
			switch c.missing {
			case "ctrl.yml":
				writeFile(t, filepath.Join(r.etc, c.missing), ctrlConfig(""), 0o640)
			case "public.json":
				if err := os.Remove(filepath.Join(r.frontendHome, ".zrok2", "identities", c.missing)); err != nil {
					t.Fatal(err)
				}
			case "ZROK2_FRONTEND_PORT":
				overrides = map[string]string{c.missing: ""}
			default:
				if err := os.Remove(filepath.Join(r.etc, c.missing)); err != nil {
					t.Fatal(err)
				}
			}
			res := r.run(t, overrides)
			if res.status == 0 {
				t.Fatal("the step passed")
			}
			if r.given(t) != nil {
				t.Error("the scenario ran")
			}
			assertContains(t, res.output, c.says)
			r.noCredentials(t, res)
			r.leftBehind(t)
		})
	}

	t.Run("refuses without --disposable-instance, reading nothing", func(t *testing.T) {
		t.Parallel()
		r := newProxyRepo(t)
		res := r.run(t, nil, "--keep")
		if res.status != 2 {
			t.Fatalf("status %d, not 2", res.status)
		}
		assertContains(t, res.output, "run it only against a disposable instance")
		if calls := r.calls(t); calls != "" {
			t.Errorf("it ran:\n%s", inert(calls))
		}
		if r.given(t) != nil {
			t.Error("the scenario ran")
		}
	})
}
