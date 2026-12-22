//go:build linux

package integrationworkflow

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
)

const (
	nodeIntegrationStepName = "Run Node SDK integration tests"
	nodeConsumerStepName    = "Run Node SDK packed consumer"
	// the account token the fake controller hands the consumer harness; secretMarker keeps it out of the test log
	syntheticAccountToken = secretMarker + "acct7Rk2"
)

// nodeWrapper writes a node to dir that reports FAKE_NODE_VERSION, by default a release the SDK supports, and runs
// the host's node for anything else. the host's path is written into it, since the consumer is given no environment
// of the test's.
func nodeWrapper(t *testing.T, dir string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	if node, err = filepath.Abs(node); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "node"), `#!/usr/bin/env bash
if [[ "${1:-}" == --version ]]; then
    echo "${FAKE_NODE_VERSION:-v22.24.0}"
    exit 0
fi
exec '`+node+`' "$@"
`, 0o755)
}

// both Node SDK steps run in the compose job after the Python examples and before the end-to-end scenarios and the
// inventory, on the Node.js the job sets up, and only after every earlier step passed
func TestNodeSDKStepPlacement(t *testing.T) {
	wf, err := dd.NewFromYAML[integrationWorkflow](filepath.Join(repoRoot(t), ".github", "workflows", "integration-tests.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range wf.Jobs.DockerCompose.Steps {
		names = append(names, s.Name)
	}
	order := []string{"Run Python SDK example tests", nodeIntegrationStepName, nodeConsumerStepName, "Run end-to-end scenarios",
		"Inventory the controller"}
	for i := 1; i < len(order); i++ {
		if slices.Index(names, order[i-1]) < 0 || slices.Index(names, order[i-1]) > slices.Index(names, order[i]) {
			t.Errorf("the compose job does not run '%s' before '%s': '%s'", order[i-1], order[i], strings.Join(names, "', '"))
		}
	}
	for _, name := range []string{nodeIntegrationStepName, nodeConsumerStepName} {
		if s := loadStep(t, "docker-compose", name); s.If != "" {
			t.Errorf("'%s' runs '%s', not only after every earlier step passed", name, s.If)
		}
	}
	if s := loadStep(t, "docker-compose", nodeConsumerStepName); !strings.Contains(s.Run, "bash tests/node-sdk-scenario/packed-consumer.bash") {
		t.Errorf("'%s' runs '%s'", nodeConsumerStepName, oneLine(s.Run))
	}

	// the Node.js setup: the job's own, of the 22.x line, before either step
	type setupStep struct {
		Uses string         `dd:"uses"`
		With map[string]any `dd:"with"`
	}
	var jobs struct {
		Jobs struct {
			DockerCompose struct {
				Steps []setupStep `dd:"steps"`
			} `dd:"docker-compose"`
		} `dd:"jobs"`
	}
	if err := dd.BindFromYAML(&jobs, filepath.Join(repoRoot(t), ".github", "workflows", "integration-tests.yml")); err != nil {
		t.Fatal(err)
	}
	setup := -1
	for i, s := range jobs.Jobs.DockerCompose.Steps {
		if strings.HasPrefix(s.Uses, "actions/setup-node@") {
			setup = i
			if v := fmt.Sprint(s.With["node-version"]); v != "22.x" {
				t.Errorf("the compose job sets up Node.js '%s', not the 22.x line", oneLine(v))
			}
		}
	}
	if setup < 0 || setup > slices.Index(names, nodeIntegrationStepName) {
		t.Errorf("the compose job does not set up Node.js before '%s'", nodeIntegrationStepName)
	}
}

// the Node SDK integration step: the admin token reaches vitest alone and is masked on a runner, the suites run from
// the SDK's directory with test/integration/ alone and a JUnit report, and only a complete run in which every test
// passed succeeds. the reports are recordings of the real vitest's.
func TestNodeIntegrationStep(t *testing.T) {
	requireTools(t, "bash", "python3", "sha256sum", "node")
	step := loadStep(t, "docker-compose", nodeIntegrationStepName)
	node := func(t *testing.T, r *workflowRepo) {
		copyFile(t, filepath.Join("testdata", "node", "bin", "npm"), filepath.Join(r.fakeBin, "npm"))
		nodeWrapper(t, r.fakeBin)
		copyFile(t, filepath.Join("testdata", "node", "bin", "vitest"),
			filepath.Join(r.dir, "sdk", "nodejs", "sdk", "node_modules", ".bin", "vitest"))
	}
	received := func(t *testing.T, r *workflowRepo) {
		got := r.recorded(t, "vitest.env")
		if got["token_sha256"] != digest(syntheticAdminToken) {
			t.Errorf("vitest did not receive the admin token from the instance .env")
		}
		if got["ziti_pwd"] != "" {
			t.Errorf("vitest received the instance's other secrets")
		}
		if got["cwd"] != filepath.Join(r.dir, "sdk", "nodejs", "sdk") {
			t.Errorf("vitest ran in '%s', not the SDK's directory", oneLine(got["cwd"]))
		}
		for _, arg := range []string{"run test/integration/ ", "--reporter=junit", "--outputFile.junit=" + filepath.Join(r.runnerTemp, "node-integration.xml")} {
			if !strings.Contains(got["args"]+" ", arg) {
				t.Errorf("vitest was run without '%s': '%s'", arg, oneLine(got["args"]))
			}
		}
		data, _ := os.ReadFile(filepath.Join(r.state, "npm.log"))
		if string(data) != "npm ci --no-audit --no-fund in "+filepath.Join(r.dir, "sdk", "nodejs", "sdk")+"\n" {
			t.Errorf("npm was run as '%s'", oneLine(string(data)))
		}
	}
	with := func(extra func(t *testing.T, r *workflowRepo)) func(t *testing.T, r *workflowRepo) {
		return func(t *testing.T, r *workflowRepo) {
			node(t, r)
			if extra != nil {
				extra(t, r)
			}
		}
	}
	const listing = "test/integration/listing.test.ts::listing?integration???should?return?empty?accesses?list?for?fresh?environment"
	const share = "test/integration/share-lifecycle.test.ts::share?lifecycle?integration???should?create?a?private?tcpTunnel?share"
	runCases(t, step, "FAKE_VITEST", []stepCase{
		{name: "configured run passes", mode: "pass", prepare: with(nil), pass: true, check: received,
			wants: []string{"16 tests: 16 passed", "integration results: PASSED"}, summary: []string{"integration results: PASSED"}},
		{name: "configured run passes on a runner", mode: "pass", prepare: with(nil), runner: true, pass: true, check: received},
		{name: "missing admin token", mode: "pass", prepare: with(removeEnvLine("ZROK2_ADMIN_TOKEN")), wants: []string{"must both be set"}},
		{name: "missing instance env file", mode: "pass", prepare: with(removeEnvFile), wants: []string{"not found"}},
		{name: "missing endpoint", mode: "pass", prepare: with(nil), overrides: map[string]*string{"ZROK2_API_ENDPOINT": str("")},
			wants: []string{"must both be set"}},
		{name: "node 20", mode: "pass", prepare: with(nil), overrides: map[string]*string{"FAKE_NODE_VERSION": str("v20.20.1")},
			wants: []string{"needs Node.js 22.18 or later on the 22.x line, not 'v20.20.1'"}},
		{name: "node 22 before 22.18", mode: "pass", prepare: with(nil), overrides: map[string]*string{"FAKE_NODE_VERSION": str("v22.17.1")},
			wants: []string{"not 'v22.17.1'"}},
		{name: "node 24", mode: "pass", prepare: with(nil), overrides: map[string]*string{"FAKE_NODE_VERSION": str("v24.11.0")},
			wants: []string{"not 'v24.11.0'"}},
		{name: "npm ci fails", mode: "pass", prepare: with(nil), overrides: map[string]*string{"FAKE_NPM": str("ci-fail")},
			wants: []string{"simulated ci failure"}},
		{name: "every test skipped", mode: "skip-all", prepare: with(nil), wants: []string{"16 skipped", "integration results: FAILED"}},
		{name: "one test skipped", mode: "skip-one", prepare: with(nil), wants: []string{"skipped: " + listing, "integration results: FAILED"}},
		{name: "test failure", mode: "fail", prepare: with(nil), wants: []string{"failed: " + share, "exited with status 1"},
			summary: []string{"failed: " + share, "integration results: FAILED"}},
		{name: "credential in a failure on a runner", mode: "fail-secret", prepare: with(nil), runner: true,
			wants: []string{"admin token ***", "integration results: FAILED"}},
		{name: "no test files", mode: "none", prepare: with(nil), wants: []string{"unable to read junit results", "exited with status 1"}},
		{name: "no results file", mode: "no-report", prepare: with(nil), wants: []string{"unable to read junit results"}},
		{name: "nonzero exit with passing results", mode: "bad-exit", prepare: with(nil), wants: []string{"exited with status 1"}},
	}, func(r *workflowRepo) map[string]*string {
		recordings, err := filepath.Abs(filepath.Join("testdata", "vitest"))
		if err != nil {
			panic(err)
		}
		return map[string]*string{"FAKE_VITEST_RECORDINGS": str(recordings)}
	})
}

// fakeController answers the consumer harness's account creation as the controller's admin API does, and records the
// emails it was asked for
type fakeController struct {
	*httptest.Server
	mu     sync.Mutex
	emails []string
}

func newFakeController(t *testing.T, reject bool) *fakeController {
	t.Helper()
	c := &fakeController{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/account" || json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		email, _ := body["email"].(string)
		password, _ := body["password"].(string)
		c.mu.Lock()
		c.emails = append(c.emails, email)
		c.mu.Unlock()
		if reject || r.Header.Get("X-TOKEN") != syntheticAdminToken || password == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/zrok.v1+json")
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"accountToken":"%s"}`, syntheticAccountToken)
	}))
	t.Cleanup(c.Close)
	return c
}

// consumerRepo is a scratch checkout holding the real harness and consumer, with fake npm and node first on PATH; the
// fake npm packs and installs the stub SDK in testdata/node/package, which records what the consumer called
type consumerRepo struct {
	dir, fakeBin, state, tmp, summary string
	port                              int
}

func newConsumerRepo(t *testing.T) *consumerRepo {
	t.Helper()
	tmp := t.TempDir()
	r := &consumerRepo{dir: filepath.Join(tmp, "repo"), fakeBin: filepath.Join(tmp, "bin"), state: filepath.Join(tmp, "state"),
		tmp: filepath.Join(tmp, "tmp"), summary: filepath.Join(tmp, "summary.md"), port: frontendPort(t)}
	for _, name := range []string{"packed-consumer.bash", "consumer.mjs"} {
		copyFile(t, filepath.Join(repoRoot(t), "tests", "node-sdk-scenario", name), filepath.Join(r.dir, "tests", "node-sdk-scenario", name))
	}
	for _, d := range []string{r.state, r.tmp, filepath.Join(r.dir, "sdk", "nodejs", "sdk")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(t, filepath.Join("testdata", "node", "bin", "npm"), filepath.Join(r.fakeBin, "npm"))
	nodeWrapper(t, r.fakeBin)
	copyTree(t, filepath.Join("testdata", "node", "package"), filepath.Join(tmp, "stub", "package"))
	return r
}

func (r *consumerRepo) run(t *testing.T, endpoint string, vars map[string]string) result {
	t.Helper()
	env := map[string]string{
		"PATH":                           pathWith(t, r.fakeBin),
		"HOME":                           filepath.Join(r.tmp, "..", "outer-home"),
		"LANG":                           "C.UTF-8",
		"TMPDIR":                         r.tmp,
		"GITHUB_STEP_SUMMARY":            r.summary,
		"ZROK2_API_ENDPOINT":             endpoint,
		"ZROK2_ADMIN_TOKEN":              syntheticAdminToken,
		"ZROK2_FRONTEND_SCHEME":          "http",
		"ZROK2_FRONTEND_PORT":            fmt.Sprint(r.port),
		"ZROK2_CONSUMER_READY_TIMEOUT":   "5",
		"ZROK2_CONSUMER_STOP_TIMEOUT":    "3",
		"ZROK2_CONSUMER_REQUEST_TIMEOUT": "2",
		"FAKE_STATE":                     r.state,
		"FAKE_NODE_PACKAGE":              filepath.Join(filepath.Dir(r.dir), "stub", "package"),
		"FAKE_FRONTEND_PORT":             fmt.Sprint(r.port),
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
	res := run(t, r.dir, list, 60*time.Second, "bash", filepath.Join("tests", "node-sdk-scenario", "packed-consumer.bash"))
	var masks []string
	res.output, masks = runnerView(t, res.output, env["GITHUB_ACTIONS"] == "true")
	res.masks = masks
	assertNoSecrets(t, res.output)
	if strings.Contains(res.output, syntheticAccountToken) {
		t.Errorf("the output shows the account token")
	}
	if summary, err := os.ReadFile(r.summary); err == nil && (strings.Contains(string(summary), syntheticAccountToken) ||
		strings.Contains(string(summary), syntheticAdminToken)) {
		t.Errorf("the step summary shows a credential")
	}
	return res
}

func (r *consumerRepo) log(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.state, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func TestNodeConsumerHarness(t *testing.T) {
	requireTools(t, "bash", "node", "curl", "tar", "od", "cmp", "sha256sum")
	email := regexp.MustCompile(`^scenario-node-sdk-consumer-[0-9a-f]{16}@zrok\.internal$`)

	// the SDK was built and packed in its own directory, installed from the tarball in a consumer outside it, and used
	// through its public API, in order, by a consumer given the account token and not the admin token
	delivered := func(t *testing.T, r *consumerRepo, c *fakeController, res result) {
		sdk := filepath.Join(r.dir, "sdk", "nodejs", "sdk")
		npm := r.log(t, "npm.log")
		for _, want := range []string{"npm ci --no-audit --no-fund in " + sdk + "\n", "npm run build in " + sdk + "\n",
			"npm pack --pack-destination "} {
			if !strings.Contains(npm, want) {
				t.Errorf("npm was not run as '%s': '%s'", oneLine(want), oneLine(npm))
			}
		}
		install := regexp.MustCompile(`(?m)^npm install --no-audit --no-fund (\S+\.tgz) in (\S+)$`).FindStringSubmatch(npm)
		if install == nil || !strings.HasPrefix(install[2], r.tmp+"/") || !strings.HasPrefix(install[1], r.tmp+"/") {
			t.Errorf("the tarball was not installed in a consumer under the harness's temporary directory: '%s'", oneLine(npm))
		}
		want := "enable token_sha256=" + digest(syntheticAccountToken) + " admin=unset endpoint=" + c.URL + " home="
		calls := strings.Split(strings.TrimSpace(r.log(t, "sdk.log")), "\n")
		if len(calls) != 8 || !strings.HasPrefix(calls[0], want) || !strings.HasPrefix(calls[0][len(want):], r.tmp+"/") ||
			strings.Join(calls[1:], "|") != "setLogLevel 0|init|createShare public proxy public|listen|deleteShare shrnodefake|listShares|disable" {
			t.Errorf("the consumer's calls were '%s'", oneLine(strings.Join(calls, "', '")))
		}
		if len(c.emails) != 1 || !email.MatchString(c.emails[0]) {
			t.Errorf("the harness asked for the accounts '%s'", oneLine(strings.Join(c.emails, "', '")))
		}
		assertContains(t, res.output, fmt.Sprintf("the consumer shares 'shrnodefake.zrok.example', fetched at 'http://shrnodefake.zrok.example:%d/'", r.port),
			"INFO: consumer: node v", ", @openziti/zrok2 2.0.0\n")
		summary, _ := os.ReadFile(r.summary)
		assertContains(t, string(summary), "- Node SDK tarball: `openziti-zrok2-2.0.0.tgz`, sha256 `", "- Node SDK packed consumer: PASSED")
	}
	// the consumer was stopped, and its output shown with the account token removed
	shown := func(t *testing.T, r *consumerRepo, c *fakeController, res result) {
		assertContains(t, res.output, "----- consumer output -----")
	}
	cases := []struct {
		name   string
		vars   map[string]string
		reject bool
		runner bool
		pass   bool
		wants  []string
		check  func(t *testing.T, r *consumerRepo, c *fakeController, res result)
	}{
		{name: "the consumer delivers and releases", pass: true, check: delivered, wants: []string{
			"PASS: packed 'openziti-zrok2-2.0.0.tgz' (sha256 ", "PASS: installed the tarball in a clean consumer",
			"PASS: created the scenario account 'scenario-node-sdk-consumer-",
			"delivered the consumer's response exactly, through the public frontend and OpenZiti",
			"PASS: the consumer released its share, disabled its environment and stopped", "packed-consumer: PASSED"}},
		{name: "the consumer delivers and releases on a runner", runner: true, pass: true, check: func(t *testing.T, r *consumerRepo, c *fakeController, res result) {
			if !slices.Contains(res.masks, syntheticAccountToken) {
				t.Errorf("the harness did not register the account token for masking")
			}
		}},
		{name: "missing admin token", vars: map[string]string{"ZROK2_ADMIN_TOKEN": ""}, wants: []string{"must both be set"}},
		{name: "missing endpoint", vars: map[string]string{"ZROK2_API_ENDPOINT": ""}, wants: []string{"must both be set"}},
		{name: "unsupported frontend scheme", vars: map[string]string{"ZROK2_FRONTEND_SCHEME": "ftp"}, wants: []string{"not 'ftp'"}},
		{name: "missing frontend port", vars: map[string]string{"ZROK2_FRONTEND_PORT": ""}, wants: []string{"ZROK2_FRONTEND_PORT must be a port number"}},
		{name: "node 20", vars: map[string]string{"FAKE_NODE_VERSION": "v20.20.1"}, wants: []string{"Node.js 22.18 or later on the 22.x line is required, not 'v20.20.1'"}},
		{name: "the build fails", vars: map[string]string{"FAKE_NPM": "build-fail"}, wants: []string{"simulated build failure", "the SDK could not be built and packed"}},
		{name: "no tarball", vars: map[string]string{"FAKE_NPM": "pack-none"}, wants: []string{"npm pack did not leave exactly one tarball"}},
		{name: "two tarballs", vars: map[string]string{"FAKE_NPM": "pack-two"}, wants: []string{"npm pack did not leave exactly one tarball"}},
		{name: "the install fails", vars: map[string]string{"FAKE_NPM": "install-fail"}, wants: []string{"simulated install failure",
			"the tarball could not be installed in a clean consumer"}},
		{name: "the account is refused", reject: true, wants: []string{"could not create the scenario account 'scenario-node-sdk-consumer-", "(status '401')"}},
		{name: "the native binding fails", vars: map[string]string{"FAKE_SDK": "init-fails"}, check: shown,
			wants: []string{"simulated native binding failure", "the consumer exited with status 1 before it was ready"}},
		{name: "the native binding prints the account token", vars: map[string]string{"FAKE_SDK": "leak-token"}, check: shown,
			wants: []string{"unable to load the identity of [redacted]"}},
		{name: "the share has no endpoint", vars: map[string]string{"FAKE_SDK": "no-endpoint"},
			wants: []string{"expected one frontend endpoint, got 0", "before it was ready"}},
		{name: "the share's endpoint is a url", vars: map[string]string{"FAKE_SDK": "malformed-endpoint"}, check: shown,
			wants: []string{"malformed endpoint 'http://shrnodefake.zrok.example/'"}},
		{name: "the frontend serves another response", vars: map[string]string{"FAKE_SDK": "wrong-response"}, check: shown,
			wants: []string{"answered status 200 with 16 bytes that are not the response, not the consumer's response, within 5s"}},
		{name: "the frontend never answers", vars: map[string]string{"FAKE_SDK": "unreachable"}, check: shown,
			wants: []string{"answered no complete response (curl exit 7, status 000)"}},
		{name: "the frontend cuts the response short", vars: map[string]string{"FAKE_SDK": "short-body"}, check: shown,
			wants: []string{"answered no complete response (curl exit 18, status 200), not the consumer's response, within 5s"}},
		{name: "the release fails", vars: map[string]string{"FAKE_SDK": "release-fails"}, check: shown,
			wants: []string{"unable to release the share: Error: simulated unshare failure", "exited with status 1 without releasing"}},
		{name: "the share is still listed", vars: map[string]string{"FAKE_SDK": "still-listed"}, check: shown,
			wants: []string{"the environment still lists share 'shrnodefake' after its release", "without releasing"}},
		{name: "the release hangs", vars: map[string]string{"FAKE_SDK": "release-hangs"}, check: shown,
			wants: []string{"the consumer did not release and stop within 3s of SIGINT", "the consumer did not stop within 3s and was killed"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newConsumerRepo(t)
			ctrl := newFakeController(t, c.reject)
			vars := map[string]string{}
			if c.runner {
				vars["GITHUB_ACTIONS"] = "true"
			}
			for k, v := range c.vars {
				vars[k] = v
			}
			res := r.run(t, ctrl.URL, vars)
			if (res.status == 0) != c.pass {
				t.Fatalf("status %d, want pass=%v", res.status, c.pass)
			}
			assertContains(t, res.output, c.wants...)
			if !c.pass {
				assertContains(t, res.output, "packed-consumer: FAILED")
			}
			if c.check != nil {
				c.check(t, r, ctrl, res)
			}
			if entries, err := os.ReadDir(r.tmp); err != nil || len(entries) > 0 {
				t.Errorf("the harness left its temporary directory behind")
			}
		})
	}
}
