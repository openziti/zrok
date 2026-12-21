//go:build linux

package integrationworkflow

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/zrok/v2/controller/config"
)

// the deployment scripts' credentials, as the fakes in testdata/deploy produce them. every one contains secretMarker,
// so an output can be searched for all of them at once.
const (
	secretMarker    = "SYNTHSECRET"
	workflowCommand = "::warning::SYNTHCOMMAND" // a log line the fakes print that would act as a workflow command
	fakeEnrollJWT   = "eyJSYNTHSECRETenroll.eyJzdWIiOiJyb3V0ZXIxIn0.c2lnbmF0dXJl"
)

// generated is the n-th secret a script generates, in the order it generates them
func generated(n int) string { return fmt.Sprintf("SYNTHSECRET+gen%d/Qx=", n) }

// accountToken is the n-th account token the fake controller issues
func accountToken(n int) string { return fmt.Sprintf("SYNTHSECRETacct%d", n) }

// deployRepo is a scratch checkout holding the deployment scripts and what they read: the real Docker Compose
// instance directory, and the real Linux script with the four host paths it hard-codes pointed at fakes. it is a git
// repository with one commit, head, which is the candidate the scripts identify. every command either script runs
// that would touch the host is a fake from testdata/deploy/bin.
type deployRepo struct {
	dir, bin, state, etc, pkgs, tmp, summary, home string
	head, short                                    string // the commit, in full and as git abbreviates it
	fakes                                          hostFakes
}

// approvedUtilities are the host's commands the deployment scripts, their fakes and the job steps may run: ordinary
// utilities that read and write files and text, none of which acts on the host's packages, services, containers,
// journals, processes or network. the scripts' PATH holds the fakes and these alone, so that a host command a script
// comes to run without a fake fails to resolve.
// git and tar are among them: the scripts read the candidate from the scratch checkout and extract its files.
var approvedUtilities = []string{"awk", "basename", "bash", "cat", "chmod", "cp", "cut", "date", "dirname", "env",
	"find", "git", "grep", "head", "jq", "ls", "mkdir", "mktemp", "mv", "python3", "readlink", "rm", "sed", "seq",
	"sha256sum", "sort", "tail", "tar", "tee", "touch", "tr", "uniq", "wc", "xargs"}

// the user's own ziti CLI configuration, which no run may read or change
const userZitiConfig = `{"sentinel":"the user's ziti CLI configuration"}`

// a line an earlier instance's controller logged, at the start of 1970, with a credential of its own
const earlierJournal = "Jan 01 00:16:40 runner fake[1]: earlier instance: credential SYNTHSECRET+earlier/Qx=\n"

// hostCommands are the commands the deployment scripts run that would act on the host: its packages, services,
// containers, journals, processes or network. base64 and sleep are among them because the tests depend on their fakes:
// the real base64 would make generated secrets that no check could recognize.
var hostCommands = []string{"apt-get", "base64", "curl", "docker", "dpkg", "dpkg-deb", "dpkg-query", "fuser", "goreleaser", "influx",
	"journalctl", "nc", "node", "npm", "psql", "rabbitmqctl", "sleep", "sudo", "systemctl", "ziti", "zrok2"}

// hostFakes describes the fakes a deployment script must reach in place of the host's commands
type hostFakes struct {
	dir      string   // the fakes' directory
	approved []string // the directories of approved commands that follow it on PATH, and nothing else does
	commands []string // commands the scripts find on PATH, each of which must resolve to dir/<command>
	paths    []string // fakes the linux script names by path
}

// linkCommands fills dir with links to the named commands, each found on the test's own PATH or at the given path.
// a command the host lacks is left out, and fails to resolve where it is used.
func linkCommands(t *testing.T, dir string, commands map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range commands {
		if target == "" {
			var err error
			if target, err = exec.LookPath(name); err != nil {
				continue
			}
		}
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// verify proves, before a deployment script starts, that it cannot reach the host's commands: the PATH it will have is
// exactly the fakes' directory and the given directories of approved commands, none of which holds a host command;
// every fake is an executable file; and bash, given that environment, resolves each command to its fake. it asks
// bash itself, which passes over a file that is not executable and takes the next command of that name on PATH.
func (h hostFakes) verify(env []string) error {
	var problems []string
	var path string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			path = v
		}
	}
	if want := strings.Join(append([]string{h.dir}, h.approved...), string(os.PathListSeparator)); path != want {
		problems = append(problems, fmt.Sprintf("PATH is '%s', not the fakes and approved commands '%s'", path, want))
	}
	for _, dir := range h.approved {
		for _, c := range h.commands {
			if _, err := os.Lstat(filepath.Join(dir, c)); err == nil {
				problems = append(problems, fmt.Sprintf("the approved commands in '%s' include the host command '%s'", dir, c))
			}
		}
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		return err
	}
	for _, path := range append(slices.Clone(h.paths), fakePaths(h.dir, h.commands)...) {
		info, err := os.Stat(path)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("fake '%s' is missing", path))
		case !info.Mode().IsRegular() || info.Mode().Perm()&0o100 == 0:
			problems = append(problems, fmt.Sprintf("fake '%s' is not an executable file", path))
		}
	}
	cmd := exec.Command(bash, "--noprofile", "--norc", "-c", `for c; do printf '%s\t%s\n' "$c" "$(type -P -- "$c")"; done`,
		"preflight")
	cmd.Args = append(cmd.Args, h.commands...)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("resolving the host commands: %w", err)
	}
	resolved := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		if name, path, ok := strings.Cut(sc.Text(), "\t"); ok {
			resolved[name] = path
		}
	}
	for _, c := range h.commands {
		if want := filepath.Join(h.dir, c); resolved[c] != want {
			problems = append(problems, fmt.Sprintf("'%s' resolves to '%s', not its fake '%s'", c, resolved[c], want))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func fakePaths(dir string, commands []string) []string {
	var paths []string
	for _, c := range commands {
		paths = append(paths, filepath.Join(dir, c))
	}
	return paths
}

// start verifies the fakes and only then runs the command, as execute does. a failed verification returns its error
// and runs nothing.
func (h hostFakes) start(t *testing.T, dir string, env []string, timeout time.Duration, stdout, stderr io.Writer, name string, args ...string) (int, bool, error) {
	t.Helper()
	if err := h.verify(env); err != nil {
		return 0, false, err
	}
	status, finished := execute(t, dir, env, timeout, stdout, stderr, name, args...)
	return status, finished, nil
}

// the host paths dangerous.linux.test.bash hard-codes, each of which must appear exactly once
func linuxRewrites(bin, etc string) map[string]string {
	return map[string]string{
		"ZITI_BIN=/usr/bin/ziti\n":   "ZITI_BIN=" + bin + "/ziti\n",
		"ZROK2_BIN=/usr/bin/zrok2\n": "ZROK2_BIN=" + bin + "/zrok2\n",
		"ZROK2_ETC=/etc/zrok2\n":     "ZROK2_ETC=" + etc + "\n",
		`BOOTSTRAP_SCRIPT="/opt/openziti/etc/zrok2/zrok2-bootstrap.bash"`: `BOOTSTRAP_SCRIPT="` + bin + `/zrok2-bootstrap"`,
	}
}

func newDeployRepo(t *testing.T) *deployRepo {
	t.Helper()
	root := repoRoot(t)
	tmp := t.TempDir()
	r := &deployRepo{
		dir:     filepath.Join(tmp, "repo"),
		state:   filepath.Join(tmp, "state"),
		etc:     filepath.Join(tmp, "etc", "zrok2"),
		pkgs:    filepath.Join(tmp, "pkgs"),
		tmp:     filepath.Join(tmp, "tmp"),
		summary: filepath.Join(tmp, "summary.md"),
	}
	r.home = filepath.Join(tmp, "home")
	var err error
	if r.bin, err = filepath.Abs(filepath.Join("testdata", "deploy", "bin")); err != nil {
		t.Fatal(err)
	}
	// the job steps' own fakes, without the workflow tests' pass-through sudo, and the approved utilities
	jobFakes, utilities := filepath.Join(tmp, "path", "job"), filepath.Join(tmp, "path", "utilities")
	linkCommands(t, jobFakes, map[string]string{
		"go":     filepath.Join(root, "tests", "integration-workflow", "testdata", "bin", "go"),
		"pytest": filepath.Join(root, "tests", "integration-workflow", "testdata", "bin", "pytest"),
	})
	approved := map[string]string{}
	for _, c := range approvedUtilities {
		approved[c] = ""
	}
	linkCommands(t, utilities, approved)
	r.fakes = hostFakes{dir: r.bin, approved: []string{jobFakes, utilities}, commands: hostCommands,
		paths: []string{filepath.Join(r.bin, "ziti"), filepath.Join(r.bin, "zrok2"), filepath.Join(r.bin, "zrok2-bootstrap")}}
	for _, d := range []string{r.state, r.tmp, r.home, filepath.Join(r.dir, "ui"), filepath.Join(r.dir, "agent", "agentUi")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(r.home, ".config", "ziti", "ziti-cli.json"), userZitiConfig, 0o600)
	writeFile(t, filepath.Join(r.state, "earlier-journal"), earlierJournal, 0o644)

	// the compose instance directory, without any .env a local run left behind
	instance := filepath.Join(root, "docker", "compose", "zrok2-instance")
	entries, err := os.ReadDir(instance)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || e.Name() == ".env" {
			continue
		}
		copyFile(t, filepath.Join(instance, e.Name()), filepath.Join(r.dir, "docker", "compose", "zrok2-instance", e.Name()))
	}

	linux, err := os.ReadFile(filepath.Join(root, "nfpm", "dangerous.linux.test.bash"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(linux)
	for from, to := range linuxRewrites(r.bin, r.etc) {
		if n := strings.Count(script, from); n != 1 {
			t.Fatalf("dangerous.linux.test.bash has %d of '%s', which the test points at a fake", n, strings.TrimSpace(from))
		}
		script = strings.Replace(script, from, to, 1)
	}
	writeFile(t, filepath.Join(r.dir, "nfpm", "dangerous.linux.test.bash"), script, 0o755)
	r.writeCanary(t, filepath.Join(instance, "compose.canary.yml"))
	r.writeComposeModel(t, instance)

	// what git leaves untracked here, as in the repository: the instance's .env, build products and local tools
	copyFile(t, filepath.Join(root, ".gitignore"), filepath.Join(r.dir, ".gitignore"))
	copyFile(t, filepath.Join(root, "ui", ".gitignore"), filepath.Join(r.dir, "ui", ".gitignore"))
	copyFile(t, filepath.Join(root, "agent", "agentUi", ".gitignore"), filepath.Join(r.dir, "agent", "agentUi", ".gitignore"))
	r.git(t, "init", "-q")
	r.commit(t)
	r.writePackages(t, r.short)
	return r
}

// git runs git in the scratch checkout, with the test's home and no system configuration, and returns its output
func (r *deployRepo) git(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=fixture", "-c", "user.email=fixture@zrok.invalid",
		"-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = []string{"HOME=" + r.home, "PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", oneLine(strings.Join(args, " ")), err, inert(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// commit records everything in the scratch checkout that git does not ignore as a new commit, the candidate
func (r *deployRepo) commit(t *testing.T) {
	t.Helper()
	r.git(t, "add", "-A")
	r.git(t, "commit", "-q", "--allow-empty", "-m", "fixture")
	r.head = r.git(t, "rev-parse", "HEAD")
	r.short = r.git(t, "rev-parse", "--short", "HEAD")
}

// the zrok2 packages a deployment installs
var zrok2Packages = []string{"zrok2", "zrok2-controller", "zrok2-frontend", "zrok2-metrics-bridge"}

// writePackages replaces the pre-built packages with goreleaser snapshots of the given commit, as the fake goreleaser
// builds them
func (r *deployRepo) writePackages(t *testing.T, commit string) {
	t.Helper()
	if err := os.RemoveAll(r.pkgs); err != nil {
		t.Fatal(err)
	}
	for _, p := range zrok2Packages {
		writeFile(t, filepath.Join(r.pkgs, p+"_0.0.0~SNAPSHOT-"+commit+"-1_amd64.deb"), "identity=v0.0.0 ["+commit+"]\n", 0o644)
	}
}

type composeModelBuild struct {
	Context    string `dd:"context"`
	Dockerfile string `dd:"dockerfile"`
}

type composeModelService struct {
	Image      string             `dd:"image"`
	PullPolicy string             `dd:"pull_policy"`
	Build      *composeModelBuild `dd:"build"`
	Profiles   []string           `dd:"profiles"`
}

type composeModelFile struct {
	Services map[string]any `dd:"services"`
}

// loadComposeFile reads a compose file's services, as compose would see them in that file alone
func loadComposeFile(t *testing.T, path string) map[string]composeModelService {
	t.Helper()
	cf, err := dd.NewFromYAML[composeModelFile](path)
	if err != nil {
		t.Fatalf("'%s': %s", oneLine(path), oneLine(err.Error()))
	}
	services := map[string]composeModelService{}
	for name, v := range cf.Services {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("'%s' service '%s' is not a mapping", oneLine(path), name)
		}
		svc, err := dd.New[composeModelService](m)
		if err != nil {
			t.Fatalf("'%s' service '%s': %s", oneLine(path), name, oneLine(err.Error()))
		}
		services[name] = *svc
	}
	return services
}

// writeComposeModel gives the fake docker what each compose file of the instance says of each service: its image,
// pull policy, build and profiles, one '<file>\t<service>\t<key>\t<value>' line each, which it merges in the order a
// command names the files
func (r *deployRepo) writeComposeModel(t *testing.T, instance string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(instance, "compose*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, f := range files {
		services := loadComposeFile(t, f)
		names := make([]string, 0, len(services))
		for name := range services {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			svc := services[name]
			add := func(key, value string) {
				if strings.ContainsAny(value, "\t\n") {
					t.Fatalf("'%s' service '%s' %s is not a value this test models", filepath.Base(f), name, key)
				}
				lines = append(lines, strings.Join([]string{filepath.Base(f), name, key, value}, "\t"))
			}
			add("present", "1")
			if svc.Image != "" {
				add("image", svc.Image)
			}
			if svc.PullPolicy != "" {
				add("pull_policy", svc.PullPolicy)
			}
			if svc.Build != nil {
				add("build_context", svc.Build.Context)
				add("build_dockerfile", svc.Build.Dockerfile)
			}
			if len(svc.Profiles) > 0 {
				add("profiles", strings.Join(svc.Profiles, ","))
			}
		}
	}
	writeFile(t, filepath.Join(r.state, "compose-model"), strings.Join(lines, "\n")+"\n", 0o644)
}

type composeService struct {
	Environment map[string]any `dd:"environment"`
	Command     []string       `dd:"command"`
}

type composeFile struct {
	Services struct {
		Canary *composeService `dd:"canary"`
	} `dd:"services"`
}

// writeCanary extracts the canary's command and declared environment from compose.canary.yml for the fake docker,
// undoing compose's '$$' escape. a single '$', which compose would interpolate itself, is not modeled.
func (r *deployRepo) writeCanary(t *testing.T, path string) {
	t.Helper()
	cf, err := dd.NewFromYAML[composeFile](path)
	if err != nil {
		t.Fatal(err)
	}
	canary := cf.Services.Canary
	if canary == nil || len(canary.Command) != 1 {
		t.Fatalf("compose.canary.yml has no single-command canary service")
	}
	command := canary.Command[0]
	if strings.Contains(strings.ReplaceAll(command, "$$", ""), "$") {
		t.Fatalf("the canary command has a compose interpolation this test does not model")
	}
	writeFile(t, filepath.Join(r.state, "canary.sh"), strings.ReplaceAll(command, "$$", "$"), 0o644)
	var lines []string
	for k, v := range canary.Environment {
		sv, ok := v.(string)
		if !ok || strings.ContainsAny(sv, "\"`\\\n") {
			t.Fatalf("canary environment '%s' is not a value this test models: '%s'", k, oneLine(fmt.Sprint(v)))
		}
		lines = append(lines, k+"="+sv)
	}
	sort.Strings(lines)
	writeFile(t, filepath.Join(r.state, "canary.env"), strings.Join(lines, "\n")+"\n", 0o644)
}

type deployOpts struct {
	runner bool              // run as on a GitHub runner
	fail   string            // FAKE_FAIL
	vars   map[string]string // further environment
	masked []string          // values earlier steps of the job registered
	sha    string            // github.sha in a job step, the checkout's commit unless given
}

type deployRun struct {
	status         int
	stdout, stderr string
	registered     []string // values this run registered for masking
}

// run executes a command in the scratch checkout with the fakes first on PATH, once they are verified, standard
// output and error in separate files, and checks what it printed (checkDeployOutput), what the fakes saw (nothing
// refused, and on a runner every credential registered before a fake consumed it), and that it left no temporary
// files behind.
func (r *deployRepo) run(t *testing.T, opts deployOpts, name string, args ...string) deployRun {
	t.Helper()
	out := t.TempDir()
	stdoutPath, stderrPath := filepath.Join(out, "stdout"), filepath.Join(out, "stderr")
	stdout, err := os.Create(stdoutPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	stderr, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	masked := filepath.Join(out, "masked")
	var maskLines strings.Builder
	for _, m := range opts.masked {
		maskLines.WriteString("::add-mask::" + m + "\n")
	}
	writeFile(t, masked, maskLines.String(), 0o644)
	_ = os.Remove(filepath.Join(r.state, "unregistered"))

	vars := map[string]string{
		"PATH":                strings.Join(append([]string{r.bin}, r.fakes.approved...), string(os.PathListSeparator)),
		"HOME":                r.home,
		"LANG":                "C.UTF-8",
		"TMPDIR":              r.tmp,
		"FAKE_STATE":          r.state,
		"FAKE_STDOUT":         stdoutPath,
		"FAKE_MASKED":         masked,
		"FAKE_ETC":            r.etc,
		"FAKE_FAIL":           opts.fail,
		"GITHUB_STEP_SUMMARY": r.summary,
	}
	if opts.runner {
		vars["GITHUB_ACTIONS"] = "true"
	}
	for k, v := range opts.vars {
		vars[k] = v
	}
	var env []string
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	status, finished, err := r.fakes.start(t, r.dir, env, 90*time.Second, stdout, stderr, name, args...)
	if err != nil {
		t.Fatalf("not running '%s', which could reach the host: %s", name, oneLine(err.Error()))
	}
	so, _ := os.ReadFile(stdoutPath)
	se, _ := os.ReadFile(stderrPath)
	res := deployRun{status: status, stdout: string(so), stderr: string(se)}
	command := oneLine(strings.Join(append([]string{name}, args...), " "))
	logOnFailure(t, fmt.Sprintf("'%s' exited with status %d; its standard output", command, status), res.stdout)
	logOnFailure(t, fmt.Sprintf("'%s'; its standard error", command), res.stderr)
	if !finished {
		t.Fatalf("'%s' did not finish in time", command)
	}
	res.registered = checkDeployOutput(t, res.stdout, res.stderr, opts.runner, opts.masked)
	if summary, err := os.ReadFile(r.summary); err == nil && strings.Contains(string(summary), secretMarker) {
		t.Errorf("the step summary shows a credential")
	}
	if refused, err := os.ReadFile(filepath.Join(r.state, "refused")); err == nil {
		t.Errorf("a fake refused commands the test does not model:\n%s", inert(string(refused)))
	}
	if unregistered, err := os.ReadFile(filepath.Join(r.state, "unregistered")); err == nil {
		t.Errorf("credentials reached a consumer before they were registered for masking:\n%s", inert(string(unregistered)))
	}
	if strings.Contains(res.stdout+res.stderr, "earlier instance") {
		t.Errorf("the output shows a journal line of an earlier instance")
	}
	if data, err := os.ReadFile(filepath.Join(r.home, ".config", "ziti", "ziti-cli.json")); err != nil || string(data) != userZitiConfig {
		t.Errorf("the user's ziti CLI configuration was changed or removed")
	}
	entries, err := os.ReadDir(r.tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "runner-temp" {
			t.Errorf("'%s' left '%s' in its temporary directory", name, oneLine(e.Name()))
		}
	}
	return res
}

// checkDeployOutput fails the test where a synthetic credential is printed. it reads both streams as a runner reads
// them, in the lines runnerLines splits. on standard output a mask command registers its value and is not shown, and
// a line still showing a credential after the masks registered so far is a credential printed before its
// registration, or never registered. independently of masking, no line other than a mask command may contain a
// credential at all, on either stream. a mask command on standard error, which the runner might show, or outside a
// runner, where it prints the value, fails the test, as does any other line a runner would act on. messages name the
// line by number and never show a credential. it returns the values registered.
func checkDeployOutput(t *testing.T, stdout, stderr string, runner bool, prior []string) []string {
	t.Helper()
	masks := slices.Clone(prior)
	var registered []string
	for i, line := range runnerLines(stdout) {
		if command := runnerCommand(line); command == "add-mask" && strings.HasPrefix(line, "::add-mask::") {
			if !runner {
				t.Errorf("standard output line %d registers a mask outside a runner, which prints the value", i+1)
			}
			v := strings.TrimPrefix(line, "::add-mask::")
			masks = append(masks, v)
			registered = append(registered, v)
			continue
		} else if command != "" {
			t.Errorf("standard output line %d acts as the workflow command '%s': '%s'", i+1, command, oneLine(line))
		}
		if !strings.Contains(line, secretMarker) {
			continue
		}
		shown := line
		for _, m := range masks {
			shown = strings.ReplaceAll(shown, m, "***")
		}
		if runner && strings.Contains(shown, secretMarker) {
			t.Errorf("the runner shows a credential on standard output line %d, printed before it was registered or never registered", i+1)
		} else {
			t.Errorf("standard output line %d prints a credential, which only the runner's masking would hide", i+1)
		}
	}
	for i, line := range runnerLines(stderr) {
		if command := runnerCommand(line); command == "add-mask" {
			t.Errorf("standard error line %d registers a mask", i+1)
		} else if command != "" {
			t.Errorf("standard error line %d acts as the workflow command '%s': '%s'", i+1, command, oneLine(line))
		}
		if strings.Contains(line, secretMarker) {
			t.Errorf("standard error line %d prints a credential", i+1)
		}
	}
	return registered
}

// consumed returns, by consumer, the digests of the credentials the fakes received
func (r *deployRepo) consumed(t *testing.T) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	data, err := os.ReadFile(filepath.Join(r.state, "consumed"))
	if err != nil {
		return got
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			got[k] = append(got[k], v)
		}
	}
	return got
}

// wantConsumed checks that each consumer received its credential every time it was called
func (r *deployRepo) wantConsumed(t *testing.T, want map[string]string) {
	t.Helper()
	got := r.consumed(t)
	for label, value := range want {
		if len(got[label]) == 0 {
			t.Errorf("'%s' never received its credential", label)
		}
		for _, d := range got[label] {
			if d != digest(value) {
				t.Errorf("'%s' received a different credential than the script generated", label)
			}
		}
	}
}

func (r *deployRepo) calls(t *testing.T) string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(r.state, "calls"))
	return string(data)
}

func wantRegistered(t *testing.T, res deployRun, values ...string) {
	t.Helper()
	for _, v := range values {
		if !slices.Contains(res.registered, v) {
			t.Errorf("'%s' was not registered for masking", oneLine(v))
		}
	}
}

type deployCase struct {
	name    string
	args    []string
	argsFor func(r *deployRepo) []string // further arguments, which depend on the scratch checkout
	fail    string
	vars    map[string]string
	runner  bool
	pass    bool
	before  func(t *testing.T, r *deployRepo) // runs the script beforehand, as a kept instance
	wants   []string                          // in either output stream
	rejects []string                          // in neither output stream
	check   func(t *testing.T, r *deployRepo, res deployRun)
}

func runDeployCases(t *testing.T, script string, cases []deployCase) {
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newDeployRepo(t)
			if c.before != nil {
				c.before(t, r)
			}
			args := append([]string{script}, c.args...)
			if c.argsFor != nil {
				args = append(args, c.argsFor(r)...)
			}
			res := r.run(t, deployOpts{runner: c.runner, fail: c.fail, vars: c.vars}, "bash", args...)
			if (res.status == 0) != c.pass {
				t.Fatalf("status %d, want pass=%v", res.status, c.pass)
			}
			assertContains(t, res.stdout+res.stderr, c.wants...)
			for _, reject := range c.rejects {
				if strings.Contains(res.stdout+res.stderr, reject) {
					t.Errorf("output has '%s'", oneLine(reject))
				}
			}
			if c.check != nil {
				c.check(t, r, res)
			}
		})
	}
}

const dockerScript = "docker/compose/zrok2-instance/dangerous.docker.test.bash"

// the generated .env holds the admin token the python steps read, and every service and the canary received the
// values the script generated, the InfluxDB password included
func dockerDelivered(t *testing.T, r *deployRepo) {
	t.Helper()
	env, err := os.ReadFile(filepath.Join(r.dir, "docker", "compose", "zrok2-instance", ".env"))
	if err != nil {
		t.Fatal(err)
	}
	assertContains(t, string(env), "\nZROK2_ADMIN_TOKEN="+generated(1)+"\n", "\nZITI_PWD="+generated(2)+"\n",
		"\nZROK2_DB_PASSWORD="+generated(3)+"\n", "\nZROK2_INFLUX_TOKEN="+generated(4)+"\n",
		"\nZROK2_INFLUX_PASSWORD="+generated(5)+"\n")
	r.wantConsumed(t, map[string]string{
		"compose-up:ZROK2_ADMIN_TOKEN":     generated(1),
		"compose-up:ZITI_PWD":              generated(2),
		"compose-up:ZROK2_DB_PASSWORD":     generated(3),
		"compose-up:ZROK2_INFLUX_TOKEN":    generated(4),
		"compose-up:ZROK2_INFLUX_PASSWORD": generated(5),
		"create-account:admin-token":       generated(1),
		"enable":                           accountToken(1),
		"influx-query":                     generated(4),
	})
}

const dockerDown = "docker compose --profile metrics --profile canary down -v --remove-orphans"

func dockerPassed(teardowns int) func(t *testing.T, r *deployRepo, res deployRun) {
	return func(t *testing.T, r *deployRepo, res deployRun) {
		dockerDelivered(t, r)
		dockerProvenance(t, r, res)
		if n := strings.Count(r.calls(t), dockerDown); n != teardowns {
			t.Errorf("the stack was torn down %d times, want %d", n, teardowns)
		}
		// the canary's container, kept until its image is read, goes with a torn-down stack and stays with a kept one
		_, err := os.Stat(filepath.Join(r.state, "containers", "zrok2-instance-canary-candidate"))
		if kept := teardowns < 2; kept != (err == nil) {
			t.Errorf("the canary's container remains: %t, want %t", err == nil, kept)
		}
		// a run's own tear down is verified, as --only-clean's is
		if teardowns == 2 {
			dockerTornDown(t, r, res)
		}
	}
}

// the services that run the zrok2 image, the one-shot zrok2-init and the canary among them, and the others
var (
	zrok2Services      = []string{"zrok2-init", "zrok2-controller", "zrok2-frontend", "zrok2-metrics-bridge", "canary"}
	thirdPartyServices = []string{"ziti-controller", "ziti-router-init", "ziti-router", "postgresql", "rabbitmq", "influxdb"}
)

// fakeState reads a file the fakes keep, empty when there is none
func (r *deployRepo) fakeState(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.state, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func (r *deployRepo) summaryText(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(r.summary)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// builtContexts returns the files of each build context the fake docker saw, in order
func (r *deployRepo) builtContexts(t *testing.T) [][]string {
	t.Helper()
	var contexts [][]string
	for n := 1; ; n++ {
		data, err := os.ReadFile(filepath.Join(r.state, fmt.Sprintf("build-context-%d", n)))
		if os.IsNotExist(err) {
			return contexts
		} else if err != nil {
			t.Fatal(err)
		}
		contexts = append(contexts, strings.Fields(string(data)))
	}
}

// local files a build must never receive: the instance's .env, which holds its credentials, local build products, one
// of which would replace the UI the image builds, and a file no .gitignore names, which a docker run accepts because
// its build reads the commit alone
var localOnly = []string{"docker/compose/zrok2-instance/.env", "ui/dist/index.html", "agent/agentUi/dist/index.html",
	"sdk/python/.venv/bin/python", "ui/node_modules/vite/package.json", "local-notes.txt"}

func writeLocalFiles(t *testing.T, r *deployRepo) {
	t.Helper()
	for _, f := range localOnly {
		writeFile(t, filepath.Join(r.dir, f), "local "+secretMarker+"-local-file\n", 0o600)
	}
}

// dockerProvenance checks the evidence a passing docker run gives: the candidate built once, from the commit's files
// alone; the controller reporting the candidate; every zrok2 container, the one-shot ones included, on the candidate
// image; every other container recorded with its image and digests; nothing zrok2 pulled; all of it in the summary
func dockerProvenance(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	out := res.stdout + res.stderr
	assertContains(t, out, "candidate revision '"+r.head+"'", "candidate image 'sha256:",
		"the running controller reports 'v2.0.0-ci ["+r.short+"]', the candidate",
		"every zrok2 container ran the candidate image 'sha256:")
	for _, svc := range zrok2Services {
		assertContains(t, out, "("+svc+", ")
	}
	for _, svc := range thirdPartyServices {
		assertContains(t, out, "("+svc+", ")
	}
	if pulled := r.fakeState(t, "pulled"); strings.Contains(pulled, "zrok2") {
		t.Errorf("a zrok2 image was pulled:\n%s", inert(pulled))
	}
	contexts := r.builtContexts(t)
	if len(contexts) != 1 {
		t.Fatalf("%d builds, want the candidate built once", len(contexts))
	}
	tracked := strings.Fields(r.git(t, "ls-files"))
	if !slices.Equal(contexts[0], tracked) {
		t.Errorf("the build context is not the candidate commit's files:\n%s\nwant:\n%s",
			inert(strings.Join(contexts[0], "\n")), inert(strings.Join(tracked, "\n")))
	}
	summary := r.summaryText(t)
	assertContains(t, summary, "- candidate revision: `"+r.head+"`", "- candidate image: `localhost/zrok2-candidate:"+r.head+"`",
		"- the running controller: `v2.0.0-ci ["+r.short+"]`", "| `zrok2-instance-canary-candidate` | canary | exited (0) |",
		"| `zrok2-instance-zrok2-init-1` | zrok2-init | exited (0) |", "| postgresql | running | `postgres:16-alpine` | `sha256:",
		"postgres@sha256:")
	if strings.Contains(summary, "not established") {
		t.Errorf("the summary says the provenance was not established")
	}
}

// diagnostics show selected service status and redacted, prefixed log lines
var dockerDiagnostics = []string{"compose service status:", "    | zrok2-init state=exited", "container logs (last 100 lines each):",
	"    | zrok2-init-1  | leak: credential [redacted] in a log line", "    | zrok2-init-1  | [redacted]",
	"    | zrok2-init-1  | enrolling with [redacted]", "    | zrok2-init-1  | " + workflowCommand}

// without every credential the logs may carry, diagnostics show the service status alone
var (
	dockerWithheld        = []string{"compose service status:", "    | zrok2-init state=exited", "health probes and container logs withheld"}
	dockerWithheldRejects = []string{"container logs (last 100 lines each):", "zrok2-init-1  |", "container health details:"}
)

// keptDocker runs the docker script beforehand with --keep, failing at fail if it is given
func keptDocker(fail string) func(t *testing.T, r *deployRepo) {
	return func(t *testing.T, r *deployRepo) {
		t.Helper()
		if res := r.run(t, deployOpts{fail: fail}, "bash", dockerScript, "--keep"); (res.status == 0) != (fail == "") {
			t.Fatalf("the kept run exited with status %d", res.status)
		}
	}
}

// editEnv rewrites the kept instance's .env
func editEnv(t *testing.T, r *deployRepo, edit func(string) string) {
	t.Helper()
	path := filepath.Join(r.dir, "docker", "compose", "zrok2-instance", ".env")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, edit(string(data)), 0o644)
}

// the docker compose deployment script: no generated credential, nor the canary's account token, nor anything the
// services log, is printed; everything the commands it runs print is prefixed; on a runner each credential is
// registered before its first use; the stack and the python steps still receive them; logs are shown only when
// every credential in them is known; and failures still fail
func TestDockerDeploymentScript(t *testing.T) {
	requireTools(t, "bash", "sha256sum", "sed", "grep", "sort")
	keep := keptDocker("")
	runDeployCases(t, dockerScript, []deployCase{
		{name: "run passes", pass: true, wants: []string{"dangerous.docker.test: PASSED (the candidate is the checkout's HEAD '",
			"WARN:", "no --expected-revision was given, so it is the checkout's HEAD", "the admin token is in",
			"    | " + workflowCommand, "    | enabling with account token [redacted]"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				dockerPassed(2)(t, r, res)
				if len(res.registered) > 0 {
					t.Errorf("registered masks outside a runner")
				}
			}},
		// local files beside the checkout's own, the instance's .env with credentials among them, reach no build
		{name: "run passes with local files in the checkout", pass: true, before: writeLocalFiles,
			argsFor: expectedRevision, rejects: []string{"not checked against an expected revision"}, check: dockerPassed(2)},
		{name: "run passes with the expected revision on a runner", runner: true, pass: true, argsFor: expectedRevision,
			wants:   []string{"candidate revision '", "', the expected one"},
			rejects: []string{"not checked against an expected revision", "WARN:"}, check: dockerPassed(2)},
		{name: "run passes on a runner", runner: true, pass: true, wants: []string{"    | enabling with account token [redacted]"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				dockerPassed(2)(t, r, res)
				wantRegistered(t, res, generated(1), generated(2), generated(3), generated(4), generated(5), accountToken(1))
			}},
		{name: "kept stack keeps its .env", args: []string{"--keep"}, pass: true, wants: []string{"keeping stack (--keep)"},
			check: dockerPassed(1)},
		{name: "only clean", args: []string{"--only-clean"}, pass: true, wants: []string{"clean complete"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				if strings.Contains(r.calls(t), "compose -f") || strings.Count(r.calls(t), dockerDown) != 1 {
					t.Errorf("--only-clean did more than tear down:\n%s", inert(r.calls(t)))
				}
			}},
		{name: "stack fails to start", fail: "compose-up",
			wants: append([]string{"FAILED at line", "dangerous.docker.test: FAILED"}, dockerDiagnostics...),
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				if strings.Count(r.calls(t), dockerDown) != 2 {
					t.Errorf("a failed run did not tear down")
				}
			}},
		{name: "stack fails to start on a runner", fail: "compose-up", runner: true, wants: dockerDiagnostics,
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				wantRegistered(t, res, generated(1), generated(2), generated(3), generated(4), generated(5))
			}},
		{name: "ziti agent never answers", fail: "agent-stats", runner: true,
			wants: append([]string{"retry (30/30)", "command failed after 30 attempts"}, dockerDiagnostics...)},
		// the services' logs carry the canary's account token, which the canary handed over to the script
		{name: "canary fails", fail: "canary", wants: append([]string{"    | looper #0: 3 errors", "dangerous.docker.test: FAILED",
			"a function called on this line failed (exit 1)", "    | enabling with account token [redacted]"}, dockerDiagnostics...)},
		{name: "canary fails on a runner", fail: "canary", runner: true, wants: dockerDiagnostics,
			check: func(t *testing.T, r *deployRepo, res deployRun) { wantRegistered(t, res, accountToken(1)) }},
		{name: "named share unreachable", fail: "named-share", runner: true, wants: []string{"    | FAIL: named share"}},
		{name: "canary enable fails", fail: "enable", wants: []string{"    | the zrok service returned an error"}},
		{name: "no metrics", fail: "metrics", runner: true,
			wants: []string{"metrics pipeline: no data in InfluxDB", "    | leak: credential [redacted] in a log line", "    | " + workflowCommand}},
		// a separate invocation knows the .env's credentials, which redact the status it shows, but not the canary's
		// account token in the services' logs, so it shows the status alone
		{name: "diagnostics of a kept stack", args: []string{"--diagnostics"}, pass: true, before: keep,
			wants: dockerWithheld, rejects: dockerWithheldRejects},
		{name: "diagnostics of a kept stack on a runner", args: []string{"--diagnostics"}, runner: true, pass: true, before: keep,
			wants: dockerWithheld, rejects: dockerWithheldRejects, check: func(t *testing.T, r *deployRepo, res deployRun) {
				wantRegistered(t, res, generated(1), generated(2), generated(3), generated(4), generated(5))
			}},
		{name: "diagnostics of a failed stack", args: []string{"--diagnostics"}, pass: true, before: keptDocker("compose-up"),
			wants: dockerWithheld, rejects: dockerWithheldRejects},
		{name: "diagnostics after the canary failed", args: []string{"--diagnostics"}, pass: true, before: keptDocker("canary"),
			wants: dockerWithheld, rejects: dockerWithheldRejects},
		{name: "diagnostics after the canary failed on a runner", args: []string{"--diagnostics"}, runner: true, pass: true,
			before: keptDocker("canary"), wants: dockerWithheld, rejects: dockerWithheldRejects},
		// the .env no longer names the InfluxDB token, which the status may then show unredacted
		{name: "diagnostics with an incomplete .env", args: []string{"--diagnostics"}, pass: true,
			before: func(t *testing.T, r *deployRepo) {
				keep(t, r)
				editEnv(t, r, func(env string) string {
					return strings.Replace(env, "\nZROK2_INFLUX_TOKEN="+generated(4)+"\n", "\n", 1)
				})
			},
			wants: dockerWithheld, rejects: dockerWithheldRejects},
		{name: "diagnostics with an incomplete .env on a runner", args: []string{"--diagnostics"}, runner: true, pass: true,
			before: func(t *testing.T, r *deployRepo) {
				keep(t, r)
				editEnv(t, r, func(env string) string {
					return strings.Replace(env, "\nZROK2_INFLUX_TOKEN="+generated(4)+"\n", "\n", 1)
				})
			},
			wants: dockerWithheld, rejects: dockerWithheldRejects},
		{name: "diagnostics of a stack whose .env is gone", args: []string{"--diagnostics"}, runner: true, pass: true,
			before: func(t *testing.T, r *deployRepo) {
				keep(t, r)
				if err := os.Remove(filepath.Join(r.dir, "docker", "compose", "zrok2-instance", ".env")); err != nil {
					t.Fatal(err)
				}
			},
			wants: dockerWithheld, rejects: dockerWithheldRejects},
		{name: "diagnostics without an instance", args: []string{"--diagnostics"}, pass: true,
			wants: dockerWithheld, rejects: dockerWithheldRejects},
	})
}

// expectedRevision passes the checkout's commit as the expected revision, as the workflow passes github.sha
func expectedRevision(r *deployRepo) []string { return []string{"--expected-revision", r.head} }

// another commit than the checkout's
const otherRevision = "0123456789abcdef0123456789abcdef01234567"

// a run that fails before it changes anything: no tear down, no build, no package and no service touched
func nothingChanged(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	if calls := r.calls(t); calls != "" {
		t.Errorf("a run that could not identify its candidate changed the host:\n%s", inert(calls))
	}
}

// a run whose provenance failed: it failed, says why, and the summary says so; diagnostics followed
func provenanceFailed(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	assertContains(t, r.summaryText(t), "**Provenance not established.**")
}

// the docker script's provenance: one candidate image, built from the commit under test, which every zrok2 container
// ran, the short-lived ones included, and the controller reports; a published image, a stale one, a missing build or
// missing evidence fails the run rather than passing unseen
func TestDockerDeploymentProvenance(t *testing.T) {
	requireTools(t, "bash", "git", "tar", "sha256sum", "sed", "grep", "sort")
	published := "docker.io/openziti/zrok2:latest"
	runDeployCases(t, dockerScript, []deployCase{
		{name: "an unexpected revision fails before anything changes", args: []string{"--expected-revision", otherRevision},
			wants: []string{"the checkout holds '", "not the expected revision '" + otherRevision + "'",
				"the candidate could not be identified; nothing was changed"},
			check: nothingChanged},
		{name: "an abbreviated expected revision is refused", argsFor: func(r *deployRepo) []string {
			return []string{"--expected-revision", r.short}
		}, wants: []string{"is not a full commit hash"}, check: nothingChanged},
		{name: "a changed tracked file fails before anything changes", runner: true,
			before: func(t *testing.T, r *deployRepo) {
				writeFile(t, filepath.Join(r.dir, "docker", "compose", "zrok2-instance", "compose.yml"), "changed\n", 0o644)
			},
			wants: []string{"the checkout differs from its commit", "    |  M docker/compose/zrok2-instance/compose.yml"},
			check: nothingChanged},
		{name: "a failed candidate build fails the run", fail: "build", runner: true,
			wants: []string{"    | ERROR: failed to solve", "FAILED at line", "dangerous.docker.test: FAILED"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				if strings.Contains(r.calls(t), " up ") || r.fakeState(t, "pulled") != "" {
					t.Errorf("the stack started, or pulled, without a candidate:\n%s", inert(r.calls(t)))
				}
			}},
		{name: "a build that leaves no image fails the run", fail: "build-untagged",
			wants: []string{"does not exist after its build", "dangerous.docker.test: FAILED"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				if strings.Contains(r.calls(t), " up ") {
					t.Errorf("the stack started without a candidate")
				}
			}},
		{name: "a candidate image without an ID fails the run", fail: "no-image-id",
			wants: []string{"the candidate image 'localhost/zrok2-candidate:", "' has no image ID", "dangerous.docker.test: FAILED"}},
		{name: "a build without the revision label fails the run", fail: "no-revision-label",
			wants: []string{"carries the revision '', not the candidate"}},
		// the image is gone when the stack starts: compose.candidate.yml forbids the pull that would have run a published
		// image in its place
		{name: "a candidate missing when the stack starts is not replaced by a pull", fail: "untag-before-up", runner: true,
			wants: []string{"    | Error response from daemon: No such image: localhost/zrok2-candidate:", "FAILED at line"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				if pulled := r.fakeState(t, "pulled"); strings.Contains(pulled, "zrok2") {
					t.Errorf("a zrok2 image was pulled:\n%s", inert(pulled))
				}
			}},
		{name: "a published metrics bridge fails the run", runner: true,
			vars: map[string]string{"FAKE_CONTAINER_IMAGE": "zrok2-metrics-bridge=" + published},
			wants: []string{"'zrok2-instance-zrok2-metrics-bridge-1' (zrok2-metrics-bridge, running) ran the image 'sha256:",
				"('" + published + "'), not the candidate", "dangerous.docker.test: FAILED"},
			rejects: []string{"every zrok2 container ran the candidate image"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				provenanceFailed(t, r, res)
				// every other container is still shown, the canary's included
				assertContains(t, res.stdout+res.stderr, "'zrok2-instance-zrok2-controller-1' (zrok2-controller, running) ran the candidate image",
					"'zrok2-instance-canary-candidate' (canary, exited (0)) ran the candidate image")
			}},
		{name: "a frontend on an earlier image of the same name fails the run",
			vars: map[string]string{"FAKE_STALE": "zrok2-frontend"},
			wants: []string{"'zrok2-instance-zrok2-frontend-1' (zrok2-frontend, running) ran the image 'sha256:",
				"('localhost/zrok2-candidate:"}, check: provenanceFailed},
		{name: "a canary on another image fails the run", vars: map[string]string{"FAKE_CONTAINER_IMAGE": "canary=" + published},
			wants: []string{"'zrok2-instance-canary-candidate' (canary, exited (0)) ran the image 'sha256:"}, check: provenanceFailed},
		{name: "a canary whose container is gone fails the run", vars: map[string]string{"FAKE_RUN_RM": "1"},
			wants: []string{"could not read which image the container 'zrok2-instance-canary-candidate' ran",
				"no container of 'canary' was found"}, check: provenanceFailed},
		{name: "a missing zrok2-init container fails the run", vars: map[string]string{"FAKE_NO_CONTAINER": "zrok2-init"},
			wants: []string{"no container of 'zrok2-init' was found"}, check: provenanceFailed},
		{name: "a zrok2 image in another service fails the run", vars: map[string]string{"FAKE_CONTAINER_IMAGE": "postgresql=" + published},
			wants: []string{"(postgresql, running) ran a zrok2 image, '" + published + "'"}, check: provenanceFailed},
		{name: "a controller reporting a developer build fails the run", runner: true,
			vars:  map[string]string{"FAKE_CONTROLLER_VERSION": "v2.0.x [developer build]"},
			wants: []string{"the running controller reports 'v2.0.x [developer build]', which names no commit"}},
		{name: "a controller reporting another commit fails the run",
			vars:  map[string]string{"FAKE_CONTROLLER_VERSION": "v0.0.0 [0123456]"},
			wants: []string{"the running controller reports 'v0.0.0 [0123456]', built from '0123456', not the candidate"}},
		// the right image is not enough: a service must be running, and a one-shot container must have succeeded
		{name: "a stopped frontend fails the run", vars: map[string]string{"FAKE_CONTAINER_STATE": "zrok2-frontend=exited:1"},
			wants: []string{"'zrok2-instance-zrok2-frontend-1' (zrok2-frontend, exited (1)) ran the candidate image",
				"'zrok2-instance-zrok2-frontend-1' (zrok2-frontend) is 'exited (1)', not running"}, check: provenanceFailed},
		{name: "a restarting metrics bridge fails the run", runner: true,
			vars:  map[string]string{"FAKE_CONTAINER_STATE": "zrok2-metrics-bridge=restarting:0"},
			wants: []string{"(zrok2-metrics-bridge) is 'restarting', not running"}, check: provenanceFailed},
		{name: "a failed zrok2-init fails the run", vars: map[string]string{"FAKE_CONTAINER_STATE": "zrok2-init=exited:1"},
			wants: []string{"'zrok2-instance-zrok2-init-1' (zrok2-init) is 'exited (1)', not exited with status 0"}, check: provenanceFailed},
		{name: "a canary that exited with an error fails the run", vars: map[string]string{"FAKE_CONTAINER_STATE": "canary=exited:2"},
			wants: []string{"'zrok2-instance-canary-candidate' (canary) is 'exited (2)', not exited with status 0"}, check: provenanceFailed},
		{name: "a canary still running fails the run", vars: map[string]string{"FAKE_CONTAINER_STATE": "canary=running:0"},
			wants: []string{"'zrok2-instance-canary-candidate' (canary) is 'running', not exited with status 0"}, check: provenanceFailed},
		// another project's container that holds the canary's name is never removed: the canary cannot run, and the
		// run fails, leaving it as it was
		{name: "a foreign container with the canary's name is left alone", vars: map[string]string{"FAKE_FOREIGN_CANARY": "1"},
			wants: []string{"leaving the container 'zrok2-instance-canary-candidate' alone: it is not this instance's canary",
				"    | Error response from daemon: Conflict. The container name \"/zrok2-instance-canary-candidate\" is already in use",
				"dangerous.docker.test: FAILED"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				assertContains(t, r.fakeState(t, "containers/zrok2-instance-canary-candidate"), "project=elsewhere\n", "service=web\n")
			}},
		// what the controller reports is shown without acting as a workflow command
		{name: "a hostile controller version is shown inert", runner: true,
			vars:  map[string]string{"FAKE_CONTROLLER_VERSION": "v0.0.0 [abc]\r::error::SYNTHCOMMAND ##[warning]SYNTHCOMMAND"},
			wants: []string{"    | ::error::SYNTHCOMMAND ##[\\warning]SYNTHCOMMAND"}},
	})
}

const linuxScript = "nfpm/dangerous.linux.test.bash"

// what the linux script generates, in order: the Ziti password, the admin token, the database password and the
// InfluxDB token and password it passes to the bootstrap, and then the test account's password
var linuxSecrets = []string{generated(1), generated(2), generated(3), generated(4), generated(5), fakeEnrollJWT}

const linuxTestPassword = 6 // generated(linuxTestPassword) is the test account's password

func linuxDelivered(canary int) func(t *testing.T, r *deployRepo) {
	return func(t *testing.T, r *deployRepo) {
		t.Helper()
		r.wantConsumed(t, map[string]string{
			"ziti-controller-bootstrap":  generated(1),
			"ziti-login":                 generated(1),
			"router-bootstrap":           fakeEnrollJWT,
			"bootstrap:admin-token":      generated(2),
			"bootstrap:ziti-password":    generated(1),
			"bootstrap:db-password":      generated(3),
			"bootstrap:influx-token":     generated(4),
			"bootstrap:influx-password":  generated(5),
			"create-account:admin-token": generated(2),
			"enable":                     accountToken(canary),
			"influx-query":               generated(4),
		})
		ctrl, err := os.ReadFile(filepath.Join(r.etc, "ctrl.yml"))
		if err != nil {
			t.Fatal(err)
		}
		assertContains(t, string(ctrl), "    - "+generated(2)+"\n")
	}
}

const linuxPurge = "sudo rm -rf /var/lib/ziti-controller"

// linuxProvenance checks the evidence a passing linux run gives: every zrok2 package the candidate's snapshot, the
// installed binary the package's, every zrok2 service running it, and the binary and the controller reporting the
// candidate, all of it in the summary
func linuxProvenance(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	out := res.stdout + res.stderr
	version := "0.0.0~SNAPSHOT-" + r.short + "-1"
	assertContains(t, out, "candidate revision '"+r.head+"'", "the installed zrok2 files match the package's",
		"the installed zrok2 binary reports 'v0.0.0 ["+r.short+"]', the candidate",
		"the running controller reports 'v0.0.0 ["+r.short+"]', the candidate",
		"every zrok2 package and service is the candidate '"+r.head+"'")
	summary := r.summaryText(t)
	for _, p := range zrok2Packages {
		assertContains(t, out, "package '"+p+"' is at '"+version+"'")
		assertContains(t, summary, "- package `"+p+"`: `"+version+"`")
	}
	for _, u := range []string{"zrok2-controller.service", "zrok2-frontend.service", "zrok2-metrics-bridge.service"} {
		assertContains(t, out, "'"+u+"' (pid ")
		assertContains(t, summary, "- `"+u+"` runs `"+filepath.Join(r.bin, "zrok2")+"`, SHA-256 `")
	}
	assertContains(t, summary, "- candidate revision: `"+r.head+"`", "- the running controller: `v0.0.0 ["+r.short+"]`",
		"- package `openziti-controller`: `2.0.0`")
	// before anything changed, the package files were the candidate's; once installed, the binary is the one in its
	// package, by SHA-256
	deb := "zrok2_" + version + "_amd64.deb"
	for _, p := range zrok2Packages {
		assertContains(t, out, "'"+p+"_"+version+"_amd64.deb' is '"+p+"' at '"+version+"', the candidate's")
	}
	assertContains(t, out, "' is the zrok2 in '"+deb+"', SHA-256 '")
	assertContains(t, summary, "- installed `"+filepath.Join(r.bin, "zrok2")+"` is the zrok2 in `"+deb+"`, SHA-256 `")
	if strings.Contains(out, "not checked against") || strings.Contains(out, "WARN:") {
		t.Errorf("a run against an expected revision says something was not checked")
	}
}

func linuxPassed(purges int) func(t *testing.T, r *deployRepo, res deployRun) {
	return func(t *testing.T, r *deployRepo, res deployRun) {
		linuxDelivered(2)(t, r)
		linuxProvenance(t, r, res)
		r.wantConsumed(t, map[string]string{"create-account:test-password": generated(linuxTestPassword)})
		if n := strings.Count(r.calls(t), linuxPurge); n != purges {
			t.Errorf("the instance was purged %d times, want %d", n, purges)
		}
		// a run's own tear down is verified, as --only-clean's is
		if purges == 2 {
			linuxTornDown(t, r, res)
		}
	}
}

// failure diagnostics: each unit's state and journal, redacted and prefixed
var linuxDiagnostics = []string{"--- journal: zrok2-controller", "    | ActiveState=failed",
	"    | leak: credential [redacted] in a log line", "    | [redacted]", "    | enrolling with [redacted]", "    | " + workflowCommand}

// without every credential the journals may carry, diagnostics show each unit's state alone
var (
	linuxWithheld        = []string{"journals withheld", "--- journal: zrok2-controller", "    | ActiveState=failed", "--- journal: postgresql"}
	linuxWithheldRejects = []string{"unit started", "leak: credential"}
)

// keptLinux runs the linux script beforehand with --keep, failing at fail if it is given
func keptLinux(fail string) func(t *testing.T, r *deployRepo) {
	return func(t *testing.T, r *deployRepo) {
		t.Helper()
		args := []string{linuxScript, "--keep", "--ziti-version", "2.0.0", "--pkg-dir", "../pkgs"}
		if res := r.run(t, deployOpts{fail: fail}, "bash", args...); (res.status == 0) != (fail == "") {
			t.Fatalf("the kept run exited with status %d", res.status)
		}
	}
}

// the linux package deployment script: no credential it generates, reads back from the bootstrap's configuration or
// receives from the controller is printed, including by the commands it runs and in every diagnostic; everything
// those commands print is prefixed; on a runner each credential is registered before its first use; the bootstrap,
// services and the go step still receive them; journals are shown only when every credential in them is known; and
// failures still fail
func TestLinuxDeploymentScript(t *testing.T) {
	requireTools(t, "bash", "sha256sum", "sed", "grep", "awk", "jq", "sort")
	pkg := []string{"--ziti-version", "2.0.0", "--pkg-dir", "../pkgs"}
	runDeployCases(t, linuxScript, []deployCase{
		{name: "run passes", args: pkg, argsFor: expectedRevision, pass: true,
			wants: []string{"dangerous.linux.test: PASSED", "test account created: test@example.com", "canary account created",
				"zrok2 bootstrap completed", "    | [INFO] === Bootstrap Complete ===", "    | leak: credential [redacted] in a log line",
				"    | share ready", "    | " + workflowCommand, "    | enabling with account token [redacted]"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				linuxPassed(2)(t, r, res)
				if len(res.registered) > 0 {
					t.Errorf("registered masks outside a runner")
				}
			}},
		{name: "run passes on a runner", args: pkg, argsFor: expectedRevision, runner: true, pass: true, check: func(t *testing.T, r *deployRepo, res deployRun) {
			linuxPassed(2)(t, r, res)
			wantRegistered(t, res, append(linuxSecrets, generated(linuxTestPassword), accountToken(1), accountToken(2))...)
		}},
		{name: "kept instance keeps its configuration", args: append([]string{"--keep"}, pkg...), argsFor: expectedRevision, pass: true,
			wants: []string{"keeping test instance (--keep)"}, check: linuxPassed(1)},
		{name: "only clean", args: []string{"--only-clean"}, pass: true, wants: []string{"cleanup complete"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				if strings.Count(r.calls(t), linuxPurge) != 1 || strings.Contains(r.calls(t), "ziti ") {
					t.Errorf("--only-clean did more than clean up:\n%s", inert(r.calls(t)))
				}
			}},
		{name: "ziti login retried", args: pkg, runner: true, pass: true, vars: map[string]string{"FAKE_ZITI_LOGIN_FAILURES": "2"},
			wants: []string{"retry (2/10): redacted ziti_login", "authentication with password [redacted] failed"},
			check: func(t *testing.T, r *deployRepo, res deployRun) { linuxDelivered(2)(t, r) }},
		{name: "ziti login never succeeds", args: pkg, runner: true, vars: map[string]string{"FAKE_ZITI_LOGIN_FAILURES": "99"},
			wants: append([]string{"command failed after 10 attempts: redacted ziti_login", "FAILED at line"}, linuxDiagnostics[:2]...)},
		{name: "ziti controller bootstrap fails", args: pkg, fail: "ziti-bootstrap",
			wants: []string{"    | ERROR: database init failed", "FAILED at line", "dangerous.linux.test: FAILED"}},
		{name: "router does not start", args: pkg, fail: "start-ziti-router.service", runner: true,
			wants: []string{"ziti-router.service failed to start", "--- journal: ziti-router.service"}},
		{name: "zrok2 bootstrap fails before writing its configuration", args: pkg, fail: "bootstrap-before-config",
			wants: append([]string{"zrok2-bootstrap.bash exited with status 1", "    | [ERROR] influx setup failed"}, linuxDiagnostics...)},
		{name: "zrok2 bootstrap fails before writing its configuration on a runner", args: pkg, fail: "bootstrap-before-config",
			runner: true, wants: linuxDiagnostics,
			check: func(t *testing.T, r *deployRepo, res deployRun) { wantRegistered(t, res, linuxSecrets[:5]...) }},
		{name: "zrok2 bootstrap fails with a partial configuration", args: pkg, fail: "bootstrap-partial-config",
			wants: append([]string{"    | [ERROR] writing the controller configuration failed"}, linuxDiagnostics...)},
		{name: "zrok2 bootstrap fails with a partial configuration on a runner", args: pkg, fail: "bootstrap-partial-config",
			runner: true, wants: linuxDiagnostics},
		{name: "zrok2 bootstrap fails", args: pkg, fail: "bootstrap",
			wants: append([]string{"zrok2-bootstrap.bash exited with status 1", "    | [ERROR] zrok2 admin bootstrap failed"},
				linuxDiagnostics...)},
		{name: "zrok2 bootstrap fails on a runner", args: pkg, fail: "bootstrap", runner: true, wants: linuxDiagnostics,
			check: func(t *testing.T, r *deployRepo, res deployRun) { wantRegistered(t, res, linuxSecrets[2:5]...) }},
		{name: "test account not created", args: pkg, fail: "account", pass: true,
			wants: []string{"could not create the test account (exit 2)", "    | panic: [POST /account][500] creating 'test@example.com' with password '[redacted]'"},
			check: func(t *testing.T, r *deployRepo, res deployRun) { linuxDelivered(1)(t, r) }},
		{name: "data plane check fails", args: pkg, fail: "verify-traffic", runner: true, pass: true,
			wants: []string{"Ziti data plane traffic verification failed", "    | enrolling with [redacted]"}},
		// the journals carry the accounts' tokens and the test password, and an earlier instance's line, which the
		// run's journal boundary leaves out
		{name: "canary fails", args: pkg, fail: "canary",
			wants: append([]string{"    | looper #0: 3 errors", "FAILED at line", "    | enabling with account token [redacted]"},
				linuxDiagnostics...)},
		{name: "canary fails on a runner", args: pkg, fail: "canary", runner: true,
			wants: append([]string{"    | looper #0: 3 errors", "FAILED at line"}, linuxDiagnostics...),
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				wantRegistered(t, res, generated(linuxTestPassword), accountToken(1), accountToken(2))
			}},
		{name: "named share unreachable", args: pkg, fail: "named-share",
			wants: []string{"not reachable or content mismatch", "    | share ready", "    | " + workflowCommand}},
		{name: "no metrics", args: pkg, fail: "metrics", runner: true,
			wants: []string{"metrics pipeline: no data in InfluxDB", "--- journal: zrok2-metrics-bridge (last 10 lines)",
				"    | leak: credential [redacted] in a log line"}},
		// a separate invocation reads the configuration's credentials back, which redact the state it shows, but knows
		// neither the accounts' credentials nor where the instance's journal begins, so it shows each unit's state alone
		{name: "diagnostics of a kept instance", args: []string{"--diagnostics"}, pass: true, before: keptLinux(""),
			wants: linuxWithheld, rejects: linuxWithheldRejects},
		{name: "diagnostics of a kept instance on a runner", args: []string{"--diagnostics"}, runner: true, pass: true, before: keptLinux(""),
			wants: linuxWithheld, rejects: linuxWithheldRejects, check: func(t *testing.T, r *deployRepo, res deployRun) {
				wantRegistered(t, res, linuxSecrets[:5]...)
			}},
		{name: "diagnostics after the canary failed", args: []string{"--diagnostics"}, pass: true, before: keptLinux("canary"),
			wants: linuxWithheld, rejects: linuxWithheldRejects},
		{name: "diagnostics after the canary failed on a runner", args: []string{"--diagnostics"}, runner: true, pass: true,
			before: keptLinux("canary"), wants: linuxWithheld, rejects: linuxWithheldRejects},
		// the services were given the database password and InfluxDB credentials, which no configuration records
		{name: "diagnostics after the bootstrap failed before writing its configuration", args: []string{"--diagnostics"}, pass: true,
			before: keptLinux("bootstrap-before-config"), wants: linuxWithheld, rejects: linuxWithheldRejects},
		{name: "diagnostics after the bootstrap failed before writing its configuration on a runner", args: []string{"--diagnostics"},
			runner: true, pass: true, before: keptLinux("bootstrap-before-config"), wants: linuxWithheld, rejects: linuxWithheldRejects},
		// the configuration records the admin token and InfluxDB token, not the passwords
		{name: "diagnostics after a partial configuration", args: []string{"--diagnostics"}, pass: true,
			before: keptLinux("bootstrap-partial-config"), wants: linuxWithheld, rejects: linuxWithheldRejects},
		{name: "diagnostics after a partial configuration on a runner", args: []string{"--diagnostics"}, runner: true, pass: true,
			before: keptLinux("bootstrap-partial-config"), wants: linuxWithheld, rejects: linuxWithheldRejects,
			check: func(t *testing.T, r *deployRepo, res deployRun) { wantRegistered(t, res, generated(2), generated(4)) }},
		{name: "diagnostics of a failed bootstrap's complete configuration", args: []string{"--diagnostics"}, pass: true,
			before: keptLinux("bootstrap"), wants: linuxWithheld, rejects: linuxWithheldRejects},
		{name: "diagnostics without an instance", args: []string{"--diagnostics"}, pass: true,
			wants: linuxWithheld, rejects: linuxWithheldRejects},
	})
}

// the linux script's provenance: packages that are the candidate's snapshot, the installed binary the package's, every
// zrok2 service running that binary, and the binary and controller reporting the candidate; anything else, or missing
// evidence, fails the run
func TestLinuxDeploymentProvenance(t *testing.T) {
	requireTools(t, "bash", "git", "sha256sum", "sed", "grep", "awk", "jq", "sort")
	pkg := []string{"--ziti-version", "2.0.0", "--pkg-dir", "../pkgs"}
	// a run that fails at the provenance phase, after the services started, with their journals shown
	failed := append([]string{"FAILED at line", "dangerous.linux.test: FAILED"}, linuxDiagnostics...)
	refused := "dangerous.linux.test: FAILED (the packages are not the candidate's; nothing was changed)"
	releasePackages := func(t *testing.T, r *deployRepo) {
		if err := os.RemoveAll(r.pkgs); err != nil {
			t.Fatal(err)
		}
		for _, p := range zrok2Packages {
			writeFile(t, filepath.Join(r.pkgs, p+"_2.0.12-1_amd64.deb"), "identity=v2.0.12 [0a1b2c3]\n", 0o644)
		}
	}
	candidateDeb := func(r *deployRepo, p string) string {
		return filepath.Join(r.pkgs, p+"_0.0.0~SNAPSHOT-"+r.short+"-1_amd64.deb")
	}
	runDeployCases(t, linuxScript, []deployCase{
		{name: "packages built from the candidate pass", args: []string{"--ziti-version", "2.0.0"}, argsFor: expectedRevision,
			runner: true, pass: true, wants: []string{"', the expected one"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				assertContains(t, r.calls(t), "goreleaser release --snapshot")
				linuxProvenance(t, r, res)
			}},
		// the workflow always gives the expected revision; a manual run of pre-built packages without one still checks
		// the deployment, and says that which commit it came from was not verified
		{name: "a manual run of release packages passes, unverified", args: pkg, before: releasePackages, pass: true,
			wants: []string{"WARN:", "manual run: candidate provenance not verified: --pkg-dir without --expected-revision",
				"package 'zrok2-metrics-bridge' is at '2.0.12-1' (not checked against a candidate)",
				"the installed zrok2 files match the package's (dpkg --verify)", "is the zrok2 in 'zrok2_2.0.12-1_amd64.deb', SHA-256 '",
				"'zrok2-frontend.service' (pid 4102) runs '",
				"the installed zrok2 binary reports 'v2.0.12 [0a1b2c3]' and the running controller 'v2.0.12 [0a1b2c3]' (not checked against a candidate)",
				"dangerous.linux.test: PASSED (manual run: candidate provenance not verified)"},
			rejects: []string{"candidate revision '", "the candidate '"},
			runner:  true,
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				assertContains(t, r.summaryText(t), "**Candidate provenance not verified:**",
					"- package `zrok2`: `2.0.12-1` (not checked against a candidate)")
			}},
		{name: "a run from the checkout's HEAD says it was not checked against an expected revision", args: []string{"--ziti-version", "2.0.0"},
			pass: true, wants: []string{"WARN:", "no --expected-revision was given, so it is the checkout's HEAD",
				"dangerous.linux.test: PASSED (the candidate is the checkout's HEAD '"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				assertContains(t, res.stderr, "the running controller reports 'v0.0.0 ["+r.short+"]', the candidate")
			}},
		{name: "an unexpected revision fails before anything changes", args: append(pkg, "--expected-revision", otherRevision),
			wants: []string{"not the expected revision '" + otherRevision + "'", "nothing was changed"}, check: linuxUnchanged},
		// goreleaser builds the working tree, so an untracked file would be built under the commit's name
		{name: "an untracked file fails before anything changes", args: pkg, argsFor: expectedRevision,
			before: func(t *testing.T, r *deployRepo) {
				writeFile(t, filepath.Join(r.dir, "stray.go"), "package stray\n", 0o644)
			},
			wants: []string{"the checkout differs from its commit", "    | ?? stray.go"}, check: linuxUnchanged},
		{name: "packages built from another commit fail before anything changes", args: []string{"--ziti-version", "2.0.0"},
			argsFor: expectedRevision, runner: true, vars: map[string]string{"FAKE_GORELEASER_COMMIT": "0123456"},
			wants: []string{"'zrok2_0.0.0~SNAPSHOT-0123456-1_amd64.deb' is at '0.0.0~SNAPSHOT-0123456-1', built from '0123456', not the candidate", refused},
			check: linuxUnchanged},
		{name: "pre-built packages of another commit fail before anything changes", args: pkg, argsFor: expectedRevision,
			before: func(t *testing.T, r *deployRepo) { r.writePackages(t, "0123456") },
			wants:  []string{"'zrok2-metrics-bridge_0.0.0~SNAPSHOT-0123456-1_amd64.deb' is at '0.0.0~SNAPSHOT-0123456-1'", refused},
			check:  linuxUnchanged},
		{name: "release packages fail before anything changes", args: pkg, argsFor: expectedRevision, before: releasePackages,
			wants: []string{"'zrok2_2.0.12-1_amd64.deb' is at '2.0.12-1', which is not a snapshot naming a commit", refused},
			check: linuxUnchanged},
		{name: "a missing package fails before anything changes", args: pkg, argsFor: expectedRevision,
			before: func(t *testing.T, r *deployRepo) {
				if err := os.Remove(candidateDeb(r, "zrok2-metrics-bridge")); err != nil {
					t.Fatal(err)
				}
			},
			wants: []string{"holds 0 .deb files of 'zrok2-metrics-bridge', not one", refused}, check: linuxUnchanged},
		// the installation takes every matching file, so a second package of the same name is refused
		{name: "a second package of the same name fails before anything changes", args: pkg, argsFor: expectedRevision,
			before: func(t *testing.T, r *deployRepo) {
				writeFile(t, filepath.Join(r.pkgs, "zrok2_2.0.12-1_amd64.deb"), "", 0o644)
			},
			wants: []string{"holds 2 .deb files of 'zrok2', not one", refused}, check: linuxUnchanged},
		{name: "a package file holding another package fails before anything changes", args: pkg, argsFor: expectedRevision,
			before: func(t *testing.T, r *deployRepo) {
				writeFile(t, candidateDeb(r, "zrok2-frontend"), "package=zrok2-agent\n", 0o644)
			},
			wants: []string{"_amd64.deb' holds the package 'zrok2-agent', not 'zrok2-frontend'", refused}, check: linuxUnchanged},
		// a run that stops before its setup leaves an existing instance as it was, without --keep as well
		{name: "a missing zrok2 package file leaves an existing instance untouched", args: pkg,
			before: func(t *testing.T, r *deployRepo) {
				if err := os.Remove(candidateDeb(r, "zrok2")); err != nil {
					t.Fatal(err)
				}
			},
			wants:   []string{"no zrok2_*.deb files found", stoppedBeforeSetup, "dangerous.linux.test: FAILED"},
			rejects: []string{"--- journal:"}, check: linuxUnchanged},
		{name: "a missing package directory leaves an existing instance untouched", runner: true,
			args:    []string{"--ziti-version", "2.0.0", "--pkg-dir", "../no-such-dir"},
			wants:   []string{stoppedBeforeSetup, "dangerous.linux.test: FAILED"},
			rejects: []string{"--- journal:"}, check: linuxUnchanged},
		{name: "a failed package build leaves an existing instance untouched", args: []string{"--ziti-version", "2.0.0"},
			argsFor: expectedRevision, fail: "goreleaser",
			wants:   []string{"    | release failed: build failed", stoppedBeforeSetup, "dangerous.linux.test: FAILED"},
			rejects: []string{"--- journal:"}, check: linuxUnchanged},
		{name: "a missing package in a manual run fails the run", args: pkg,
			before: func(t *testing.T, r *deployRepo) {
				if err := os.Remove(candidateDeb(r, "zrok2-metrics-bridge")); err != nil {
					t.Fatal(err)
				}
			},
			wants: []string{"the package 'zrok2-metrics-bridge' is not installed"}},
		// what is installed is checked again, whatever installed it
		{name: "an installed package of another commit fails the run", args: pkg, argsFor: expectedRevision,
			vars:  map[string]string{"FAKE_INSTALLED_VERSION": "zrok2-frontend=0.0.0~SNAPSHOT-0123456-1"},
			wants: []string{"the package 'zrok2-frontend' is at '0.0.0~SNAPSHOT-0123456-1', built from '0123456', not the candidate"}},
		{name: "an installed release package fails the run", args: pkg, argsFor: expectedRevision,
			vars:  map[string]string{"FAKE_INSTALLED_VERSION": "zrok2-controller=2.0.12-1"},
			wants: []string{"the package 'zrok2-controller' is at '2.0.12-1', which is not a snapshot naming a commit"}},
		// dpkg reports a version for a package that is unpacked but not configured, or removed with its configuration
		// files kept
		{name: "an unpacked package fails the run", args: pkg, argsFor: expectedRevision,
			vars:  map[string]string{"FAKE_PKG_STATUS": "zrok2-frontend=unpacked"},
			wants: append([]string{"the package 'zrok2-frontend' is 'install ok unpacked' at '0.0.0~SNAPSHOT-"}, failed...)},
		{name: "a package with only its configuration files fails the run", args: pkg, argsFor: expectedRevision,
			vars:  map[string]string{"FAKE_PKG_STATUS": "zrok2=config-files"},
			wants: []string{"the package 'zrok2' is 'deinstall ok config-files' at '0.0.0~SNAPSHOT-", ", not installed"}},
		// dpkg --verify can report a difference and exit 0, or fail without a report
		{name: "an installed binary that differs from its package fails the run", args: pkg, argsFor: expectedRevision,
			fail: "verify", runner: true,
			wants: append([]string{"the installed zrok2 files differ from the package's (dpkg --verify, exit 0)", "    | ??5?????? /usr/bin/zrok2"}, failed...)},
		{name: "a failed dpkg verification without a report fails the run", args: pkg, argsFor: expectedRevision,
			fail: "verify-status", wants: []string{"the installed zrok2 files differ from the package's (dpkg --verify, exit 1)"}},
		// without the checksums dpkg records, dpkg --verify finds nothing; the payload of the candidate's package does
		{name: "an installed binary that is not the package's payload fails the run", args: pkg, argsFor: expectedRevision,
			fail: "payload-differs", runner: true,
			wants: append([]string{"the installed zrok2 files match the package's (dpkg --verify)", "/zrok2' has SHA-256 '",
				"', not that of the zrok2 in 'zrok2_0.0.0~SNAPSHOT-"}, failed...)},
		{name: "a service running another executable fails the run", args: pkg, argsFor: expectedRevision,
			vars:  map[string]string{"FAKE_RUNNING_EXE": "zrok2-frontend.service=other"},
			wants: []string{"'zrok2-frontend.service' (pid 4102) runs '/usr/local/bin/zrok2', not the installed '"}},
		{name: "a service running a replaced binary fails the run", args: pkg, argsFor: expectedRevision, runner: true,
			vars:  map[string]string{"FAKE_RUNNING_EXE": "zrok2-metrics-bridge.service=deleted"},
			wants: []string{"'zrok2-metrics-bridge.service' (pid 4103) runs '", "/zrok2 (deleted)', not the installed '"}},
		{name: "a service running other content at the installed path fails the run", args: pkg, argsFor: expectedRevision,
			vars:  map[string]string{"FAKE_RUNNING_EXE": "zrok2-controller.service=differs"},
			wants: []string{"'zrok2-controller.service' (pid 4101) runs '", "/zrok2' with SHA-256 '", "', not the installed file's '"}},
		{name: "a service running a copy of the installed binary fails the run", args: pkg, argsFor: expectedRevision,
			vars:  map[string]string{"FAKE_RUNNING_EXE": "zrok2-frontend.service=copy"},
			wants: []string{"'zrok2-frontend.service' (pid 4102) runs '/usr/local/bin/zrok2', not the installed '"}},
		{name: "a service without a main process fails the run", args: pkg, argsFor: expectedRevision,
			fail: "no-pid-zrok2-controller.service", wants: []string{"'zrok2-controller.service' has no main process"}},
		{name: "an installed developer build fails the run", args: pkg, argsFor: expectedRevision,
			vars:  map[string]string{"FAKE_ZROK2_IDENTITY": "v2.0.x [developer build]"},
			wants: []string{"the installed zrok2 binary reports 'v2.0.x [developer build]', which names no commit"}},
		{name: "a controller reporting another commit fails the run", args: pkg, argsFor: expectedRevision, runner: true,
			vars:  map[string]string{"FAKE_CONTROLLER_VERSION": "v0.0.0 [0123456]"},
			wants: []string{"the running controller reports 'v0.0.0 [0123456]', built from '0123456', not the candidate"}},
	})
}

// what a run that stopped before its setup says of an existing instance
const stoppedBeforeSetup = "the run stopped before its setup; any existing instance was left as it was"

// linuxUnchanged checks that a refused run changed nothing on the host: it removed, purged, installed, started and
// logged in to nothing
func linuxUnchanged(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	calls := r.calls(t)
	for _, c := range []string{"rm -rf", "dpkg ", "apt-get", "systemctl", "ziti "} {
		if strings.Contains(calls, c) {
			t.Errorf("a run refused before its setup changed the host ('%s'):\n%s", c, inert(calls))
			return
		}
	}
}

// the two scripts carry the same credential handling
func TestDeploymentCredentialHandlingMatches(t *testing.T) {
	block := func(path, end string) string {
		data, err := os.ReadFile(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		s := string(data)
		i, j := strings.Index(s, "exec {_mask_fd}>&1\n"), strings.Index(s, end)
		if i < 0 || j < i {
			t.Fatalf("%s has no credential handling block", path)
		}
		return s[i:j]
	}
	docker := block(dockerScript, "# ============================================================\n# Logging")
	linux := block(linuxScript, "# the zrok2 controller configuration zrok2-bootstrap.bash writes")
	if docker != linux {
		t.Errorf("the credential handling in %s and %s differs", dockerScript, linuxScript)
	}
}

// expressions the job simulations substitute, as the runner would with these values
var deployExpressions = map[string]string{
	"${{ steps.ziti-docker-version.outputs.ZITI_TEST_VERSION }}": "1.6.14",
	"${{ steps.ziti-version.outputs.ZITI_TEST_VERSION }}":        "2.0.0",
	"${{ vars.ZITI_TEST_REPO }}":                                 "",
	"${{ vars.ZITIPAX_DEB }}":                                    "",
	"${{ vars.ZITIPAX_RPM }}":                                    "",
	"${{ inputs.recovery && 'true' || 'false' }}":                "false",
}

// runJobStep runs a workflow step's script in the scratch checkout as a runner does: with its shell, its env, and
// the masks earlier steps registered. it returns the masks registered up to and including this step.
func (r *deployRepo) runJobStep(t *testing.T, s workflowStep, opts deployOpts, overrides map[string]string) (deployRun, []string) {
	t.Helper()
	runnerTemp := filepath.Join(r.tmp, "runner-temp")
	if err := os.MkdirAll(runnerTemp, 0o755); err != nil {
		t.Fatal(err)
	}
	substitute := func(v string) string {
		for expr, value := range deployExpressions {
			v = strings.ReplaceAll(v, expr, value)
		}
		v = strings.ReplaceAll(v, "${{ runner.temp }}", runnerTemp)
		sha := opts.sha
		if sha == "" {
			sha = r.head
		}
		v = strings.ReplaceAll(v, "${{ github.sha }}", sha)
		if strings.Contains(v, "${{") {
			t.Fatalf("step '%s' has an expression this test does not model: '%s'", s.Name, oneLine(v))
		}
		return v
	}
	vars := map[string]string{"RUNNER_TEMP": runnerTemp}
	for k, v := range s.Env {
		sv, ok := v.(string)
		if !ok {
			t.Fatalf("step '%s' env '%s' is not a string", s.Name, k)
		}
		vars[k] = substitute(sv)
	}
	for k, v := range opts.vars {
		vars[k] = v
	}
	for k, v := range overrides {
		vars[k] = v
	}
	opts.vars = vars
	opts.runner = true
	script := filepath.Join(t.TempDir(), "step.sh")
	writeFile(t, script, substitute(s.Run), 0o644)
	var args []string
	switch s.Shell {
	case "bash":
		args = []string{"--noprofile", "--norc", "-eo", "pipefail", script}
	case "":
		args = []string{"-e", script}
	default:
		t.Fatalf("step '%s' uses shell '%s'", s.Name, s.Shell)
	}
	res := r.run(t, opts, "bash", args...)
	return res, append(slices.Clone(opts.masked), res.registered...)
}

// inventoryStepPlaced checks that the inventory runs after the deployment and every test step, before the tear down,
// and whenever the deployment succeeded, a failed test or not, unless the run was cancelled
func inventoryStepPlaced(t *testing.T, job string, deploy, inventory, teardown workflowStep, tests ...string) {
	t.Helper()
	at := stepIndex(t, job, inventory.Name)
	for _, before := range append([]string{deploy.Name}, tests...) {
		if stepIndex(t, job, before) > at {
			t.Errorf("the inventory runs before '%s'", before)
		}
	}
	if stepIndex(t, job, teardown.Name) < at {
		t.Errorf("the inventory runs after the tear down")
	}
	if deploy.ID != "deploy" || inventory.If != "${{ !cancelled() && steps.deploy.outcome == 'success' }}" {
		t.Errorf("the inventory runs on '%s', with the deployment step's id '%s'", oneLine(inventory.If), oneLine(deploy.ID))
	}
}

func stepIndex(t *testing.T, job, name string) int {
	t.Helper()
	wf, err := dd.NewFromYAML[integrationWorkflow](filepath.Join(repoRoot(t), ".github", "workflows", "integration-tests.yml"))
	if err != nil {
		t.Fatal(err)
	}
	steps := map[string][]workflowStep{"docker-compose": wf.Jobs.DockerCompose.Steps, "linux-deploy": wf.Jobs.LinuxDeploy.Steps}[job]
	for i, s := range steps {
		if s.Name == name {
			return i
		}
	}
	t.Fatalf("job '%s' has no step '%s'", job, name)
	return -1
}

// the docker compose job on a runner: the deployment step hands the generated admin token to the python step, and
// after a failure the diagnostics step, a separate invocation, shows the stack's status alone
func TestDockerComposeJob(t *testing.T) {
	requireTools(t, "bash", "python3", "sha256sum", "sed", "grep")
	start := loadStep(t, "docker-compose", "Start zrok2 instance (built from source)")
	python := loadStep(t, "docker-compose", "Run Python SDK integration tests")
	dump := loadStep(t, "docker-compose", "Show stack status on failure")
	teardown := loadStep(t, "docker-compose", "Tear down")
	inventory := loadStep(t, "docker-compose", "Inventory the controller")
	scenarios := loadStep(t, "docker-compose", "Run end-to-end scenarios")
	if stepIndex(t, "docker-compose", dump.Name) > stepIndex(t, "docker-compose", teardown.Name) {
		t.Errorf("the diagnostics step runs after the tear down")
	}
	inventoryStepPlaced(t, "docker-compose", start, inventory, teardown, "Run Python SDK integration tests", "Run Python SDK example tests",
		scenarios.Name)
	if stepIndex(t, "docker-compose", scenarios.Name) < stepIndex(t, "docker-compose", "Run Python SDK example tests") {
		t.Errorf("the scenarios run before the python examples")
	}

	t.Run("credential handoff", func(t *testing.T) {
		t.Parallel()
		r := newDeployRepo(t)
		copyFile(t, filepath.Join(repoRoot(t), "tests", "integration-workflow", "check-results.py"),
			filepath.Join(r.dir, "tests", "integration-workflow", "check-results.py"))
		copyFile(t, filepath.Join("testdata", "bin", "pytest"), filepath.Join(r.dir, "sdk", "python", ".venv", "bin", "pytest"))
		r.commit(t)
		res, masks := r.runJobStep(t, start, deployOpts{}, nil)
		if res.status != 0 {
			t.Fatalf("the deployment step failed with status %d", res.status)
		}
		dockerProvenance(t, r, res)
		if res, _ = r.runJobStep(t, python, deployOpts{masked: masks}, map[string]string{"FAKE_PYTEST": "pass"}); res.status != 0 {
			t.Fatalf("the python step failed with status %d", res.status)
		}
		data, err := os.ReadFile(filepath.Join(r.state, "pytest.env"))
		if err != nil {
			t.Fatal(err)
		}
		assertContains(t, string(data), "token_sha256="+digest(generated(1)))
		// the scenarios, without the recovery a push does not ask for
		if res, _ = r.runJobStep(t, scenarios, deployOpts{masked: masks}, nil); res.status != 0 {
			t.Fatalf("the scenarios step failed with status %d", res.status)
		}
		assertContains(t, res.stderr, append(scenariosPassed, "the recovery scenario is not run: it takes --recovery")...)
		// what the tests left is counted before the tear down, which then shows the stack gone
		if res, masks = r.runJobStep(t, inventory, deployOpts{masked: masks}, nil); res.status != 0 {
			t.Fatalf("the inventory step failed with status %d", res.status)
		}
		assertContains(t, res.stderr, inventoryPassed...)
		inventoryReported(t, r, res)
		if res, _ = r.runJobStep(t, teardown, deployOpts{masked: masks}, nil); res.status != 0 {
			t.Fatalf("the tear down failed with status %d", res.status)
		}
		dockerTornDown(t, r, res)
	})

	// a manual dispatch with 'recovery' runs the recovery scenario too
	t.Run("a dispatch with recovery", func(t *testing.T) {
		t.Parallel()
		r := newDeployRepo(t)
		res, masks := r.runJobStep(t, start, deployOpts{}, nil)
		if res.status != 0 {
			t.Fatalf("the deployment step failed with status %d", res.status)
		}
		if res, _ = r.runJobStep(t, scenarios, deployOpts{masked: masks}, map[string]string{"RECOVERY": "true"}); res.status != 0 {
			t.Fatalf("the scenarios step failed with status %d", res.status)
		}
		assertContains(t, res.stderr, recoveryPassed...)
		if res, _ = r.runJobStep(t, teardown, deployOpts{masked: masks}, nil); res.status != 0 {
			t.Fatalf("the tear down failed with status %d", res.status)
		}
		dockerTornDown(t, r, res)
	})

	// the step passes github.sha as the expected revision: a checkout of another commit fails it
	t.Run("a checkout other than github.sha", func(t *testing.T) {
		t.Parallel()
		r := newDeployRepo(t)
		res, _ := r.runJobStep(t, start, deployOpts{sha: otherRevision}, nil)
		if res.status == 0 {
			t.Fatalf("the deployment step passed on a checkout of another commit")
		}
		assertContains(t, res.stderr, "not the expected revision '"+otherRevision+"'")
		nothingChanged(t, r, res)
	})

	t.Run("failure diagnostics", func(t *testing.T) {
		t.Parallel()
		r := newDeployRepo(t)
		res, masks := r.runJobStep(t, start, deployOpts{fail: "canary"}, nil)
		if res.status == 0 {
			t.Fatalf("the deployment step passed with a failing canary")
		}
		res, masks = r.runJobStep(t, dump, deployOpts{masked: masks}, nil)
		if res.status != 0 {
			t.Errorf("the diagnostics step failed with status %d", res.status)
		}
		assertContains(t, res.stderr, dockerWithheld...)
		for _, reject := range dockerWithheldRejects {
			if strings.Contains(res.stdout+res.stderr, reject) {
				t.Errorf("the diagnostics step printed '%s'", oneLine(reject))
			}
		}
		if res, _ = r.runJobStep(t, teardown, deployOpts{masked: masks}, nil); res.status != 0 {
			t.Errorf("the tear down failed with status %d", res.status)
		}
	})
}

// the linux job on a runner: the deployment step leaves the admin token in the controller configuration for the go
// step, and after a failure the diagnostics step runs before the tear down and shows each unit's state alone
func TestLinuxDeployJob(t *testing.T) {
	requireTools(t, "bash", "python3", "sha256sum", "sed", "grep", "awk", "jq")
	deploy := loadStep(t, "linux-deploy", "Run Linux deployment test (keep instance)")
	gostep := loadStep(t, "linux-deploy", "Run Go SDK integration tests")
	dump := loadStep(t, "linux-deploy", "Show unit status on failure")
	teardown := loadStep(t, "linux-deploy", "Tear down Linux instance")
	inventory := loadStep(t, "linux-deploy", "Inventory the controller")
	if stepIndex(t, "linux-deploy", dump.Name) > stepIndex(t, "linux-deploy", teardown.Name) {
		t.Errorf("the diagnostics step runs after the tear down, which removes the configuration it reads")
	}
	inventoryStepPlaced(t, "linux-deploy", deploy, inventory, teardown, "Run Go SDK integration tests")

	t.Run("credential handoff", func(t *testing.T) {
		t.Parallel()
		r := newDeployRepo(t)
		copyFile(t, filepath.Join(repoRoot(t), "tests", "integration-workflow", "check-results.py"),
			filepath.Join(r.dir, "tests", "integration-workflow", "check-results.py"))
		r.commit(t)
		res, masks := r.runJobStep(t, deploy, deployOpts{}, nil)
		if res.status != 0 {
			t.Fatalf("the deployment step failed with status %d", res.status)
		}
		assertContains(t, r.calls(t), "goreleaser release --snapshot")
		linuxProvenance(t, r, res)
		recordings, err := filepath.Abs(filepath.Join("testdata", "gotest", "recorded"))
		if err != nil {
			t.Fatal(err)
		}
		res, masks = r.runJobStep(t, gostep, deployOpts{masked: masks}, map[string]string{
			"ZROK2_CTRL_CONFIG": filepath.Join(r.etc, "ctrl.yml"), "FAKE_GO": "pass", "FAKE_GO_RECORDINGS": recordings})
		if res.status != 0 {
			t.Fatalf("the go step failed with status %d", res.status)
		}
		data, err := os.ReadFile(filepath.Join(r.state, "go.env"))
		if err != nil {
			t.Fatal(err)
		}
		assertContains(t, string(data), "token_sha256="+digest(generated(2)))
		if res, masks = r.runJobStep(t, inventory, deployOpts{masked: masks}, nil); res.status != 0 {
			t.Fatalf("the inventory step failed with status %d", res.status)
		}
		assertContains(t, res.stderr, inventoryPassed...)
		inventoryReported(t, r, res)
		if res, _ = r.runJobStep(t, teardown, deployOpts{masked: masks}, nil); res.status != 0 {
			t.Fatalf("the tear down failed with status %d", res.status)
		}
		linuxTornDown(t, r, res)
	})

	t.Run("a checkout other than github.sha", func(t *testing.T) {
		t.Parallel()
		r := newDeployRepo(t)
		res, _ := r.runJobStep(t, deploy, deployOpts{sha: otherRevision}, nil)
		if res.status == 0 {
			t.Fatalf("the deployment step passed on a checkout of another commit")
		}
		assertContains(t, res.stderr, "not the expected revision '"+otherRevision+"'")
		if strings.Contains(r.calls(t), "goreleaser") {
			t.Errorf("the deployment step built packages of a checkout it could not identify")
		}
	})

	// the diagnostics step is a separate invocation, which shows each unit's state alone, whether the configuration
	// was written or not, and whatever account the run created
	for _, c := range []struct {
		name, fail string
		wants      []string
		rejects    []string
	}{
		{"failure diagnostics", "bootstrap", linuxWithheld, linuxWithheldRejects},
		{"failure diagnostics without the configuration", "bootstrap-before-config", linuxWithheld, linuxWithheldRejects},
		{"failure diagnostics after the canary", "canary", linuxWithheld, linuxWithheldRejects},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newDeployRepo(t)
			res, masks := r.runJobStep(t, deploy, deployOpts{fail: c.fail}, nil)
			if res.status == 0 {
				t.Fatalf("the deployment step passed failing at '%s'", c.fail)
			}
			res, masks = r.runJobStep(t, dump, deployOpts{masked: masks}, nil)
			if res.status != 0 {
				t.Errorf("the diagnostics step failed with status %d", res.status)
			}
			assertContains(t, res.stderr, c.wants...)
			for _, reject := range c.rejects {
				if strings.Contains(res.stdout+res.stderr, reject) {
					t.Errorf("the diagnostics step printed '%s'", oneLine(reject))
				}
			}
			if res, _ = r.runJobStep(t, teardown, deployOpts{masked: masks}, nil); res.status != 0 {
				t.Errorf("the tear down failed with status %d", res.status)
			}
		})
	}
}

// credentialBlock returns the credential handling the deployment scripts share
func credentialBlock(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), dockerScript))
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	i, j := strings.Index(s, "exec {_mask_fd}>&1\n"), strings.Index(s, "# ============================================================\n# Logging")
	if i < 0 || j < i {
		t.Fatalf("%s has no credential handling block", dockerScript)
	}
	return s[i:j]
}

// withoutMasks returns output without the mask commands register_secret prints on a runner, and otherwise as it is:
// it splits at line feeds alone, so that a carriage return left in the output still fails a comparison
func withoutMasks(output string) string {
	var kept strings.Builder
	for _, line := range strings.SplitAfter(output, "\n") {
		if !strings.HasPrefix(line, "::add-mask::") {
			kept.WriteString(line)
		}
	}
	return kept.String()
}

// logHelpers returns the names of a deployment script's log helpers, in order, and their definitions
func logHelpers(t *testing.T, script string) ([]string, string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), script))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var definitions strings.Builder
	for _, m := range logHelper.FindAllStringSubmatch(string(data), -1) {
		names = append(names, m[1])
		definitions.WriteString(m[0] + "\n")
	}
	return names, definitions.String()
}

var logHelper = regexp.MustCompile(`(?m)^(log_[a-z]+)\(\) *\{.*\}$`)

// the shared credential handling, run on its own: every line a command prints is redacted and prefixed; only
// 'redacted --registering' takes a mask command, which registers its value in place of being shown; and output that
// cannot be redacted and written fails, whether or not the command did
func TestDeploymentRedaction(t *testing.T) {
	requireTools(t, "bash")
	block := filepath.Join(t.TempDir(), "block.bash")
	writeFile(t, block, credentialBlock(t), 0o644)
	run := func(t *testing.T, runner bool, stdout *os.File, script string) (string, string) {
		t.Helper()
		dir := t.TempDir()
		errPath := filepath.Join(dir, "stderr")
		stderr, err := os.Create(errPath)
		if err != nil {
			t.Fatal(err)
		}
		defer stderr.Close()
		outPath := filepath.Join(dir, "stdout")
		if stdout == nil {
			if stdout, err = os.Create(outPath); err != nil {
				t.Fatal(err)
			}
			defer stdout.Close()
		}
		env := []string{"PATH=" + pathWith(t), "LANG=C.UTF-8"}
		if runner {
			env = append(env, "GITHUB_ACTIONS=true")
		}
		program := "set -o errexit -o nounset -o pipefail\nsource " + block + "\n" + script
		status, finished := execute(t, dir, env, 30*time.Second, stdout, stderr, "bash", "-c", program)
		so, _ := os.ReadFile(outPath)
		se, _ := os.ReadFile(errPath)
		logOnFailure(t, "the test program's standard output", string(so))
		logOnFailure(t, "the test program's standard error", string(se))
		if !finished || status != 0 {
			t.Fatalf("the test program exited with status %d", status)
		}
		return string(so), string(se)
	}
	// a command printing a known credential, a would-be workflow command and a mask command, and failing
	const failing = `register_secret SYNTHSECRET-known
s=0; redacted bash -c 'echo "uses SYNTHSECRET-known"; echo "::warning::SYNTHCOMMAND x" >&2; echo "::add-mask::not-a-secret"; exit 3' || s=$?
echo "status $s" >&2`

	t.Run("every line is redacted and prefixed", func(t *testing.T) {
		for _, runner := range []bool{false, true} {
			stdout, stderr := run(t, runner, nil, failing)
			checkDeployOutput(t, stdout, stderr, runner, nil)
			assertContains(t, stdout, "    | uses [redacted]\n", "    | ::warning::SYNTHCOMMAND x\n", "    | ::add-mask::not-a-secret\n")
			assertContains(t, stderr, "status 3")
		}
	})

	// as the canary hands its token over: the value is registered once, by the script, and on a runner masked; a
	// mask command anywhere but at the start of a line, or of a part after a carriage return, is shown as any other.
	// the script itself keeps the value, so that everything it shows later, such as a service's log, is redacted with
	// it, on a runner or not.
	const handover = `redacted --registering bash -c 'echo "::add-mask::SYNTHSECRET-handed"; echo "enabling SYNTHSECRET-handed"; echo " ::add-mask::indented"'
redacted bash -c 'echo "a later log line with SYNTHSECRET-handed"'
redact "later SYNTHSECRET-handed"; echo "${_redacted}" >&2`
	t.Run("a registering command hands a credential over", func(t *testing.T) {
		stdout, stderr := run(t, true, nil, handover)
		registered := checkDeployOutput(t, stdout, stderr, true, nil)
		if !slices.Equal(registered, []string{"SYNTHSECRET-handed"}) {
			t.Errorf("registered %d values, want the handed-over credential once", len(registered))
		}
		assertContains(t, stdout, "    | enabling [redacted]\n", "    |  ::add-mask::indented\n",
			"    | a later log line with [redacted]\n")
		assertContains(t, stderr, "later [redacted]\n")
	})
	t.Run("a registering command outside a runner", func(t *testing.T) {
		stdout, stderr := run(t, false, nil, handover)
		checkDeployOutput(t, stdout, stderr, false, nil)
		assertContains(t, stdout, "    | enabling [redacted]\n", "    | a later log line with [redacted]\n")
		assertContains(t, stderr, "later [redacted]\n")
	})
	t.Run("only a registering command takes a mask command", func(t *testing.T) {
		stdout, stderr := run(t, true, nil, `redacted bash -c 'echo "::add-mask::not-handed"'`)
		if registered := checkDeployOutput(t, stdout, stderr, true, nil); len(registered) > 0 {
			t.Errorf("registered %d values, want none", len(registered))
		}
		assertContains(t, stdout, "    | ::add-mask::not-handed\n")
	})

	// a runner ends a line at a carriage return as at a line feed, and takes '##[' anywhere in a line as a command:
	// every part of a line is prefixed, '##[' is defused, and a final line without a line break is not lost
	const breaks = `register_secret SYNTHSECRET-known
printf 'cr one\rcr ::error::SYNTHCOMMAND two\r\ncrlf ##[warning]SYNTHCOMMAND three\r\nuses SYNTHSECRET-known\n\nunterminated\r::error::SYNTHCOMMAND last' | redact_stream`
	t.Run("every line break is prefixed", func(t *testing.T) {
		for _, runner := range []bool{false, true} {
			stdout, stderr := run(t, runner, nil, breaks)
			checkDeployOutput(t, stdout, stderr, runner, nil)
			stdout = withoutMasks(stdout)
			want := "    | cr one\n    | cr ::error::SYNTHCOMMAND two\n    | crlf ##[\\warning]SYNTHCOMMAND three\n" +
				"    | uses [redacted]\n    | \n    | unterminated\n    | ::error::SYNTHCOMMAND last\n"
			if stdout != want {
				t.Errorf("redact_stream printed:\n%s\nwant:\n%s", inert(stdout), inert(want))
			}
		}
	})

	// a mask command after a carriage return is handed over as one at the start of a line is: the runner would
	// have taken it as one, and shown it would print the credential
	const handoverAfterCR = `redacted --registering bash -c 'printf "progress\r::add-mask::SYNTHSECRET-handed\r\nenabling SYNTHSECRET-handed\n"'`
	t.Run("a registering command hands a credential over after a carriage return", func(t *testing.T) {
		for _, runner := range []bool{false, true} {
			stdout, stderr := run(t, runner, nil, handoverAfterCR)
			registered := checkDeployOutput(t, stdout, stderr, runner, nil)
			if runner && !slices.Equal(registered, []string{"SYNTHSECRET-handed"}) {
				t.Errorf("registered %d values, want the handed-over credential once", len(registered))
			}
			assertContains(t, stdout, "    | progress\n", "    | enabling [redacted]\n")
		}
	})

	// every log helper of both scripts prints a message's further lines, whatever breaks them, prefixed, and defuses
	// '##[' in every line, its first included
	t.Run("every log helper", func(t *testing.T) {
		for _, script := range []string{dockerScript, linuxScript} {
			names, definitions := logHelpers(t, script)
			if len(names) < 4 {
				t.Fatalf("%s defines %d log helpers, want at least 4", script, len(names))
			}
			var program strings.Builder
			program.WriteString(definitions)
			program.WriteString("register_secret SYNTHSECRET-known\n")
			program.WriteString(`printf -v m 'first SYNTHSECRET-known\r\n::error::SYNTHCOMMAND crlf\r::warning::SYNTHCOMMAND cr\n  ::notice::SYNTHCOMMAND lf\na legacy ##[error]SYNTHCOMMAND\n'` + "\n")
			program.WriteString(`printf -v u 'one\r::error::SYNTHCOMMAND unterminated'` + "\n")
			for _, name := range names {
				program.WriteString(name + ` "$m"; ` + name + ` "$u"; ` + name + " '##[group]SYNTHCOMMAND single'\n")
			}
			for _, runner := range []bool{false, true} {
				stdout, stderr := run(t, runner, nil, program.String())
				checkDeployOutput(t, stdout, stderr, runner, nil)
				if withoutMasks(stdout) != "" {
					t.Errorf("'%s': the log helpers wrote to standard output", script)
				}
				if got, want := strings.Count(stderr, "SYNTHCOMMAND"), 6*len(names); got != want {
					t.Errorf("'%s': the log helpers printed %d of %d message lines", script, got, want)
				}
				if got := strings.Count(stderr, "first [redacted]"); got != len(names) {
					t.Errorf("'%s': %d of %d log helpers printed the redacted first line", script, got, len(names))
				}
				assertContains(t, stderr, "    | ::error::SYNTHCOMMAND crlf\n", "    | ::warning::SYNTHCOMMAND cr\n",
					"    |   ::notice::SYNTHCOMMAND lf\n", "    | a legacy ##[\\error]SYNTHCOMMAND\n",
					"    | ::error::SYNTHCOMMAND unterminated\n", " ##[\\group]SYNTHCOMMAND single")
			}
		}
	})

	// standard output that cannot be written: /dev/full fails every write
	full := func(t *testing.T) *os.File {
		t.Helper()
		f, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
		if err != nil {
			t.Skipf("no /dev/full: %v", err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	t.Run("a failed command stays failed when its output cannot be written", func(t *testing.T) {
		_, stderr := run(t, false, full(t), `s=0; redacted bash -c 'echo out; exit 3' || s=$?; echo "status $s" >&2`)
		assertContains(t, stderr, "status 3")
	})
	t.Run("a passing command fails when its output cannot be written", func(t *testing.T) {
		_, stderr := run(t, false, full(t), `s=0; redacted bash -c 'echo out' || s=$?; echo "status $s" >&2`)
		if strings.Contains(stderr, "status 0") || !strings.Contains(stderr, "status ") {
			t.Errorf("the redaction's failure was not returned:\n%s", inert(stderr))
		}
	})
}

// the preflight and the scripts' PATH, with harmless stand-ins for the fakes, the approved utilities and the host's
// commands: a deployment script starts only on a PATH of the fakes and approved commands alone, where every command
// it would run on the host resolves to its fake, and otherwise nothing runs; and on that PATH a host command without a
// fake does not resolve at all
func TestDeployPreflight(t *testing.T) {
	requireTools(t, "bash")
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	commands := []string{"docker", "sudo"}
	type standIns struct {
		h                           hostFakes
		root, approved, host, marks string
		env                         []string
	}
	setup := func(t *testing.T, deploy string) standIns {
		t.Helper()
		root := t.TempDir()
		si := standIns{root: root, approved: filepath.Join(root, "approved"), host: filepath.Join(root, "host"),
			marks: filepath.Join(root, "marks")}
		fakes := filepath.Join(root, "fakes")
		for _, d := range []string{fakes, si.approved, si.host, si.marks} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		standIn := func(path, mark string) {
			writeFile(t, path, "#!"+bash+"\n: > \""+si.marks+"/"+mark+"\"\n", 0o755)
		}
		for _, c := range append(slices.Clone(commands), "zrok2-bootstrap") {
			standIn(filepath.Join(fakes, c), "fake-"+c)
		}
		// the host has the faked commands and one more, which nothing fakes
		for _, c := range append(slices.Clone(commands), "newtool") {
			standIn(filepath.Join(si.host, c), "host-"+c)
		}
		standIn(filepath.Join(si.approved, "ordinary"), "approved-ordinary")
		writeFile(t, filepath.Join(root, "deploy.bash"), deploy+": > \""+si.marks+"/deployed\"\n", 0o644)
		si.h = hostFakes{dir: fakes, approved: []string{si.approved}, commands: commands,
			paths: []string{filepath.Join(fakes, "zrok2-bootstrap")}}
		si.env = []string{"PATH=" + fakes + string(os.PathListSeparator) + si.approved}
		return si
	}
	marked := func(t *testing.T, marks string) []string {
		t.Helper()
		entries, err := os.ReadDir(marks)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	start := func(t *testing.T, si standIns) (int, string, error) {
		t.Helper()
		var out strings.Builder
		status, _, err := si.h.start(t, si.root, si.env, 30*time.Second, &out, &out, bash, "-e", "deploy.bash")
		return status, out.String(), err
	}

	t.Run("every command reaches its fake", func(t *testing.T) {
		si := setup(t, "docker\nsudo\nordinary\n")
		if status, out, err := start(t, si); err != nil || status != 0 {
			t.Fatalf("the stand-in deployment did not run to completion: status %d, %s\n%s", status, oneLine(fmt.Sprint(err)), inert(out))
		}
		if got := marked(t, si.marks); !slices.Equal(got, []string{"approved-ordinary", "deployed", "fake-docker", "fake-sudo"}) {
			t.Errorf("ran '%s'", oneLine(fmt.Sprint(got)))
		}
	})
	t.Run("a host command without a fake does not resolve", func(t *testing.T) {
		si := setup(t, "docker\nnewtool\n")
		status, out, err := start(t, si)
		if err != nil {
			t.Fatalf("preflight refused a complete set of fakes: %s", oneLine(err.Error()))
		}
		if status != 127 || !strings.Contains(out, "newtool: command not found") {
			t.Errorf("the stand-in deployment exited with status %d, want 127 for an unresolved command:\n%s", status, inert(out))
		}
		if got := marked(t, si.marks); !slices.Equal(got, []string{"fake-docker"}) {
			t.Errorf("ran '%s'", oneLine(fmt.Sprint(got)))
		}
	})
	for _, c := range []struct {
		name       string
		breakFakes func(t *testing.T, si *standIns)
		want       string
	}{
		{"a missing fake", func(t *testing.T, si *standIns) {
			if err := os.Remove(filepath.Join(si.h.dir, "docker")); err != nil {
				t.Fatal(err)
			}
		}, "'docker' resolves to '"},
		{"a fake that is not executable", func(t *testing.T, si *standIns) {
			if err := os.Chmod(filepath.Join(si.h.dir, "sudo"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "is not an executable file"},
		{"a fake named by path that is missing", func(t *testing.T, si *standIns) {
			if err := os.Remove(si.h.paths[0]); err != nil {
				t.Fatal(err)
			}
		}, "zrok2-bootstrap' is missing"},
		{"a command found ahead of its fake", func(t *testing.T, si *standIns) {
			si.env = []string{"PATH=" + si.host + string(os.PathListSeparator) + si.h.dir + string(os.PathListSeparator) + si.approved}
		}, "'docker' resolves to '"},
		{"a directory on PATH that is not approved", func(t *testing.T, si *standIns) {
			si.env = []string{"PATH=" + si.h.dir + string(os.PathListSeparator) + si.approved + string(os.PathListSeparator) + si.host}
		}, "PATH is '"},
		{"an approved directory holding a host command", func(t *testing.T, si *standIns) {
			if err := os.Symlink(filepath.Join(si.host, "docker"), filepath.Join(si.approved, "docker")); err != nil {
				t.Fatal(err)
			}
		}, "include the host command 'docker'"},
	} {
		t.Run(c.name+" stops the deployment before it starts", func(t *testing.T) {
			si := setup(t, "docker\nsudo\nordinary\n")
			c.breakFakes(t, &si)
			_, _, err := start(t, si)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("preflight returned '%s', want an error with '%s'", oneLine(fmt.Sprint(err)), c.want)
			}
			if got := marked(t, si.marks); len(got) > 0 {
				t.Errorf("ran '%s' before the preflight refused", oneLine(fmt.Sprint(got)))
			}
		})
	}
}

// the zrok2 services in compose.yml: those whose image is the published zrok2 image
func zrok2ComposeServices(t *testing.T, instance string) []string {
	t.Helper()
	var names []string
	for name, svc := range loadComposeFile(t, filepath.Join(instance, "compose.yml")) {
		if strings.Contains(svc.Image, "openziti/zrok2") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) < 4 {
		t.Fatalf("compose.yml has %d zrok2 services, want at least 4", len(names))
	}
	return names
}

// the compose files: compose.candidate.yml runs every zrok2 service of the stack, and the canary, on the candidate
// image the script names and never pulls; compose.build.yml, for building from source by hand, builds every zrok2
// service, the metrics bridge included, rather than leaving one to pull the published image
func TestComposeFilesProvenance(t *testing.T) {
	instance := filepath.Join(repoRoot(t), "docker", "compose", "zrok2-instance")
	services := zrok2ComposeServices(t, instance)
	candidate := loadComposeFile(t, filepath.Join(instance, "compose.candidate.yml"))
	for _, name := range append(slices.Clone(services), "canary") {
		svc, ok := candidate[name]
		if !ok {
			t.Errorf("compose.candidate.yml does not set the image of '%s'", name)
			continue
		}
		if !strings.HasPrefix(svc.Image, "${ZROK2_CANDIDATE_IMAGE:?") {
			t.Errorf("compose.candidate.yml gives '%s' the image '%s', not the required candidate", name, oneLine(svc.Image))
		}
		if svc.PullPolicy != "never" {
			t.Errorf("compose.candidate.yml lets '%s' pull, with the policy '%s'", name, oneLine(svc.PullPolicy))
		}
		if svc.Build != nil {
			t.Errorf("compose.candidate.yml builds '%s'", name)
		}
	}
	build := loadComposeFile(t, filepath.Join(instance, "compose.build.yml"))
	for _, name := range services {
		if svc, ok := build[name]; !ok || svc.Build == nil || svc.Build.Dockerfile != "docker/compose/zrok2-instance/Dockerfile.build" {
			t.Errorf("compose.build.yml does not build '%s' from Dockerfile.build", name)
		}
	}
	script, err := os.ReadFile(filepath.Join(repoRoot(t), dockerScript))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "export COMPOSE_FILE=\"compose.yml:compose.canary.yml\"\n") {
		t.Errorf("%s does not set its own compose files", dockerScript)
	}
}

// Dockerfile.build: the binary takes its identity from the build arguments; the UIs built in the image are copied
// after the source, so that a dist directory in the context cannot replace them; an npm failure fails the build rather
// than falling back to an install that ignores the lockfile; and its ignore file keeps credentials and local build
// products out of the context
func TestDockerfileBuildProvenance(t *testing.T) {
	instance := filepath.Join(repoRoot(t), "docker", "compose", "zrok2-instance")
	data, err := os.ReadFile(filepath.Join(instance, "Dockerfile.build"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(data)
	assertContains(t, dockerfile, "ARG ZROK2_VERSION", "ARG ZROK2_HASH",
		"-X github.com/openziti/zrok/v2/build.Version=${ZROK2_VERSION}", "-X github.com/openziti/zrok/v2/build.Hash=${ZROK2_HASH}")
	source := strings.Index(dockerfile, "\nCOPY . .\n")
	for _, dist := range []string{"COPY --from=ui-builder /src/ui/dist ui/dist/", "COPY --from=agent-ui-builder /src/agent/agentUi/dist agent/agentUi/dist/"} {
		if i := strings.Index(dockerfile, dist); source < 0 || i < source {
			t.Errorf("Dockerfile.build copies '%s' before the source, which can replace it", dist)
		}
	}
	if strings.Contains(dockerfile, "npm install") {
		t.Errorf("Dockerfile.build can fall back to 'npm install'")
	}
	data, err = os.ReadFile(filepath.Join(instance, "Dockerfile.build.dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	patterns := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			patterns[line] = true
		}
	}
	for _, want := range []string{"**/.env", "**/.env.*", "**/node_modules", "ui/dist", "agent/agentUi/dist", ".git", "dist", "**/.venv"} {
		if !patterns[want] {
			t.Errorf("Dockerfile.build.dockerignore does not exclude '%s'", want)
		}
	}
	for p := range patterns {
		if strings.HasPrefix(p, "!") {
			t.Errorf("Dockerfile.build.dockerignore re-includes '%s'", p)
		}
	}
}

// the docker candidate's version is one the instance's own controller accepts. its clients, zrok2-init's among them,
// send their build identity, as build.String prints it, and the controller accepts a client whose version matches
// any of its compatibility patterns (clientVersionCheckHandler). the instance's controller configuration is the one
// entrypoint-init.bash writes, loaded here as the controller loads it, so its patterns are the controller's defaults
// unless that file comes to set its own.
func TestDockerCandidateVersionIsAccepted(t *testing.T) {
	instance := filepath.Join(repoRoot(t), "docker", "compose", "zrok2-instance")
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(instance, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	versions := regexp.MustCompile(`--build-arg ZROK2_VERSION=(\S+) \\\n`).FindAllStringSubmatch(read(filepath.Base(dockerScript)), -1)
	if len(versions) != 1 {
		t.Fatalf("%s passes ZROK2_VERSION %d times, want once", dockerScript, len(versions))
	}
	identity := versions[0][1] + " [0123456]"

	// the controller configuration's heredocs, the metrics sections the instance enables included
	init := read("entrypoint-init.bash")
	heredoc := func(start, end string) string {
		i := strings.Index(init, start+"\n")
		if i < 0 {
			t.Fatalf("entrypoint-init.bash has no '%s'", start)
		}
		body := init[i+len(start)+1:]
		j := strings.Index(body, "\n"+end+"\n")
		if j < 0 {
			t.Fatalf("entrypoint-init.bash does not end '%s'", start)
		}
		return body[:j+1]
	}
	written := heredoc(`cat > "$CTRL_CONFIG" <<CTRLEOF`, "CTRLEOF") + heredoc(`cat >> "$CTRL_CONFIG" <<METRICSEOF`, "METRICSEOF")
	written = os.Expand(written, func(name string) string {
		if name == "ZROK2_PORT" {
			return "18080"
		}
		return "synthetic-" + strings.ToLower(name)
	})
	path := filepath.Join(t.TempDir(), "ctrl.yaml")
	writeFile(t, path, written, 0o600)
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatalf("the controller cannot load the configuration entrypoint-init.bash writes: %s", oneLine(err.Error()))
	}
	if cfg.Compatibility == nil || len(cfg.Compatibility.GetCompiledPatterns()) == 0 {
		t.Fatalf("the configuration entrypoint-init.bash writes leaves the controller no compatibility patterns")
	}
	for _, pattern := range cfg.Compatibility.GetCompiledPatterns() {
		if pattern.MatchString(identity) {
			return
		}
	}
	t.Errorf("the docker instance's controller rejects the candidate's version '%s': it matches none of '%s'",
		identity, strings.Join(cfg.Compatibility.VersionPatterns, "', '"))
}

// the two scripts identify the candidate with the same code
func TestCandidateIdentityMatches(t *testing.T) {
	block := func(path string) string {
		data, err := os.ReadFile(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		s := string(data)
		i := strings.Index(s, "# ============================================================\n# Candidate identity\n")
		j := strings.Index(s, "# ============================================================\n# Controller inventory\n")
		if i < 0 || j < i {
			t.Fatalf("%s has no candidate identity block", path)
		}
		return s[i:j]
	}
	if block(dockerScript) != block(linuxScript) {
		t.Errorf("the candidate identity code in %s and %s differs", dockerScript, linuxScript)
	}
}
