//go:build linux

package integrationworkflow

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/zrok/v2/controller/config"
)

// the account scenario step: tests/account-scenario/dangerous.linux.bash, run as the Linux job runs it, with its two
// host paths pointed into the test's own root, and sudo, systemctl, journalctl and go as fakes from
// testdata/accounts/bin. openssl is real: the test checks that the certificate it issues is one the scenario's sink
// can present and the controller, given only the authority, can verify.

const accountStepName = "Run account and mail scenarios"

type accountRepo struct {
	dir, root, etc, dropins, state, runnerTemp, summary string
	fakes                                               hostFakes
}

func newAccountRepo(t *testing.T) *accountRepo {
	t.Helper()
	tmp := t.TempDir()
	r := &accountRepo{
		dir:        filepath.Join(tmp, "repo"),
		root:       tmp,
		etc:        filepath.Join(tmp, "etc", "zrok2"),
		dropins:    filepath.Join(tmp, "systemd"),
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
	script, err := os.ReadFile(filepath.Join(root, "tests", "account-scenario", "dangerous.linux.bash"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(script)
	for from, to := range map[string]string{
		"ZROK2_ETC=/etc/zrok2\n": "ZROK2_ETC=" + r.etc + "\n",
		"DROPIN_DIR=/etc/systemd/system/zrok2-controller.service.d\n": "DROPIN_DIR=" + r.dropins + "\n",
	} {
		if n := strings.Count(content, from); n != 1 {
			t.Fatalf("the script has %d lines '%s', not 1; this test rewrites it", n, strings.TrimSpace(from))
		}
		content = strings.Replace(content, from, to, 1)
	}
	writeFile(t, filepath.Join(r.dir, "tests", "account-scenario", "dangerous.linux.bash"), content, 0o755)
	copyFile(t, filepath.Join(root, "tests", "integration-workflow", "check-results.py"),
		filepath.Join(r.dir, "tests", "integration-workflow", "check-results.py"))
	writeFile(t, filepath.Join(r.etc, "ctrl.yml"), ctrlConfig("    - "+syntheticAdminToken+"\n")+
		"\ninvites:\n  invites_open: false\n\nlimits:\n  enforcing: false\n\nendpoint:\n  host: 0.0.0.0\n  port: 18080\n", 0o640)

	fakes, err := filepath.Abs(filepath.Join("testdata", "accounts", "bin"))
	if err != nil {
		t.Fatal(err)
	}
	approved := filepath.Join(tmp, "approved")
	utilities := map[string]string{}
	for _, u := range append(slices.Clone(approvedUtilities), "openssl", "install", "date") {
		utilities[u] = ""
	}
	linkCommands(t, approved, utilities)
	r.fakes = hostFakes{dir: fakes, approved: []string{approved}, commands: []string{"sudo", "systemctl", "journalctl", "go"}}
	return r
}

type accountRun struct {
	status int
	output string
	masks  []string
}

// run runs the workflow step's script with the step's environment, or the script itself with args when given; an
// empty override removes the variable
func (r *accountRepo) run(t *testing.T, overrides map[string]string, args ...string) accountRun {
	t.Helper()
	step := loadStep(t, "linux-deploy", accountStepName)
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
			continue
		}
		vars[k] = v
	}
	var env []string
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	script := filepath.Join(t.TempDir(), "step.sh")
	writeFile(t, script, step.Run, 0o644)
	command := []string{"-e", script}
	if len(args) > 0 {
		command = append([]string{filepath.Join(r.dir, "tests", "account-scenario", "dangerous.linux.bash")}, args...)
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
	return accountRun{status: status, output: view, masks: masks}
}

// given returns what the fake go was given, by variable
func (r *accountRepo) given(t *testing.T) map[string]string {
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

func (r *accountRepo) calls(t *testing.T) string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(r.state, "calls"))
	return string(data)
}

// leftBehind fails the test if the drop-in or the step's temporary directory remains
func (r *accountRepo) leftBehind(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(r.dropins, "account-scenario.conf")); err == nil {
		t.Error("the drop-in remains")
	}
	if left, _ := filepath.Glob(filepath.Join(r.runnerTemp, "account-scenario.??????")); len(left) > 0 {
		t.Errorf("the temporary directory remains: '%s'", strings.Join(left, "', '"))
	}
}

// noCredentials fails the test if the output or step summary shows a generated password, the instance's admin
// secret, or the registration token in the fake journal
func (r *accountRepo) noCredentials(t *testing.T, res accountRun) {
	t.Helper()
	assertNoSecrets(t, res.output)
	summary, _ := os.ReadFile(r.summary)
	for name, value := range r.given(t) {
		if strings.HasSuffix(name, "PASSWORD") && value != "" {
			if strings.Contains(res.output, value) || strings.Contains(string(summary), value) {
				t.Errorf("'%s' is visible", name)
			}
		}
	}
	for _, s := range []string{"SYNTHSECRET", syntheticAdminToken} {
		if strings.Contains(res.output, s) || strings.Contains(string(summary), s) {
			t.Errorf("a credential of the fixtures is visible")
		}
	}
}

func TestAccountScenarioStepPlacement(t *testing.T) {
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
	if !(at("Run Go SDK integration tests") < at(accountStepName) && at(accountStepName) < at("Inventory the controller")) {
		t.Errorf("'%s' does not run after the Go SDK tests and before the inventory: '%s'", accountStepName, strings.Join(names, "', '"))
	}
	if s := loadStep(t, "linux-deploy", accountStepName); s.If != "" {
		t.Errorf("'%s' runs '%s', not only after every earlier step passed", accountStepName, s.If)
	}
}

func TestAccountScenarioStep(t *testing.T) {
	requireTools(t, "bash", "python3", "openssl", "awk", "install")

	t.Run("passes, with the controller configured and the drop-in removed", func(t *testing.T) {
		t.Parallel()
		r := newAccountRepo(t)
		res := r.run(t, nil)
		if res.status != 0 {
			t.Fatalf("status %d", res.status)
		}
		assertContains(t, res.output, "integration results: PASSED", "account scenario: PASSED",
			"the controller restarted with mail to '127.0.0.1:2587'", "what the scenario observed:",
			"    | TestAccountScenario/bandwidth_warning: the warning reports received '12.3 kB'")
		r.noCredentials(t, res)
		r.leftBehind(t)

		got := r.given(t)
		if !strings.Contains(got["args"], "test ./tests/account-scenario/ -run ^TestAccountScenario$") || !strings.Contains(got["args"], "-json") {
			t.Errorf("go was run as '%s'", oneLine(got["args"]))
		}
		if got["dropin"] != "present" || got["ca_key"] != "absent" {
			t.Errorf("while the scenario ran, the drop-in was %s and the authority's key %s", got["dropin"], got["ca_key"])
		}
		for _, name := range []string{"ZROK2_API_ENDPOINT", "ZROK2_FRONTEND_PORT", "ZROK2_ACCOUNTS_NAMESPACE", "ZROK2_ACCOUNTS_SMTP_ADDRESS",
			"ZROK2_ACCOUNTS_SMTP_USERNAME", "ZROK2_ACCOUNTS_SMTP_PASSWORD", "ZROK2_ACCOUNTS_SMTP_CA", "ZROK2_ACCOUNTS_SMTP_CERT",
			"ZROK2_ACCOUNTS_SMTP_KEY", "ZROK2_ACCOUNTS_MAIL_FROM", "ZROK2_ACCOUNTS_PASSWORD", "ZROK2_ACCOUNTS_NEW_PASSWORD",
			"ZROK2_ACCOUNTS_WARNING_BYTES", "ZROK2_ACCOUNTS_WARNING_PERIOD", "ZROK2_ACCOUNTS_REPORT"} {
			if got[name] == "" {
				t.Errorf("the scenario was not given '%s'", name)
			}
		}
		if got["ZROK2_ACCOUNTS_PASSWORD"] == got["ZROK2_ACCOUNTS_NEW_PASSWORD"] {
			t.Error("the two account passwords are the same")
		}

		// the controller restarted with the scenario's configuration and a drop-in trusting the installed authority
		dropin, err := os.ReadFile(filepath.Join(r.state, "dropin.at-restart"))
		if err != nil {
			t.Fatalf("the controller restarted without the drop-in: %v", err)
		}
		installedCA := filepath.Join(r.etc, "account-scenario-ca.pem")
		if want := "[Service]\nEnvironment=SSL_CERT_FILE=" + installedCA + "\n"; string(dropin) != want {
			t.Errorf("the drop-in is '%s'", oneLine(string(dropin)))
		}
		if info, err := os.Stat(installedCA); err != nil || info.Mode().Perm() != 0o644 {
			t.Errorf("the authority is not installed readable to the controller: %v", err)
		}
		cfg, err := config.LoadConfig(filepath.Join(r.state, "ctrl.yml.at-restart"))
		if err != nil {
			t.Fatalf("the controller cannot load the configuration it restarted with: %v", err)
		}
		if cfg.Email == nil || cfg.Email.Host != "127.0.0.1" || cfg.Email.Port != 2587 ||
			cfg.Email.Password != got["ZROK2_ACCOUNTS_SMTP_PASSWORD"] || cfg.Invites == nil || !cfg.Invites.InvitesOpen ||
			cfg.Limits == nil || !cfg.Limits.Enforcing || cfg.Admin == nil || len(cfg.Admin.Secrets) != 1 || cfg.Admin.Secrets[0] != syntheticAdminToken {
			t.Error("the controller restarted without the scenario's mail, invitations and limits, or without its own admin secret")
		}
		if info, err := os.Stat(filepath.Join(r.etc, "ctrl.yml")); err != nil || info.Mode().Perm() != 0o640 {
			t.Errorf("the configuration's mode changed: %v", err)
		}

		// the sink's certificate, verified as the controller verifies it, against the installed authority alone
		cert, err := tls.LoadX509KeyPair(filepath.Join(r.state, "server.pem"), filepath.Join(r.state, "server.key"))
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		caPEM, err := os.ReadFile(installedCA)
		if err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode(caPEM)
		if block == nil {
			t.Fatal("the installed authority holds no certificate")
		}
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		roots.AddCert(ca)
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "127.0.0.1", Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
			t.Errorf("the sink's certificate does not verify against the installed authority: %v", err)
		}

		calls := r.calls(t)
		reload, restart := strings.Index(calls, "systemctl daemon-reload"), strings.Index(calls, "systemctl restart zrok2-controller")
		if reload < 0 || restart < reload || strings.Count(calls, "systemctl daemon-reload") < 2 {
			t.Errorf("systemd was not reloaded before the restart and after the drop-in's removal:\n%s", inert(calls))
		}
	})

	t.Run("masks every generated password on a runner", func(t *testing.T) {
		t.Parallel()
		r := newAccountRepo(t)
		res := r.run(t, map[string]string{"GITHUB_ACTIONS": "true"})
		if res.status != 0 {
			t.Fatalf("status %d", res.status)
		}
		got := r.given(t)
		for _, name := range []string{"ZROK2_ACCOUNTS_SMTP_PASSWORD", "ZROK2_ACCOUNTS_PASSWORD", "ZROK2_ACCOUNTS_NEW_PASSWORD"} {
			if !slices.Contains(res.masks, got[name]) {
				t.Errorf("'%s' was not registered for masking", name)
			}
		}
		r.noCredentials(t, res)
	})

	t.Run("a failed scenario fails, showing only safe controller lines", func(t *testing.T) {
		t.Parallel()
		r := newAccountRepo(t)
		res := r.run(t, map[string]string{"FAKE_GO": "fail"})
		if res.status == 0 {
			t.Fatal("the step passed")
		}
		assertContains(t, res.output, "integration results: FAILED", "account scenario: FAILED", "ActiveState=active",
			"x509: certificate signed by unknown authority", `##[\error]a mail error`, "what the scenario observed:")
		for _, unwanted := range []string{"has registration token", "received login request"} {
			if strings.Contains(res.output, unwanted) {
				t.Errorf("the output shows the journal line '%s'", unwanted)
			}
		}
		r.noCredentials(t, res)
		r.leftBehind(t)
	})

	t.Run("a skipped scenario fails", func(t *testing.T) {
		t.Parallel()
		r := newAccountRepo(t)
		res := r.run(t, map[string]string{"FAKE_GO": "skip-all"})
		if res.status == 0 {
			t.Fatal("the step passed")
		}
		assertContains(t, res.output, "skipped", "account scenario: FAILED")
		r.leftBehind(t)
	})

	t.Run("a controller that does not restart fails before the scenario", func(t *testing.T) {
		t.Parallel()
		r := newAccountRepo(t)
		res := r.run(t, map[string]string{"FAKE_FAIL": "restart"})
		if res.status == 0 {
			t.Fatal("the step passed")
		}
		assertContains(t, res.output, "restarting the controller failed", "ActiveState=")
		if r.given(t) != nil {
			t.Error("the scenario ran")
		}
		r.noCredentials(t, res)
		r.leftBehind(t)
	})

	t.Run("refuses without the frontend port, changing nothing", func(t *testing.T) {
		t.Parallel()
		r := newAccountRepo(t)
		before, err := os.ReadFile(filepath.Join(r.etc, "ctrl.yml"))
		if err != nil {
			t.Fatal(err)
		}
		res := r.run(t, map[string]string{"ZROK2_FRONTEND_PORT": ""})
		if res.status == 0 {
			t.Fatal("the step passed")
		}
		assertContains(t, res.output, "ZROK2_FRONTEND_PORT must name the public frontend port of the instance")
		if calls := r.calls(t); calls != "" {
			t.Errorf("it ran:\n%s", inert(calls))
		}
		if r.given(t) != nil {
			t.Error("the scenario ran")
		}
		after, _ := os.ReadFile(filepath.Join(r.etc, "ctrl.yml"))
		if !bytes.Equal(before, after) {
			t.Error("the configuration changed")
		}
		r.leftBehind(t)
	})

	t.Run("refuses without --disposable-instance, changing nothing", func(t *testing.T) {
		t.Parallel()
		r := newAccountRepo(t)
		before, err := os.ReadFile(filepath.Join(r.etc, "ctrl.yml"))
		if err != nil {
			t.Fatal(err)
		}
		res := r.run(t, nil, "--keep")
		if res.status != 2 {
			t.Fatalf("status %d, not 2", res.status)
		}
		assertContains(t, res.output, "run it only against a disposable instance")
		if calls := r.calls(t); calls != "" {
			t.Errorf("it ran:\n%s", inert(calls))
		}
		after, _ := os.ReadFile(filepath.Join(r.etc, "ctrl.yml"))
		if !bytes.Equal(before, after) {
			t.Error("the configuration changed")
		}
	})
}
