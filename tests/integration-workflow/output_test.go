//go:build linux

package integrationworkflow

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"
)

// hostileOutput is what a captured command may print: workflow commands at the start of a line, indented, after a
// carriage return, in the legacy form inside a line and on an unterminated last line, with CRLF endings, an escape
// sequence and synthetic credentials
const hostileOutput = "::error::SYNTHPROBE an error annotation\n" +
	"        ::warning::SYNTHPROBE indented as t.Logf indents\n" +
	"::add-mask::" + syntheticAdminToken + "\n" +
	"progress 50%\r::error::SYNTHPROBE after a carriage return\r\n" +
	"text with a legacy ##[error]SYNTHPROBE command inside\n" +
	"\x1b[31mcolored\x1b[0m " + secretMarker + "probe\n" +
	"::stop-commands::SYNTHPROBE\n" +
	"::error::SYNTHPROBE an unterminated last line"

// hostileCommands is the command a runner would take each line of hostileOutput for
var hostileCommands = []string{"error", "warning", "add-mask", "", "error", "error", "", "stop-commands", "error"}

// TestOutputProbe checks the output sanitizers against hostileOutput: the runner model finds each command in it, and
// what the test log would show of it holds none, and no credential. TestTestLogIsInert also runs it in a child with
// ITW_OUTPUT_PROBE=fail, where it fails on purpose through every failure path of the test log.
func TestOutputProbe(t *testing.T) {
	switch mode := os.Getenv("ITW_OUTPUT_PROBE"); mode {
	case "fail":
		failingProbe(t)
		return
	case "":
	default:
		t.Fatalf("ITW_OUTPUT_PROBE is '%s', want 'fail' or nothing", oneLine(mode))
	}
	lines := runnerLines(hostileOutput)
	if len(lines) != len(hostileCommands) {
		t.Fatalf("the runner model reads %d lines of the hostile output, want %d", len(lines), len(hostileCommands))
	}
	for i, line := range lines {
		if got := runnerCommand(line); got != hostileCommands[i] {
			t.Errorf("the runner model reads hostile line %d as the command '%s', want '%s'", i+1, got, hostileCommands[i])
		}
	}
	if single := oneLine(hostileOutput); len(runnerLines(single)) != 1 {
		t.Errorf("a message value spans %d lines", len(runnerLines(single)))
	}
	// a message shows a value through oneLine quoted, at its start or after its text, never bare at the start of a line
	shownAs := map[string]string{
		"inert":                     inert(hostileOutput),
		"a quoted value":            "'" + oneLine(hostileOutput) + "'",
		"a value after the message": "        output lacks '" + oneLine(hostileOutput) + "'",
	}
	for name, shown := range shownAs {
		got := runnerLines(shown)
		if name == "inert" && len(got) != len(hostileCommands) {
			t.Errorf("inert shows %d lines, want %d", len(got), len(hostileCommands))
		}
		for i, line := range got {
			if command := runnerCommand(line); command != "" {
				t.Errorf("'%s' line %d acts as the workflow command '%s'", name, i+1, command)
			}
			if syntheticValue.MatchString(line) {
				t.Errorf("'%s' line %d shows a synthetic credential", name, i+1)
			}
		}
	}
}

// failingProbe fails through the test log's assertion, dump and timeout paths, with hostileOutput as the captured output
func failingProbe(t *testing.T) {
	requireTools(t, "bash")
	printArg := `printf '%s' "$1"`
	t.Run("assertions", func(t *testing.T) {
		res := run(t, t.TempDir(), []string{"PATH=" + pathWith(t)}, 30*time.Second, "bash", "-c", printArg, "probe", hostileOutput)
		assertContains(t, res.output, "absent\r::error::SYNTHPROBE in a want")
		assertNoSecrets(t, res.output)
		checkDeployOutput(t, hostileOutput, hostileOutput, false, nil)
		t.Errorf("a value in a message: '%s'", oneLine(hostileOutput))
	})
	t.Run("timeout", func(t *testing.T) {
		run(t, t.TempDir(), []string{"PATH=" + pathWith(t)}, 2*time.Second, "bash", "-c", printArg+"; exec sleep 30", "probe", hostileOutput)
	})
}

// the test log is safe for the runner that reads it: ci-build.yml runs 'go test -v', so the runner reads this package's
// log as step output. the package runs again in a child, with every captured output shown as if each test had failed,
// as a passing run with output hidden, and with the probe failing on purpose; no line of any of these logs may be one
// the runner would act on, or show a synthetic credential. ITW_SHOW_OUTPUT and ITW_OUTPUT_PROBE configure the
// children alone: each child's are set here, whatever this run's are, and this check runs whatever they are.
func TestTestLogIsInert(t *testing.T) {
	// no child selects this test; one that does would recurse, so it fails rather than passes
	if os.Getenv(logChild) != "" {
		t.Fatalf("TestTestLogIsInert ran in its own child run")
	}
	child := func(t *testing.T, settings []string, args ...string) (int, string) {
		t.Helper()
		// the package's tests find their testdata and the repository from the package directory, as go test runs them
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		env := []string{logChild + "=1"}
		for _, v := range os.Environ() {
			if !strings.HasPrefix(v, "ITW_") {
				env = append(env, v)
			}
		}
		var out bytes.Buffer
		status, finished := execute(t, dir, append(env, settings...), 8*time.Minute, &out, &out, os.Args[0],
			append([]string{"-test.v", "-test.count=1"}, args...)...)
		lines := runnerLines(out.String())
		logOnFailure(t, "the child run's last lines", strings.Join(lines[max(0, len(lines)-40):], "\n"))
		if !finished {
			t.Fatalf("the child test run did not finish")
		}
		return status, out.String()
	}
	inertLog := func(t *testing.T, log string) {
		t.Helper()
		for i, line := range runnerLines(log) {
			if command := runnerCommand(line); command != "" {
				t.Errorf("log line %d acts as the workflow command '%s': '%s'", i+1, command, oneLine(line))
			}
			if syntheticValue.MatchString(line) {
				t.Errorf("log line %d shows a synthetic credential", i+1)
			}
		}
	}

	t.Run("every captured output, shown", func(t *testing.T) {
		status, log := child(t, []string{"ITW_SHOW_OUTPUT=1"}, "-test.skip=^TestTestLogIsInert$")
		if status != 0 {
			t.Errorf("the child run exited with status %d", status)
		}
		inertLog(t, log)
		// the fakes' workflow commands, the steps' own error annotations and a mask registration reached the log, inert.
		// the fakes' legacy command arrives defused once by the deployment scripts and again by the log.
		assertContains(t, log, "    | ::warning::SYNTHCOMMAND", "    | ::error::", "    | ::add-mask::[synthetic credential]",
			"    | progress 50%", `##[\\warning]SYNTHCOMMAND`)
	})
	// a passing test shows none of what it captured: TestDeploymentRedaction captures output in every subtest
	t.Run("a passing run shows no captured output", func(t *testing.T) {
		status, log := child(t, []string{"ITW_SHOW_OUTPUT=0"}, "-test.run=^TestDeploymentRedaction$")
		if status != 0 || !strings.Contains(log, "--- PASS: TestDeploymentRedaction") {
			t.Errorf("the child run exited with status %d", status)
		}
		inertLog(t, log)
		for i, line := range runnerLines(log) {
			if strings.Contains(line, "    | ") || strings.Contains(line, "(no output)") {
				t.Errorf("log line %d shows captured output", i+1)
				break
			}
		}
	})
	t.Run("deliberately failing diagnostics", func(t *testing.T) {
		status, log := child(t, []string{"ITW_OUTPUT_PROBE=fail"}, "-test.run=^TestOutputProbe$")
		if status == 0 || !strings.Contains(log, "--- FAIL: TestOutputProbe/assertions") ||
			!strings.Contains(log, "--- FAIL: TestOutputProbe/timeout") {
			t.Errorf("the probe did not fail as intended: status %d", status)
		}
		inertLog(t, log)
		// the testing package indents a message's further lines, so each want stays on one line
		assertContains(t, log,
			`output lacks 'absent\r::error::SYNTHPROBE in a want'`,
			"output line 3 contains a synthetic credential",
			"standard output line 1 acts as the workflow command 'error'",
			"standard output line 2 acts as the workflow command 'warning'",
			"standard output line 3 registers a mask outside a runner",
			"standard output line 5 acts as the workflow command 'error'",
			"standard output line 6 acts as the workflow command 'error'",
			"standard output line 8 acts as the workflow command 'stop-commands'",
			"standard output line 9 acts as the workflow command 'error'",
			"standard error line 7 prints a credential",
			`a value in a message: '::error::SYNTHPROBE an error annotation\n`,
			"did not finish within 2s; its output:",
			"    | ::error::SYNTHPROBE an error annotation",
			"    |         ::warning::SYNTHPROBE indented as t.Logf indents",
			"    | progress 50%",
			"    | ::error::SYNTHPROBE after a carriage return",
			`    | text with a legacy ##[\error]SYNTHPROBE command inside`,
			`    | \x1b[31mcolored\x1b[0m [synthetic credential]`,
			"    | ::stop-commands::SYNTHPROBE",
			"    | ::error::SYNTHPROBE an unterminated last line")
	})
}

// logChild marks the child runs of TestTestLogIsInert
const logChild = "ITW_LOG_CHILD"
