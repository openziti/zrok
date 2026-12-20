//go:build linux

package integrationworkflow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"
)

// synthetic credentials; no test output may contain them. the admin token uses the base64 characters the
// deployment scripts' generated tokens can contain.
const (
	syntheticAdminToken = "SYNTHETIC+admin/token=Qx7wz9"
	syntheticZitiPwd    = "SYNTHETIC-ziti-password-4hJ2"
	syntheticDbPassword = "SYNTHETIC-db-password-8kL1"
)

// requireTools fails the test when a tool the scripts under test need is missing. the tests build only on linux,
// where the integration workflow runs.
func requireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("'%s' is required: %s", tool, oneLine(err.Error()))
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		copyFile(t, path, filepath.Join(dst, rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

type result struct {
	status int
	output string
	masks  []string // values the step registered for masking, when it ran as on a runner
}

// run executes a command in its own process group and fails the test if any process in that group outlives it.
// such a leftover is killed through the group, which holds only processes this test started. the output is kept for
// the test's assertions and shown, made inert, only if the test fails.
func run(t *testing.T, dir string, env []string, timeout time.Duration, name string, args ...string) result {
	t.Helper()
	var out bytes.Buffer
	status, finished := execute(t, dir, env, timeout, &out, &out, name, args...)
	if !finished {
		t.Fatalf("'%s' did not finish within %s; its output:\n%s", name, timeout, inert(out.String()))
	}
	logOnFailure(t, fmt.Sprintf("'%s' exited with status %d; its output", name, status), out.String())
	return result{status: status, output: out.String()}
}

// execute runs a command as run does, with its standard output and error going where given. it returns the exit
// status, and false if the command was killed for running past the timeout.
func execute(t *testing.T, dir string, env []string, timeout time.Duration, stdout, stderr io.Writer, name string, args ...string) (int, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	pgid := cmd.Process.Pid
	if syscall.Kill(-pgid, 0) == nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		t.Errorf("processes started by '%s' outlived it", name)
	}
	if ctx.Err() != nil {
		return -1, false
	}
	status := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		status = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("unable to run '%s': %s", name, oneLine(err.Error()))
	}
	return status, true
}

// assertNoSecrets fails the test if the output contains any synthetic credential. the message names the runner line
// and not the credential; a failing test shows the output it came from (logOnFailure).
func assertNoSecrets(t *testing.T, output string) {
	t.Helper()
	for i, line := range runnerLines(output) {
		for _, secret := range []string{syntheticAdminToken, syntheticZitiPwd, syntheticDbPassword} {
			if strings.Contains(line, secret) {
				t.Errorf("output line %d contains a synthetic credential", i+1)
			}
		}
	}
}

// assertContains fails the test for each want the output lacks; a failing test shows the output it came from
// (logOnFailure)
func assertContains(t *testing.T, output string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(output, want) {
			t.Errorf("output lacks '%s'", oneLine(want))
		}
	}
}

// the test log reaches a GitHub runner as step output: ci-build.yml runs 'go test -v', so every line the tests log,
// including the captured output of the scripts they run, is read by the runner as it reads any step's output. the
// helpers below model that reading after actions/runner: process output is split into lines by StreamReader.ReadLine,
// at LF, CR and CRLF; a line is a command when, after leading whitespace, it starts with '::' and names a registered
// command before a second '::' (ActionCommand.TryParseV2), or when it holds '##[' anywhere, followed by a registered
// command name and a ']' (ActionCommand.TryParse). a recognized command is acted on and not shown.

// runnerCommands are the commands a runner registers
var runnerCommands = map[string]bool{"stop-commands": true, "set-env": true, "add-path": true, "set-output": true,
	"save-state": true, "add-mask": true, "add-matcher": true, "remove-matcher": true, "debug": true, "warning": true,
	"error": true, "notice": true, "group": true, "endgroup": true, "echo": true}

var runnerLineBreak = regexp.MustCompile("\r\n|\r|\n")

// runnerLines splits text into the lines a runner reads. a final line break ends the last line and adds none.
func runnerLines(s string) []string {
	lines := runnerLineBreak.Split(s, -1)
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// runnerCommand returns the name of the workflow command a runner would take the line for, or "" for output
func runnerCommand(line string) string {
	if s := strings.TrimLeftFunc(line, unicode.IsSpace); strings.HasPrefix(s, "::") {
		if end := strings.Index(s[2:], "::"); end >= 0 {
			if name := strings.ToLower(strings.SplitN(s[2:2+end], " ", 2)[0]); runnerCommands[name] {
				return name
			}
		}
	}
	// the runner reads the first '##[' alone; every one is checked here, so that the check is no weaker
	for rest := line; ; {
		i := strings.Index(rest, "##[")
		if i < 0 {
			return ""
		}
		rest = rest[i+3:]
		if j := strings.Index(rest, "]"); j >= 0 {
			if name := strings.ToLower(strings.SplitN(rest[:j], " ", 2)[0]); runnerCommands[name] {
				return name
			}
		}
	}
}

// defuse writes every '##[' as '##[\', as the runner itself defuses its own markers in step output: what follows is
// then no registered command name
func defuse(s string) string { return strings.ReplaceAll(s, "##[", "##[\\") }

// visible returns s with control characters other than tab shown as Go escapes, so that it holds no line break
func visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r != '\t' && (r < 0x20 || r == 0x7f):
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// syntheticValue matches every synthetic credential the fixtures produce
var syntheticValue = regexp.MustCompile(regexp.QuoteMeta(syntheticAdminToken) + "|" + regexp.QuoteMeta(syntheticZitiPwd) +
	"|" + regexp.QuoteMeta(syntheticDbPassword) + "|" + secretMarker + "[A-Za-z0-9+/=._-]*")

// oneLine returns a value for a single line of the test log: on one runner line, no workflow command wherever the
// line puts it, and with any synthetic credential replaced, so that the log, which no runner masks for these values,
// shows none; a failing assertion names the line instead
func oneLine(s string) string {
	return defuse(visible(syntheticValue.ReplaceAllString(s, "[synthetic credential]")))
}

// inert returns captured output for the test log: each line a runner would read is shown on its own line, prefixed
// '    | ', so that no line starts with '::' however it is indented, with control characters shown as escapes and
// every '##[' defused
func inert(s string) string {
	if s == "" {
		return "    (no output)"
	}
	var b strings.Builder
	for i, line := range runnerLines(s) {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("    | " + oneLine(line))
	}
	return b.String()
}

// showOutput is set in the package's own check of its log (TestTestLogIsInert), which runs the tests again with every
// captured output shown, as if each had failed
var showOutput = os.Getenv("ITW_SHOW_OUTPUT") == "1"

// logOnFailure shows captured output, made inert, at the end of the test if the test has failed, and nothing if it
// passes
func logOnFailure(t *testing.T, label, output string) {
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() || showOutput {
			t.Logf("%s:\n%s", label, inert(output))
		}
	})
}

// pathWith returns a PATH that puts dirs first, then the directories holding python3 and the system tools.
func pathWith(t *testing.T, dirs ...string) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(append(dirs, filepath.Dir(python), "/usr/bin", "/bin"), string(os.PathListSeparator))
}
