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

// the directory listing step: tests/listing-scenario/dangerous.linux.bash, run as the Linux job runs it, with its
// host path pointed into the test's own root, and sudo and go as fakes from testdata/listing/bin. the fake sudo runs
// cat, and cat alone, on paths under that root. the browser and certutil the step finds are links to
// testdata/listing/tools/never-run, which fails the test if anything runs it: the step only hands them on.

const listingStepName = "Run directory listing scenarios"

// listingTools are the host commands the step looks for and hands to the scenario
var listingTools = []string{"google-chrome", "chromium", "certutil"}

type listingRepo struct {
	dir, root, etc, state, runnerTemp, summary string
	fakes                                      hostFakes
}

// newListingRepo prepares the step's scratch checkout, with the named host tools present among the fakes
func newListingRepo(t *testing.T, tools ...string) *listingRepo {
	t.Helper()
	tmp := t.TempDir()
	r := &listingRepo{
		dir:        filepath.Join(tmp, "repo"),
		root:       tmp,
		etc:        filepath.Join(tmp, "etc", "zrok2"),
		state:      filepath.Join(tmp, "state"),
		runnerTemp: filepath.Join(tmp, "runner-temp"),
		summary:    filepath.Join(tmp, "summary.md"),
	}
	for _, d := range []string{r.etc, r.state, r.runnerTemp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root := repoRoot(t)
	script, err := os.ReadFile(filepath.Join(root, "tests", "listing-scenario", "dangerous.linux.bash"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(script)
	from := "ZROK2_ETC=/etc/zrok2\n"
	if n := strings.Count(content, from); n != 1 {
		t.Fatalf("the script has %d lines '%s', not 1; this test rewrites it", n, strings.TrimSpace(from))
	}
	content = strings.Replace(content, from, "ZROK2_ETC="+r.etc+"\n", 1)
	writeFile(t, filepath.Join(r.dir, "tests", "listing-scenario", "dangerous.linux.bash"), content, 0o755)
	copyFile(t, filepath.Join(root, "tests", "integration-workflow", "check-results.py"),
		filepath.Join(r.dir, "tests", "integration-workflow", "check-results.py"))
	writeFile(t, filepath.Join(r.etc, "ctrl.yml"), ctrlConfig("    - "+syntheticAdminToken+"\n"), 0o640)

	fakes := filepath.Join(tmp, "fakes")
	commands := map[string]string{}
	for _, c := range []string{"go", "sudo"} {
		commands[c] = absolute(t, filepath.Join("testdata", "listing", "bin", c))
	}
	for _, tool := range tools {
		commands[tool] = absolute(t, filepath.Join("testdata", "listing", "tools", "never-run"))
	}
	linkCommands(t, fakes, commands)
	approved := filepath.Join(tmp, "approved")
	utilities := map[string]string{}
	for _, u := range append(slices.Clone(approvedUtilities), "stat") {
		utilities[u] = ""
	}
	linkCommands(t, approved, utilities)
	r.fakes = hostFakes{dir: fakes, approved: []string{approved}, commands: append([]string{"sudo", "go"}, tools...)}
	return r
}

func absolute(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

type listingRun struct {
	status int
	output string
	masks  []string
}

// run runs the workflow step's script with the step's environment, or the script itself with args when given; an
// empty override removes the variable
func (r *listingRepo) run(t *testing.T, overrides map[string]string, args ...string) listingRun {
	t.Helper()
	step := loadStep(t, "linux-deploy", listingStepName)
	vars := map[string]string{
		"PATH":                strings.Join(append([]string{r.fakes.dir}, r.fakes.approved...), string(os.PathListSeparator)),
		"HOME":                t.TempDir(),
		"LANG":                "C.UTF-8",
		"FAKE_STATE":          r.state,
		"FAKE_ROOT":           r.root,
		"FAKE_GO_RECORDINGS":  absolute(t, filepath.Join("testdata", "gotest", "recorded")),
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
		command = append([]string{filepath.Join(r.dir, "tests", "listing-scenario", "dangerous.linux.bash")}, args...)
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
		t.Errorf("a fake was refused: %s", oneLine(string(refused)))
	}
	return listingRun{status: status, output: view, masks: masks}
}

// given returns what the fake go was given, by variable
func (r *listingRepo) given(t *testing.T) map[string]string {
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

func (r *listingRepo) calls(t *testing.T) string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(r.state, "calls"))
	return string(data)
}

// leftBehind fails the test if the step's temporary directory remains
func (r *listingRepo) leftBehind(t *testing.T) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(r.runnerTemp, "listing-scenario.??????")); len(left) > 0 {
		t.Errorf("the temporary directory remains: '%s'", strings.Join(left, "', '"))
	}
}

// noCredentials fails the test if the output or step summary shows the admin secret
func (r *listingRepo) noCredentials(t *testing.T, res listingRun) {
	t.Helper()
	assertNoSecrets(t, res.output)
	summary, _ := os.ReadFile(r.summary)
	if strings.Contains(res.output, syntheticAdminToken) || strings.Contains(string(summary), syntheticAdminToken) {
		t.Errorf("the admin secret is visible")
	}
}

func TestListingScenarioStepPlacement(t *testing.T) {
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
	// the account step reconfigures and restarts the controller; the listing scenario runs against it as deployed
	if !(at("Run Go SDK integration tests") < at(listingStepName) && at(listingStepName) < at(accountStepName)) {
		t.Errorf("'%s' does not run after the Go SDK tests and before '%s': '%s'", listingStepName, accountStepName, strings.Join(names, "', '"))
	}
	s := loadStep(t, "linux-deploy", listingStepName)
	if s.If != "" {
		t.Errorf("'%s' runs '%s', not only after every earlier step passed", listingStepName, s.If)
	}
	if !strings.Contains(s.Run, "tests/listing-scenario/dangerous.linux.bash --disposable-instance") {
		t.Errorf("'%s' runs '%s'", listingStepName, oneLine(s.Run))
	}
}

func TestListingScenarioStep(t *testing.T) {
	requireTools(t, "bash", "python3", "awk", "sha256sum", "stat")

	t.Run("passes, handing the scenario the instance, the browser and certutil", func(t *testing.T) {
		t.Parallel()
		r := newListingRepo(t, listingTools...)
		res := r.run(t, nil)
		if res.status != 0 {
			t.Fatalf("status %d", res.status)
		}
		assertContains(t, res.output, "integration results: PASSED", "listing scenario: PASSED", "what the scenario observed:",
			"    | TestDirectoryListingScenario/caddy/narrow_download: the browser downloaded 'payload.bin', 307200 bytes identical to the original")
		r.noCredentials(t, res)
		r.leftBehind(t)

		got := r.given(t)
		if !strings.Contains(got["args"], "test ./tests/listing-scenario/ -run ^TestDirectoryListingScenario$") || !strings.Contains(got["args"], "-json") {
			t.Errorf("go was run as '%s'", oneLine(got["args"]))
		}
		want := map[string]string{
			"ZROK2_API_ENDPOINT":     "http://127.0.0.1:18080",
			"ZROK2_LISTING_BINARY":   "/usr/bin/zrok2",
			"ZROK2_LISTING_FRONTEND": "127.0.0.1:8080",
			"ZROK2_LISTING_BROWSER":  filepath.Join(r.fakes.dir, "google-chrome"),
			"ZROK2_LISTING_CERTUTIL": filepath.Join(r.fakes.dir, "certutil"),
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("the scenario was given '%s' '%s', not '%s'", k, got[k], v)
			}
		}
		if !strings.HasPrefix(got["ZROK2_LISTING_REPORT"], filepath.Join(r.runnerTemp, "listing-scenario.")) || got["workdir_mode"] != "700" {
			t.Errorf("the report '%s' is not in a private temporary directory of the step (mode %s)", got["ZROK2_LISTING_REPORT"], got["workdir_mode"])
		}
		if got["token_sha256"] != digest(syntheticAdminToken) {
			t.Error("the scenario was not given the instance's admin secret")
		}
		if calls := r.calls(t); strings.Count(calls, "sudo cat ") != 1 || strings.Count(calls, "\n") != 1 {
			t.Errorf("sudo ran other than the one read:\n%s", inert(calls))
		}
	})

	t.Run("uses Chromium when there is no Google Chrome", func(t *testing.T) {
		t.Parallel()
		r := newListingRepo(t, "chromium", "certutil")
		res := r.run(t, nil)
		if res.status != 0 {
			t.Fatalf("status %d", res.status)
		}
		if got := r.given(t)["ZROK2_LISTING_BROWSER"]; got != filepath.Join(r.fakes.dir, "chromium") {
			t.Errorf("the scenario was given the browser '%s'", got)
		}
	})

	t.Run("masks the admin secret on a runner", func(t *testing.T) {
		t.Parallel()
		r := newListingRepo(t, listingTools...)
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
		r := newListingRepo(t, listingTools...)
		res := r.run(t, map[string]string{"FAKE_GO": "fail"})
		if res.status == 0 {
			t.Fatal("the step passed")
		}
		assertContains(t, res.output, "integration results: FAILED", "listing scenario: FAILED", "what the scenario observed:", "401 unauthorized")
		r.noCredentials(t, res)
		r.leftBehind(t)
	})

	for _, mode := range []string{"skip-all", "skip-one", "none", "panic", "timeout", "build-fail"} {
		t.Run("an incomplete scenario fails: "+mode, func(t *testing.T) {
			t.Parallel()
			r := newListingRepo(t, listingTools...)
			res := r.run(t, map[string]string{"FAKE_GO": mode})
			if res.status == 0 {
				t.Fatal("the step passed")
			}
			assertContains(t, res.output, "listing scenario: FAILED")
			r.noCredentials(t, res)
			r.leftBehind(t)
		})
	}

	for name, c := range map[string]struct {
		tools     []string
		overrides map[string]string
		noSecret  bool
		says      string
	}{
		"the admin secret":  {tools: listingTools, noSecret: true, says: "names no admin secret"},
		"a browser":         {tools: []string{"certutil"}, says: "no browser: neither 'google-chrome' nor 'chromium' is on the PATH"},
		"certutil":          {tools: []string{"google-chrome", "chromium"}, says: "no certutil"},
		"the frontend port": {tools: listingTools, overrides: map[string]string{"ZROK2_FRONTEND_PORT": ""}, says: "ZROK2_FRONTEND_PORT must name the port"},
	} {
		t.Run("without "+name+", fails before the scenario", func(t *testing.T) {
			t.Parallel()
			r := newListingRepo(t, c.tools...)
			if c.noSecret {
				writeFile(t, filepath.Join(r.etc, "ctrl.yml"), ctrlConfig(""), 0o640)
			}
			res := r.run(t, c.overrides)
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
		r := newListingRepo(t, listingTools...)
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
