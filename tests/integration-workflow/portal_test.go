//go:build linux

package integrationworkflow

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
)

// the authentication portal step: tests/portal-scenario/dangerous.linux.bash, run as the Linux job runs it, with its
// host path pointed into the test's own root, its pinned release digests pointed at a stand-in release the test
// makes, and sudo, curl and go as fakes from testdata/portal/bin. the fake curl serves the stand-in release, and only
// for the v2.0.12 release's URLs over HTTPS. the browser and certutil the step finds are links to
// testdata/listing/tools/never-run, which fails the test if anything runs it: the step only hands them on.

const (
	portalStepName = "Run authentication portal scenarios"
	portalArchive  = "zrok_2.0.12_linux_amd64.tar.gz"
	// what the stand-in release's zrok2 holds; the step verifies it and never runs it
	portalFormerContent = "the v2.0.12 release's zrok2, as this test stands it in\n"
)

var portalPins = regexp.MustCompile(`(?m)^(FORMER_ARCHIVE_SHA256|FORMER_BINARY_SHA256)=[0-9a-f]{64}$`)

// portalRelease is how the stand-in release differs from the one the step pins
type portalRelease struct {
	noBinary       bool   // the archive has no zrok2
	altered        bool   // the archive served is not the one pinned
	unlisted       bool   // the published checksums do not list the archive
	binaryMismatch bool   // the zrok2 in the archive is not the one pinned
	served         string // the release directory the fake curl serves
	binaryDigest   string // the digest of the zrok2 the step pins
}

type portalRepo struct {
	dir, root, etc, state, runnerTemp, summary string
	release                                    portalRelease
	fakes                                      hostFakes
}

// newPortalRepo prepares the step's scratch checkout and stand-in release, with the named host tools present among
// the fakes
func newPortalRepo(t *testing.T, release portalRelease, tools ...string) *portalRepo {
	t.Helper()
	tmp := t.TempDir()
	r := &portalRepo{
		dir:        filepath.Join(tmp, "repo"),
		root:       tmp,
		etc:        filepath.Join(tmp, "etc", "zrok2"),
		state:      filepath.Join(tmp, "state"),
		runnerTemp: filepath.Join(tmp, "runner-temp"),
		summary:    filepath.Join(tmp, "summary.md"),
		release:    release,
	}
	for _, d := range []string{r.etc, r.state, r.runnerTemp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	archiveDigest := r.makeRelease(t, filepath.Join(tmp, "release"))

	root := repoRoot(t)
	script, err := os.ReadFile(filepath.Join(root, "tests", "portal-scenario", "dangerous.linux.bash"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(script)
	from := "ZROK2_ETC=/etc/zrok2\n"
	if n := strings.Count(content, from); n != 1 {
		t.Fatalf("the script has %d lines '%s', not 1; this test rewrites it", n, strings.TrimSpace(from))
	}
	content = strings.Replace(content, from, "ZROK2_ETC="+r.etc+"\n", 1)
	if n := len(portalPins.FindAllString(content, -1)); n != 2 {
		t.Fatalf("the script pins %d release digests, not 2; this test rewrites them", n)
	}
	content = portalPins.ReplaceAllStringFunc(content, func(line string) string {
		name, _, _ := strings.Cut(line, "=")
		if name == "FORMER_ARCHIVE_SHA256" {
			return name + "=" + archiveDigest
		}
		return name + "=" + r.release.binaryDigest
	})
	writeFile(t, filepath.Join(r.dir, "tests", "portal-scenario", "dangerous.linux.bash"), content, 0o755)
	copyFile(t, filepath.Join(root, "tests", "integration-workflow", "check-results.py"),
		filepath.Join(r.dir, "tests", "integration-workflow", "check-results.py"))
	writeFile(t, filepath.Join(r.etc, "ctrl.yml"), ctrlConfig("    - "+syntheticAdminToken+"\n"), 0o640)

	fakes := filepath.Join(tmp, "fakes")
	commands := map[string]string{}
	for _, c := range []string{"go", "sudo", "curl"} {
		commands[c] = absolute(t, filepath.Join("testdata", "portal", "bin", c))
	}
	for _, tool := range tools {
		commands[tool] = absolute(t, filepath.Join("testdata", "listing", "tools", "never-run"))
	}
	linkCommands(t, fakes, commands)
	approved := filepath.Join(tmp, "approved")
	utilities := map[string]string{}
	for _, u := range append(slices.Clone(approvedUtilities), "stat", "gzip") {
		utilities[u] = ""
	}
	linkCommands(t, approved, utilities)
	r.fakes = hostFakes{dir: fakes, approved: []string{approved}, commands: append([]string{"sudo", "curl", "go"}, tools...)}
	return r
}

// makeRelease writes the stand-in release into dir, as the release publishes it: the archive and the checksums. it
// returns the digest the step pins for the archive, and records the one it pins for the binary.
func (r *portalRepo) makeRelease(t *testing.T, dir string) string {
	t.Helper()
	files := []struct{ name, content string }{{"CHANGELOG.md", "# CHANGELOG\n"}, {"LICENSE", "license\n"}, {"README.md", "# zrok\n"}}
	if !r.release.noBinary {
		files = append(files, struct{ name, content string }{"zrok2", portalFormerContent})
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		mode := int64(0o644)
		if f.name == "zrok2" {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: mode, Size: int64(len(f.content)), ModTime: time.Unix(1, 0)}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()
	pinned := digest(string(archive))
	listed := pinned
	if r.release.unlisted {
		listed = digest("another archive")
	}
	checksums := fmt.Sprintf("%s  ./zrok_2.0.12_darwin_amd64.tar.gz\n%s  ./%s\n", digest("darwin"), listed, portalArchive)
	if r.release.altered {
		archive = append(slices.Clone(archive), 0)
	}
	writeFile(t, filepath.Join(dir, portalArchive), string(archive), 0o644)
	writeFile(t, filepath.Join(dir, "checksums.sha256.txt"), checksums, 0o644)
	r.release.served = dir
	r.release.binaryDigest = digest(portalFormerContent)
	if r.release.binaryMismatch {
		r.release.binaryDigest = digest("another zrok2")
	}
	return pinned
}

type portalRun struct {
	status int
	output string
	masks  []string
}

// run runs the workflow step's script with the step's environment, or the script itself with args when given; an
// empty override removes the variable
func (r *portalRepo) run(t *testing.T, overrides map[string]string, args ...string) portalRun {
	t.Helper()
	step := loadStep(t, "linux-deploy", portalStepName)
	vars := map[string]string{
		"PATH":                strings.Join(append([]string{r.fakes.dir}, r.fakes.approved...), string(os.PathListSeparator)),
		"HOME":                t.TempDir(),
		"LANG":                "C.UTF-8",
		"FAKE_STATE":          r.state,
		"FAKE_ROOT":           r.root,
		"FAKE_RELEASE":        r.release.served,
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
		command = append([]string{filepath.Join(r.dir, "tests", "portal-scenario", "dangerous.linux.bash")}, args...)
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
	return portalRun{status: status, output: view, masks: masks}
}

// given returns what the fake go was given, by variable
func (r *portalRepo) given(t *testing.T) map[string]string {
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

func (r *portalRepo) calls(t *testing.T) string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(r.state, "calls"))
	return string(data)
}

// leftBehind fails the test if the step's temporary directory remains
func (r *portalRepo) leftBehind(t *testing.T) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(r.runnerTemp, "portal-scenario.??????")); len(left) > 0 {
		t.Errorf("the temporary directory remains: '%s'", strings.Join(left, "', '"))
	}
}

// noCredentials fails the test if the output or step summary shows the admin secret
func (r *portalRepo) noCredentials(t *testing.T, res portalRun) {
	t.Helper()
	assertNoSecrets(t, res.output)
	summary, _ := os.ReadFile(r.summary)
	if strings.Contains(res.output, syntheticAdminToken) || strings.Contains(string(summary), syntheticAdminToken) {
		t.Errorf("the admin secret is visible")
	}
}

func TestPortalScenarioStepPlacement(t *testing.T) {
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
	// the account step reconfigures and restarts the controller; the portal scenario runs against it as deployed
	if !(at(listingStepName) < at(portalStepName) && at(portalStepName) < at(accountStepName)) {
		t.Errorf("'%s' does not run after '%s' and before '%s': '%s'", portalStepName, listingStepName, accountStepName, strings.Join(names, "', '"))
	}
	s := loadStep(t, "linux-deploy", portalStepName)
	if s.If != "" {
		t.Errorf("'%s' runs '%s', not only after every earlier step passed", portalStepName, s.If)
	}
	if !strings.Contains(s.Run, "tests/portal-scenario/dangerous.linux.bash --disposable-instance") {
		t.Errorf("'%s' runs '%s'", portalStepName, oneLine(s.Run))
	}
}

// TestPortalScenarioStepPinsTheRelease holds the script to the v2.0.12 release's linux amd64 archive as it is
// published, and the zrok2 in it
func TestPortalScenarioStepPinsTheRelease(t *testing.T) {
	script, err := os.ReadFile(filepath.Join(repoRoot(t), "tests", "portal-scenario", "dangerous.linux.bash"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"FORMER_RELEASE=https://github.com/openziti/zrok/releases/download/v2.0.12\n",
		"FORMER_ARCHIVE=" + portalArchive + "\n",
		"FORMER_ARCHIVE_SHA256=36ef9f8637ca241d50a9af5055e6625cca66dea58ee4b77863ace6638c8e9302\n",
		"FORMER_BINARY_SHA256=f3f8935500253d85ae715ced15faa8203f509442b87772201b01641a34a0b47f\n",
	} {
		if strings.Count(string(script), want) != 1 {
			t.Errorf("the script does not pin '%s' once", strings.TrimSpace(want))
		}
	}
}

func TestPortalScenarioStep(t *testing.T) {
	requireTools(t, "bash", "python3", "awk", "sha256sum", "stat", "tar", "gzip")

	t.Run("passes, handing the scenario the instance, the verified release, the browser and certutil", func(t *testing.T) {
		t.Parallel()
		r := newPortalRepo(t, portalRelease{}, listingTools...)
		res := r.run(t, nil)
		if res.status != 0 {
			t.Fatalf("status %d", res.status)
		}
		assertContains(t, res.output, "integration results: PASSED", "portal scenario: PASSED", "what the scenario observed:",
			"    | TestAuthenticationPortalScenario/saml_sign-out: after signing out, the request was sent to sign in",
			"portal scenario: the v2.0.12 release's zrok2: archive SHA-256")
		r.noCredentials(t, res)
		r.leftBehind(t)

		got := r.given(t)
		if !strings.Contains(got["args"], "test ./tests/portal-scenario/ -run ^TestAuthenticationPortalScenario$") || !strings.Contains(got["args"], "-json") {
			t.Errorf("go was run as '%s'", oneLine(got["args"]))
		}
		want := map[string]string{
			"ZROK2_API_ENDPOINT":         "http://127.0.0.1:18080",
			"ZROK2_PORTAL_BINARY":        "/usr/bin/zrok2",
			"ZROK2_PORTAL_FRONTEND":      "127.0.0.1:8080",
			"ZROK2_PORTAL_BROWSER":       filepath.Join(r.fakes.dir, "google-chrome"),
			"ZROK2_PORTAL_CERTUTIL":      filepath.Join(r.fakes.dir, "certutil"),
			"ZROK2_PORTAL_FORMER_SHA256": digest(portalFormerContent),
			"former_sha256":              digest(portalFormerContent),
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("the scenario was given '%s' '%s', not '%s'", k, got[k], v)
			}
		}
		workdir := filepath.Dir(got["ZROK2_PORTAL_REPORT"])
		if !strings.HasPrefix(workdir, filepath.Join(r.runnerTemp, "portal-scenario.")) || got["workdir_mode"] != "700" {
			t.Errorf("the report '%s' is not in a private temporary directory of the step (mode %s)", got["ZROK2_PORTAL_REPORT"], got["workdir_mode"])
		}
		if got["ZROK2_PORTAL_FORMER_BINARY"] != filepath.Join(workdir, "former", "zrok2") {
			t.Errorf("the release's zrok2 '%s' is not in the step's temporary directory", got["ZROK2_PORTAL_FORMER_BINARY"])
		}
		if got["token_sha256"] != digest(syntheticAdminToken) {
			t.Error("the scenario was not given the instance's admin secret")
		}
		calls := r.calls(t)
		if strings.Count(calls, "sudo cat ") != 1 || strings.Count(calls, "curl ") != 2 || strings.Count(calls, "\n") != 3 {
			t.Errorf("sudo and curl ran other than the one read and the two downloads:\n%s", inert(calls))
		}
	})

	t.Run("uses Chromium when there is no Google Chrome", func(t *testing.T) {
		t.Parallel()
		r := newPortalRepo(t, portalRelease{}, "chromium", "certutil")
		res := r.run(t, nil)
		if res.status != 0 {
			t.Fatalf("status %d", res.status)
		}
		if got := r.given(t)["ZROK2_PORTAL_BROWSER"]; got != filepath.Join(r.fakes.dir, "chromium") {
			t.Errorf("the scenario was given the browser '%s'", got)
		}
	})

	t.Run("masks the admin secret on a runner", func(t *testing.T) {
		t.Parallel()
		r := newPortalRepo(t, portalRelease{}, listingTools...)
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
		r := newPortalRepo(t, portalRelease{}, listingTools...)
		res := r.run(t, map[string]string{"FAKE_GO": "fail"})
		if res.status == 0 {
			t.Fatal("the step passed")
		}
		assertContains(t, res.output, "integration results: FAILED", "portal scenario: FAILED", "what the scenario observed:", "401 unauthorized")
		r.noCredentials(t, res)
		r.leftBehind(t)
	})

	for _, mode := range []string{"skip-all", "skip-one", "none", "panic", "timeout", "build-fail"} {
		t.Run("an incomplete scenario fails: "+mode, func(t *testing.T) {
			t.Parallel()
			r := newPortalRepo(t, portalRelease{}, listingTools...)
			res := r.run(t, map[string]string{"FAKE_GO": mode})
			if res.status == 0 {
				t.Fatal("the step passed")
			}
			assertContains(t, res.output, "portal scenario: FAILED")
			r.noCredentials(t, res)
			r.leftBehind(t)
		})
	}

	// a release that does not match fails the step before the admin secret is read or the scenario runs
	for name, c := range map[string]struct {
		release   portalRelease
		overrides map[string]string
		says      string
	}{
		"a download that fails":                {overrides: map[string]string{"FAKE_CURL": "fail"}, says: "could not download 'https://github.com/openziti/zrok/releases/download/v2.0.12/" + portalArchive + "'"},
		"an archive that is not pinned":        {release: portalRelease{altered: true}, says: "the release archive '" + portalArchive + "' has the SHA-256"},
		"an archive the release does not list": {release: portalRelease{unlisted: true}, says: "the release's published checksums do not list '" + portalArchive + "'"},
		"an archive without zrok2":             {release: portalRelease{noBinary: true}, says: "has no 'zrok2'"},
		"a zrok2 that is not pinned":           {release: portalRelease{binaryMismatch: true}, says: "the release's zrok2 has the SHA-256 '" + digest(portalFormerContent) + "', not the pinned"},
	} {
		t.Run("with "+name+", fails before the scenario", func(t *testing.T) {
			t.Parallel()
			r := newPortalRepo(t, c.release, listingTools...)
			res := r.run(t, c.overrides)
			if res.status == 0 {
				t.Fatal("the step passed")
			}
			if r.given(t) != nil {
				t.Error("the scenario ran")
			}
			if strings.Contains(r.calls(t), "sudo ") {
				t.Error("the admin secret was read")
			}
			assertContains(t, res.output, c.says)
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
			r := newPortalRepo(t, portalRelease{}, c.tools...)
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

	t.Run("refuses without --disposable-instance, reading and downloading nothing", func(t *testing.T) {
		t.Parallel()
		r := newPortalRepo(t, portalRelease{}, listingTools...)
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
