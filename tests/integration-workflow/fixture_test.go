//go:build linux

package integrationworkflow

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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
			t.Fatalf("'%s' is required: %v", tool, err)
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
// such a leftover is killed through the group, which holds only processes this test started.
func run(t *testing.T, dir string, env []string, timeout time.Duration, name string, args ...string) result {
	t.Helper()
	var out bytes.Buffer
	status, finished := execute(t, dir, env, timeout, &out, &out, name, args...)
	if !finished {
		t.Fatalf("'%s' did not finish within %s:\n%s", name, timeout, out.String())
	}
	t.Logf("'%s' exited with status %d:\n%s", name, status, out.String())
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
		t.Fatalf("unable to run '%s': %v", name, err)
	}
	return status, true
}

// assertNoSecrets fails the test if the output contains any synthetic credential.
func assertNoSecrets(t *testing.T, output string) {
	t.Helper()
	for _, secret := range []string{syntheticAdminToken, syntheticZitiPwd, syntheticDbPassword} {
		if strings.Contains(output, secret) {
			t.Errorf("output contains a synthetic credential:\n%s", output)
		}
	}
}

func assertContains(t *testing.T, output string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(output, want) {
			t.Errorf("output lacks '%s':\n%s", want, output)
		}
	}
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
