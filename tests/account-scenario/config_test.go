//go:build linux

package accountscenario

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/openziti/zrok/v2/controller/config"
	"github.com/openziti/zrok/v2/controller/emailUi"
	"github.com/openziti/zrok/v2/controller/limits"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test source")
	}
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// renderBootstrapConfig renders the controller configuration zrok2-bootstrap.bash writes, from its own heredoc, with
// synthetic values for a PostgreSQL store and no TLS. nounset makes a variable the template comes to use and this
// test does not give fail the render.
func renderBootstrapConfig(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "nfpm", "zrok2-bootstrap.bash"))
	if err != nil {
		t.Fatal(err)
	}
	const open = "cat > \"$CTRL_CONFIG\" <<CTRLEOF\n"
	_, rest, ok := strings.Cut(string(src), open)
	if !ok {
		t.Fatalf("zrok2-bootstrap.bash no longer writes the configuration with '%v'", strings.TrimSpace(open))
	}
	body, _, ok := strings.Cut(rest, "\nCTRLEOF\n")
	if !ok {
		t.Fatal("zrok2-bootstrap.bash's configuration heredoc has no end")
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", "-c", "set -o nounset\ncat <<CTRLEOF\n"+body+"\nCTRLEOF\n")
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"ZROK2_ADMIN_TOKEN=synthetic-admin-secret",
		"FABRIC_USAGE_PATH=/var/lib/ziti-controller/fabric-usage.json",
		"ZROK2_AMQP_URL=amqp://guest:guest@127.0.0.1:5672",
		"ZROK2_CTRL_PORT=18080",
		"ZROK2_TLS_CERT=",
		"ZROK2_TLS_KEY=",
		"ZROK2_INFLUX_URL=http://127.0.0.1:8086",
		"ZROK2_INFLUX_BUCKET=zrok",
		"ZROK2_INFLUX_ORG=zrok",
		"ZROK2_INFLUX_TOKEN=synthetic-influx-token",
		"ZROK2_INFLUX_PASSWORD=synthetic-influx-password",
		"ZROK2_API_ENDPOINT=http://127.0.0.1:18080",
		"store_section=store:\n  path: \"host=127.0.0.1 user=zrok2 password=synthetic dbname=zrok2\"\n  type: \"postgres\"\n  enable_locking: true",
		"ZITI_API_ENDPOINT=https://127.0.0.1:1280",
		"ZITI_ADMIN_USER=admin",
		"ZITI_ADMIN_PASSWORD=synthetic-ziti-password",
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rendering the bootstrap's configuration: %v", err)
	}
	return string(out)
}

func renderScenarioConfig(t *testing.T, in, smtpPassword string) string {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(t), "tests", "account-scenario", "dangerous.linux.bash"), "--render-config")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "ZROK2_ACCOUNTS_SMTP_PASSWORD=" + smtpPassword}
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rendering the scenario's configuration: %v", err)
	}
	return string(out)
}

func loadConfig(t *testing.T, content string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ctrl.yml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatalf("the controller cannot load the configuration: %v", err)
	}
	return cfg
}

// the configuration dangerous.linux.bash installs is the bootstrap's, as the controller loads it, with the mail sink,
// open invitations and the warning-only bandwidth limit, and with everything else unchanged
func TestScenarioConfigurationOfTheBootstrapConfiguration(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available")
	}
	const smtpPassword = "0123456789abcdef0123456789abcdef0123456789abcdef"
	original := renderBootstrapConfig(t)
	rendered := renderScenarioConfig(t, original, smtpPassword)
	before, after := loadConfig(t, original), loadConfig(t, rendered)

	if before.Email != nil || before.Invites == nil || before.Invites.InvitesOpen || before.Limits == nil || before.Limits.Enforcing {
		t.Fatal("the bootstrap's configuration already sends mail, opens invitations or enforces limits; this test no longer shows the scenario's change")
	}

	wantEmail := &emailUi.Config{Host: "127.0.0.1", Port: 2587, Username: "account-scenario", Password: smtpPassword,
		From: "zrok <account-scenario@zrok.internal>"}
	if !reflect.DeepEqual(after.Email, wantEmail) {
		t.Errorf("email is %+v, not %+v", after.Email, wantEmail)
	}
	if after.Invites == nil || !after.Invites.InvitesOpen || after.Invites.TokenStrategy != "" {
		t.Errorf("invitations are %+v, not open without an invite token", after.Invites)
	}
	l := after.Limits
	unlimited := &limits.Bandwidth{Rx: -1, Tx: -1, Total: -1}
	switch {
	case l == nil:
		t.Fatal("no limits")
	case !l.Enforcing:
		t.Error("limits are not enforced")
	case l.Environments != -1 || l.Shares != -1 || l.ReservedShares != -1 || l.UniqueNames != -1 || l.ShareFrontends != -1:
		t.Errorf("a resource limit applies: %+v", l)
	case l.Bandwidth == nil || l.Bandwidth.Period != time.Hour:
		t.Errorf("the bandwidth period is not an hour: %+v", l.Bandwidth)
	case !reflect.DeepEqual(l.Bandwidth.Warning, &limits.Bandwidth{Rx: -1, Tx: -1, Total: 1048576}):
		t.Errorf("the warning is %+v, not a total of 1 MiB", l.Bandwidth.Warning)
	case !reflect.DeepEqual(l.Bandwidth.Limit, unlimited):
		t.Errorf("a hard limit applies: %+v", l.Bandwidth.Limit)
	}

	// everything else is the bootstrap's
	b, a := reflect.ValueOf(before).Elem(), reflect.ValueOf(after).Elem()
	for i := 0; i < b.NumField(); i++ {
		switch name := b.Type().Field(i).Name; name {
		case "Email", "Invites", "Limits":
		case "Metrics":
			// the metrics agent's source is loaded into a live object; its kind and InfluxDB stand for it
			if before.Metrics == nil || after.Metrics == nil || before.Metrics.Agent == nil || after.Metrics.Agent == nil ||
				!reflect.DeepEqual(before.Metrics.Influx, after.Metrics.Influx) ||
				reflect.TypeOf(before.Metrics.Agent.Source) != reflect.TypeOf(after.Metrics.Agent.Source) {
				t.Error("the scenario's configuration changes 'Metrics'")
			}
		default:
			if !reflect.DeepEqual(b.Field(i).Interface(), a.Field(i).Interface()) {
				t.Errorf("the scenario's configuration changes '%v'", name)
			}
		}
	}

	// a second run on the same instance replaces the scenario's blocks rather than adding to them
	if again := renderScenarioConfig(t, rendered, smtpPassword); again != rendered {
		t.Error("rendering the scenario's configuration again changes it")
	}
}
