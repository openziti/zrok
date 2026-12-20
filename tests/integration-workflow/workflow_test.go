//go:build linux

package integrationworkflow

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
)

type workflowStep struct {
	Name  string         `dd:"name"`
	ID    string         `dd:"id"`
	If    string         `dd:"if"`
	Run   string         `dd:"run"`
	Shell string         `dd:"shell"`
	Env   map[string]any `dd:"env"`
}

type workflowJob struct {
	Steps []workflowStep `dd:"steps"`
}

type integrationWorkflow struct {
	Jobs struct {
		DockerCompose workflowJob `dd:"docker-compose"`
		LinuxDeploy   workflowJob `dd:"linux-deploy"`
	} `dd:"jobs"`
}

func loadStep(t *testing.T, job, name string) workflowStep {
	t.Helper()
	wf, err := dd.NewFromYAML[integrationWorkflow](filepath.Join(repoRoot(t), ".github", "workflows", "integration-tests.yml"))
	if err != nil {
		t.Fatal(err)
	}
	steps := map[string][]workflowStep{"docker-compose": wf.Jobs.DockerCompose.Steps, "linux-deploy": wf.Jobs.LinuxDeploy.Steps}[job]
	for _, s := range steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("job '%s' has no step '%s'", job, name)
	return workflowStep{}
}

// workflowRepo is a scratch checkout holding what the test steps touch: the real results checker, a fake venv
// pytest, a stub examples harness, the instance .env generated from the real .env.example, and fake go and sudo.
type workflowRepo struct {
	dir, fakeBin, state, runnerTemp, summary, ctrlConfig, envFile, recordings string
}

func newWorkflowRepo(t *testing.T) *workflowRepo {
	t.Helper()
	root := repoRoot(t)
	tmp := t.TempDir()
	r := &workflowRepo{
		dir:        filepath.Join(tmp, "repo"),
		fakeBin:    filepath.Join(tmp, "bin"),
		state:      filepath.Join(tmp, "state"),
		runnerTemp: filepath.Join(tmp, "runner-temp"),
		summary:    filepath.Join(tmp, "summary.md"),
		ctrlConfig: filepath.Join(tmp, "ctrl.yml"),
	}
	var err error
	if r.recordings, err = filepath.Abs(filepath.Join("testdata", "gotest", "recorded")); err != nil {
		t.Fatal(err)
	}
	r.envFile = filepath.Join(r.dir, "docker", "compose", "zrok2-instance", ".env")
	for _, d := range []string{r.state, r.runnerTemp, filepath.Join(r.dir, "sdk", "python", "tests", "integration")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(t, filepath.Join(root, "tests", "integration-workflow", "check-results.py"),
		filepath.Join(r.dir, "tests", "integration-workflow", "check-results.py"))
	copyFile(t, filepath.Join("testdata", "bin", "pytest"), filepath.Join(r.dir, "sdk", "python", ".venv", "bin", "pytest"))
	copyFile(t, filepath.Join("testdata", "bin", "go"), filepath.Join(r.fakeBin, "go"))
	copyFile(t, filepath.Join("testdata", "bin", "sudo"), filepath.Join(r.fakeBin, "sudo"))
	writeFile(t, filepath.Join(r.dir, "sdk", "python", "examples", "test-examples.bash"), `#!/usr/bin/env bash
{
    echo "token_sha256=$(printf '%s' "${ZROK2_ADMIN_TOKEN:-}" | sha256sum | cut -d' ' -f1)"
    echo "ziti_pwd=${ZITI_PWD:+set}"
    echo "endpoint=${ZROK2_API_ENDPOINT:-}"
    echo "frontend=${ZROK2_FRONTEND_SCHEME:-}://:${ZROK2_FRONTEND_PORT:-}"
} > "${FAKE_STATE}/examples.env"
exit "${FAKE_EXAMPLES_STATUS:-0}"
`, 0o755)

	// generate .env the way dangerous.docker.test.bash does: the example with each secret replaced
	example, err := os.ReadFile(filepath.Join(root, "docker", "compose", "zrok2-instance", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	env := string(example)
	for k, v := range map[string]string{
		"ZROK2_ADMIN_TOKEN": syntheticAdminToken, "ZITI_PWD": syntheticZitiPwd, "ZROK2_DB_PASSWORD": syntheticDbPassword,
		"ZROK2_DNS_ZONE": "zrok.127.0.0.1.sslip.io",
	} {
		re := regexp.MustCompile(`(?m)^` + k + `=.*$`)
		if !re.MatchString(env) {
			t.Fatalf(".env.example has no '%s'", k)
		}
		env = re.ReplaceAllLiteralString(env, k+"="+v)
	}
	writeFile(t, r.envFile, env, 0o600)
	writeFile(t, r.ctrlConfig, ctrlConfig("    - "+syntheticAdminToken+"\n"), 0o600)
	return r
}

// ctrlConfig mirrors the controller configuration zrok2-bootstrap.bash writes, with the given admin secrets lines
func ctrlConfig(secrets string) string {
	return `#    _____ __ ___ | | __
#   |_  / '__/ _ \| |/ /
# controller configuration

v: 4

admin:
  secrets:
` + secrets + `
bridge:
  source:
    type: fileSource
    path: /var/lib/ziti-controller/fabric-usage.json
`
}

// runStep runs a workflow step's script the way a GitHub-hosted runner does, with the step's env and the given
// overrides; an override of nil removes the variable. GITHUB_ACTIONS=true in the overrides makes it a runner: the
// step may register masks, and the output is checked as the runner would show it. otherwise registering a mask,
// which prints the value, fails the test. either way no synthetic credential may be visible, in the output or in
// the step summary, which is checked unmasked.
func (r *workflowRepo) runStep(t *testing.T, s workflowStep, overrides map[string]*string) result {
	t.Helper()
	script := filepath.Join(t.TempDir(), "step.sh")
	writeFile(t, script, s.Run, 0o644)
	var args []string
	switch s.Shell {
	case "bash":
		args = []string{"--noprofile", "--norc", "-eo", "pipefail", script}
	case "":
		args = []string{"-e", script}
	default:
		t.Fatalf("step '%s' uses shell '%s'", s.Name, s.Shell)
	}
	vars := map[string]string{
		"PATH":                pathWith(t, r.fakeBin),
		"HOME":                t.TempDir(),
		"LANG":                "C.UTF-8",
		"FAKE_STATE":          r.state,
		"FAKE_GO_RECORDINGS":  r.recordings,
		"GITHUB_STEP_SUMMARY": r.summary,
		"RUNNER_TEMP":         r.runnerTemp,
	}
	for k, v := range s.Env {
		sv, ok := v.(string)
		if !ok {
			t.Fatalf("step '%s' env '%s' is not a string", s.Name, k)
		}
		sv = strings.ReplaceAll(sv, "${{ runner.temp }}", r.runnerTemp)
		if strings.Contains(sv, "${{") {
			t.Fatalf("step '%s' env '%s' has an expression this test does not model: '%s'", s.Name, k, oneLine(sv))
		}
		vars[k] = sv
	}
	if strings.Contains(s.Run, "${{") {
		t.Fatalf("step '%s' script has an expression this test does not model", s.Name)
	}
	for k, v := range overrides {
		if v == nil {
			delete(vars, k)
		} else {
			vars[k] = *v
		}
	}
	var env []string
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	res := run(t, r.dir, env, 60*time.Second, "bash", args...)
	var masks []string
	res.output, masks = runnerView(t, res.output, vars["GITHUB_ACTIONS"] == "true")
	res.masks = masks
	assertNoSecrets(t, res.output)
	if summary, err := os.ReadFile(r.summary); err == nil {
		assertNoSecrets(t, string(summary))
	}
	return res
}

// runnerView returns the output as a runner shows it, in the lines runnerLines splits: each '::add-mask::' line is
// consumed and its value hidden from every later line. it also returns the registered values. outside a runner, a
// mask line fails the test. the steps' other workflow commands, such as their '::error::' lines, are the workflow's
// own and stay in the view.
func runnerView(t *testing.T, output string, runner bool) (string, []string) {
	t.Helper()
	var masks []string
	var b strings.Builder
	for i, line := range runnerLines(output) {
		if v, ok := strings.CutPrefix(line, "::add-mask::"); ok {
			if !runner {
				t.Errorf("output line %d registers a mask, and so prints the value, outside a runner", i+1)
			}
			masks = append(masks, v)
			continue
		}
		for _, m := range masks {
			line = strings.ReplaceAll(line, m, "***")
		}
		b.WriteString(line + "\n")
	}
	return b.String(), masks
}

func (r *workflowRepo) recorded(t *testing.T, name string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.state, name))
	if err != nil {
		return nil
	}
	assertNoSecrets(t, string(data))
	m := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			m[k] = v
		}
	}
	return m
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func str(s string) *string { return &s }

type stepCase struct {
	name      string
	mode      string             // FAKE_PYTEST or FAKE_GO
	overrides map[string]*string // step environment
	prepare   func(t *testing.T, r *workflowRepo)
	runner    bool // run as on a GitHub runner, where the step must register the admin token for masking
	pass      bool
	wants     []string                            // in the output as shown
	summary   []string                            // in the step summary
	check     func(t *testing.T, r *workflowRepo) // after a passing run
}

func removeEnvLine(key string) func(t *testing.T, r *workflowRepo) {
	return func(t *testing.T, r *workflowRepo) {
		data, err := os.ReadFile(r.envFile)
		if err != nil {
			t.Fatal(err)
		}
		re := regexp.MustCompile(`(?m)^` + key + `=.*\n`)
		writeFile(t, r.envFile, re.ReplaceAllString(string(data), ""), 0o600)
	}
}

func removeEnvFile(t *testing.T, r *workflowRepo) {
	if err := os.Remove(r.envFile); err != nil {
		t.Fatal(err)
	}
}

// runCases runs each case against a fresh scratch checkout; modeVar names the fake's mode variable
func runCases(t *testing.T, step workflowStep, modeVar string, cases []stepCase, base func(r *workflowRepo) map[string]*string) {
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newWorkflowRepo(t)
			if c.prepare != nil {
				c.prepare(t, r)
			}
			overrides := map[string]*string{}
			if base != nil {
				overrides = base(r)
			}
			if c.mode != "" {
				overrides[modeVar] = str(c.mode)
			}
			if c.runner {
				overrides["GITHUB_ACTIONS"] = str("true")
			}
			for k, v := range c.overrides {
				overrides[k] = v
			}
			res := r.runStep(t, step, overrides)
			if (res.status == 0) != c.pass {
				t.Fatalf("status %d, want pass=%v", res.status, c.pass)
			}
			assertContains(t, res.output, c.wants...)
			if c.runner && !slices.Contains(res.masks, syntheticAdminToken) {
				t.Errorf("the step did not register the admin token for masking")
			}
			if len(c.summary) > 0 {
				summary, err := os.ReadFile(r.summary)
				if err != nil {
					t.Fatalf("no step summary: %v", err)
				}
				assertContains(t, string(summary), c.summary...)
			}
			if c.pass && c.check != nil {
				c.check(t, r)
			}
		})
	}
}

// the python integration step: the admin token reaches pytest alone and is masked on a runner, only a complete run
// in which every test passed succeeds, and neither output nor summary shows a credential
func TestPythonIntegrationStep(t *testing.T) {
	requireTools(t, "bash", "python3", "sha256sum")
	step := loadStep(t, "docker-compose", "Run Python SDK integration tests")
	received := func(t *testing.T, r *workflowRepo) {
		got := r.recorded(t, "pytest.env")
		if got["token_sha256"] != digest(syntheticAdminToken) {
			t.Errorf("pytest did not receive the admin token from the instance .env")
		}
		if got["ziti_pwd"] != "" {
			t.Errorf("pytest received the instance's other secrets")
		}
		if !strings.Contains(got["args"], "--junitxml="+filepath.Join(r.runnerTemp, "python-integration.xml")) {
			t.Errorf("pytest did not write junit results to the runner's temp directory: '%s'", oneLine(got["args"]))
		}
	}
	runCases(t, step, "FAKE_PYTEST", []stepCase{
		{name: "configured run passes", mode: "pass", pass: true, check: received,
			wants: []string{"3 tests: 3 passed", "integration results: PASSED"}, summary: []string{"integration results: PASSED"}},
		{name: "configured run passes on a runner", mode: "pass", runner: true, pass: true, check: received},
		{name: "missing admin token", mode: "pass", prepare: removeEnvLine("ZROK2_ADMIN_TOKEN"), wants: []string{"must both be set"}},
		{name: "missing instance env file", mode: "pass", prepare: removeEnvFile, wants: []string{"not found"}},
		{name: "missing endpoint", mode: "pass", overrides: map[string]*string{"ZROK2_API_ENDPOINT": str("")}, wants: []string{"must both be set"}},
		{name: "every test skipped", mode: "skip-all", wants: []string{"3 skipped", "FAILED"}},
		{name: "one test skipped", mode: "skip-one", wants: []string{"skipped: tests.integration.test_fake.TestFake::test_b", "FAILED"}},
		{name: "test failure", mode: "fail", wants: []string{"failed: tests.integration.test_fake.TestFake::test_b", "exited with status 1"},
			summary: []string{"failed: tests.integration.test_fake.TestFake::test_b", "integration results: FAILED"}},
		{name: "test error", mode: "error", wants: []string{"error: tests.integration.test_fake.TestFake::test_b"}},
		{name: "no tests collected", mode: "none", wants: []string{"the results name no tests", "exited with status 5"}},
		{name: "no tests with a zero exit", mode: "none-ok", wants: []string{"the results name no tests"}},
		{name: "no results file", mode: "no-report", wants: []string{"unable to read junit results"}},
		{name: "nonzero exit with passing results", mode: "bad-exit", wants: []string{"exited with status 3"}},
		{name: "declared counts exceed the testcases", mode: "aggregate-mismatch",
			wants: []string{"declares 2 tests in a testsuite element but contains 1", "declares 1 skipped"}},
		{name: "credential in a failure message on a runner", mode: "fail-secret", runner: true,
			wants: []string{"failed: tests.integration.test_fake.TestFake::test_b", "admin token ***"}, summary: []string{"integration results: FAILED"}},
		{name: "credential in a failure message", mode: "fail-secret", overrides: map[string]*string{"FAKE_PYTEST_QUIET": str("1")},
			wants: []string{"failed: tests.integration.test_fake.TestFake::test_b"}},
		{name: "credential in a test name on a runner", mode: "name-secret", runner: true, pass: true,
			wants: []string{"passed: tests.integration.test_fake.TestFake::test_b[[redacted]]"}, summary: []string{"test_b[[redacted]]"}},
	}, nil)
}

// the examples step: the admin token reaches the harness alone and is masked on a runner, and the harness's status
// is the step's
func TestPythonExamplesStep(t *testing.T) {
	requireTools(t, "bash", "sha256sum")
	step := loadStep(t, "docker-compose", "Run Python SDK example tests")
	received := func(t *testing.T, r *workflowRepo) {
		got := r.recorded(t, "examples.env")
		if got["token_sha256"] != digest(syntheticAdminToken) {
			t.Errorf("the harness did not receive the admin token from the instance .env")
		}
		if got["ziti_pwd"] != "" {
			t.Errorf("the harness received the instance's other secrets")
		}
		if got["endpoint"] != "http://localhost:18080" {
			t.Errorf("the harness received endpoint '%s'", oneLine(got["endpoint"]))
		}
		// the compose instance's public frontend serves http on 8080
		if got["frontend"] != "http://:8080" {
			t.Errorf("the harness received frontend scheme and port '%s'", oneLine(got["frontend"]))
		}
	}
	runCases(t, step, "", []stepCase{
		{name: "configured run passes", pass: true, check: received},
		{name: "configured run passes on a runner", runner: true, pass: true, check: received},
		{name: "missing instance env file", prepare: removeEnvFile, wants: []string{"not found"}},
		{name: "harness failure", overrides: map[string]*string{"FAKE_EXAMPLES_STATUS": str("1")}},
	}, nil)
}

// the go integration step: the admin token comes from admin.secrets in the controller configuration and is masked
// on a runner, only a complete run in which every test passed succeeds, and neither output nor summary shows a
// credential. the event streams are recordings of real go test -json runs.
func TestGoIntegrationStep(t *testing.T) {
	requireTools(t, "bash", "python3", "awk", "sha256sum")
	step := loadStep(t, "linux-deploy", "Run Go SDK integration tests")
	ctrl := func(content string) func(t *testing.T, r *workflowRepo) {
		return func(t *testing.T, r *workflowRepo) { writeFile(t, r.ctrlConfig, content, 0o600) }
	}
	received := func(t *testing.T, r *workflowRepo) {
		got := r.recorded(t, "go.env")
		if got["token_sha256"] != digest(syntheticAdminToken) {
			t.Errorf("go test did not receive the first admin secret")
		}
		for _, arg := range []string{"test", "./sdk/golang/sdk/...", "-run Integration", "-json"} {
			if !strings.Contains(got["args"], arg) {
				t.Errorf("go was run without '%s': '%s'", arg, oneLine(got["args"]))
			}
		}
	}
	const pkg = "example.com/integrationfixture/sdk"
	runCases(t, step, "FAKE_GO", []stepCase{
		{name: "configured run passes", mode: "pass", pass: true, check: received,
			wants: []string{"4 tests: 4 passed", "integration results: PASSED"}, summary: []string{"integration results: PASSED"}},
		{name: "configured run passes on a runner", mode: "pass", runner: true, pass: true, check: received},
		{name: "secrets elsewhere precede admin", mode: "pass", pass: true, check: received,
			prepare: ctrl("frontend:\n  secrets:\n    - decoy\n\n" + ctrlConfig("    -   "+syntheticAdminToken+"  \n    - second\n"))},
		{name: "missing controller configuration", mode: "pass", prepare: func(t *testing.T, r *workflowRepo) { _ = os.Remove(r.ctrlConfig) },
			wants: []string{"unable to read controller configuration"}},
		{name: "no admin secrets", mode: "pass", prepare: ctrl("v: 4\n\nadmin:\n  tou_link: x\n\nbridge:\n  secrets:\n    - decoy\n"), wants: []string{"must both be set"}},
		{name: "empty admin secrets", mode: "pass", prepare: ctrl(ctrlConfig("")), wants: []string{"must both be set"}},
		{name: "missing endpoint", mode: "pass", overrides: map[string]*string{"ZROK2_API_ENDPOINT": str("")}, wants: []string{"must both be set"}},
		{name: "every test skipped", mode: "skip-all", wants: []string{"4 skipped", "FAILED"}},
		{name: "one test skipped", mode: "skip-one", wants: []string{"skipped: " + pkg + ".TestIntegrationOverview"}},
		{name: "test failure", mode: "fail", wants: []string{"failed: " + pkg + ".TestIntegrationShareLifecycle", "401 unauthorized", "admin token '[redacted]'"},
			summary: []string{"failed: " + pkg + ".TestIntegrationShareLifecycle"}},
		{name: "test failure on a runner", mode: "fail", runner: true, wants: []string{"401 unauthorized"}},
		{name: "test panic", mode: "panic", wants: []string{"failed: " + pkg + ".TestIntegrationEnableDisable", "unexpected nil"}},
		{name: "test timeout", mode: "timeout", wants: []string{"unfinished: " + pkg + ".TestIntegrationEnableDisable", "test timed out"}},
		{name: "no tests matched", mode: "none", wants: []string{"the results name no tests"}},
		{name: "build failure", mode: "build-fail", wants: []string{"build failed: " + pkg, "exited with status 1"}},
		{name: "no terminal package event", mode: "no-terminal", wants: []string{"package did not finish: " + pkg}},
		{name: "empty event object", mode: "empty-object", wants: []string{"has no known action"}},
		{name: "malformed event stream", mode: "malformed", wants: []string{"is not a go test -json event"}},
		{name: "nonzero exit with passing results", mode: "bad-exit", wants: []string{"exited with status 2"}},
	}, func(r *workflowRepo) map[string]*string {
		return map[string]*string{"ZROK2_CTRL_CONFIG": str(r.ctrlConfig)}
	})
}

// every step script in the workflow parses as bash, and every step the required run depends on is present
func TestWorkflowStepScriptsParse(t *testing.T) {
	requireTools(t, "bash")
	wf, err := dd.NewFromYAML[integrationWorkflow](filepath.Join(repoRoot(t), ".github", "workflows", "integration-tests.yml"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for job, steps := range map[string][]workflowStep{"docker-compose": wf.Jobs.DockerCompose.Steps, "linux-deploy": wf.Jobs.LinuxDeploy.Steps} {
		for _, s := range steps {
			if s.Run == "" {
				continue
			}
			n++
			script := filepath.Join(t.TempDir(), "step.sh")
			writeFile(t, script, s.Run, 0o644)
			if res := run(t, t.TempDir(), []string{"PATH=/usr/bin:/bin"}, 10*time.Second, "bash", "-n", script); res.status != 0 {
				t.Errorf("job '%s' step '%s' does not parse", job, s.Name)
			}
		}
	}
	if n == 0 {
		t.Fatal("the workflow has no step scripts")
	}
}
