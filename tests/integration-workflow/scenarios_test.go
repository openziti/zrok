//go:build linux

package integrationworkflow

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openziti/zrok/v2/controller/store"
)

// what passing scenarios show, with and without the recovery scenario
var (
	scenariosPassed = []string{"candidate revision", "reports 'v2.0.0-ci [",
		"private access: 'http://127.0.0.1:", "delivered its 262144-byte payload exactly, 4 times",
		"private access: the share", "and its access are released, no longer live in the controller's database",
		"public share: 'http://shr", "named share: 'http://scenario-",
		"metrics: share 'shr1' (environment '101', account '",
		"every share, access, reserved name and environment the scenarios created was released",
		"dangerous.docker.test: scenarios PASSED"}
	recoveryPassed = []string{"recovery: the frontend subscribes as 'zrok2-scenario-frontend' and reconciles every 20s",
		"recovery: the frontend's subscription is interrupted: 0 queues", "its reconnection is refused",
		"retired, with the subscription down",
		"recovery: meanwhile the frontend still maps",
		"recovery: the subscription is restored: 1 queues of the frontend's with 1 consumers",
		"recovery: the full reconciliation dropped the stale mapping",
		"recovery: the moved name: 'http://scenario-",
		"recovery: the retired", "answers as a host the frontend never mapped",
		"recovery: the same frontend and controller processes ran throughout"}
)

func (r *deployRepo) world(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(r.state, "world", path))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// scenariosReleased checks what the scenarios left in the fake world, passed or failed: no environment, access or
// reserved name, no share live, the frontend's broker permissions in place if they were ever cleared, and every zrok2
// child stopped, so that nothing of theirs was signalled to stop and still runs
func scenariosReleased(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	for _, kind := range []string{"envs", "accesses", "names"} {
		if left := r.world(t, kind); len(left) > 0 {
			t.Errorf("the scenarios left '%s' behind: %v", kind, left)
		}
	}
	for _, token := range r.world(t, "shares") {
		data, err := os.ReadFile(filepath.Join(r.state, "world", "shares", token))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "state=released\n") {
			t.Errorf("the share '%s' is still live", token)
		}
	}
	world := filepath.Join(r.state, "world")
	if _, err := os.Stat(filepath.Join(world, "was-cleared")); err == nil {
		if _, err := os.Stat(filepath.Join(world, "permitted")); err != nil {
			t.Errorf("the frontend's broker permissions were cleared and not restored")
		}
	}
	if strings.Contains(res.stderr, "did not stop within its bound") {
		t.Errorf("a child was killed rather than stopped")
	}
}

// scenariosFailed checks a failed run: it says so, and released everything all the same
func scenariosFailed(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	assertContains(t, res.stderr, "dangerous.docker.test: scenarios FAILED")
	assertContains(t, r.summaryText(t), "**The end-to-end scenarios failed.**")
	scenariosReleased(t, r, res)
}

func scenarioArgs(recovery bool) func(r *deployRepo) []string {
	return func(r *deployRepo) []string {
		args := []string{"--scenarios", "--expected-revision", r.head}
		if recovery {
			args = append(args, "--recovery")
		}
		return args
	}
}

// the end-to-end scenarios on a kept stack, against the fake world: what each scenario must see to pass, and the
// incorrect deliveries, unattributed usage and incomplete recoveries that must fail it, each of which still releases
// everything the scenarios created
func TestDockerScenarios(t *testing.T) {
	requireTools(t, "bash", "git", "tar", "sha256sum", "sed", "grep", "sort", "awk")
	keep := keptDocker("")
	plain, recovery := scenarioArgs(false), scenarioArgs(true)
	runDeployCases(t, dockerScript, []deployCase{
		{name: "scenarios", argsFor: plain, runner: true, pass: true, before: keep,
			wants:   append(scenariosPassed, "the recovery scenario is not run: it takes --recovery"),
			rejects: []string{"recovery: the frontend subscribes"},
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				scenariosReleased(t, r, res)
				// two accounts, each password and token registered before its use
				wantRegistered(t, res, generated(6), generated(7), accountToken(2), accountToken(3))
				r.wantConsumed(t, map[string]string{"create-account:admin-token": generated(1), "influx-query": generated(4)})
				summary := r.summaryText(t)
				assertContains(t, summary, "- private access: share `shr1` delivered its payload exactly",
					"| `shr2` | 101 | 2 | 1048576 | backend 1101004 and frontend 1153433 bytes, for at least 524288 each |",
					"- recovery: not run (it takes --recovery)")
				// the candidate's binary, not the host's, and every query read-only
				calls := r.calls(t)
				assertContains(t, calls, "docker compose cp zrok2-controller:/usr/local/bin/zrok2 ")
				if strings.Contains(calls, "docker compose restart zrok2-frontend") && strings.Count(calls, "docker compose restart zrok2-frontend") > 1 {
					t.Errorf("the scenarios restarted the frontend without --recovery")
				}
			}},
		{name: "scenarios with recovery", argsFor: recovery, runner: true, pass: true, before: keep,
			wants: append(append([]string{}, scenariosPassed...), recoveryPassed...),
			check: func(t *testing.T, r *deployRepo, res deployRun) {
				scenariosReleased(t, r, res)
				// the broker password, as the script makes it safe for a URL, is registered before its use
				password := strings.NewReplacer("+", "x", "/", "y", "=", "z").Replace(generated(8))
				wantRegistered(t, res, password)
				r.wantConsumed(t, map[string]string{"broker-user-password": password, "frontend-config:broker-password": password})
				log := r.fakeState(t, "world/frontend.log")
				assertContains(t, log, "reconcile dropped mapping 'scenario-", "failed to connect to amqp broker")
			}},

		// incorrect delivery
		{name: "a private access delivering other bytes fails", argsFor: plain, before: keep, fail: "private-corrupt",
			wants:   []string{"private access: 'http://127.0.0.1:8081/payload' answered status 200 with 15 bytes that are not the payload"},
			rejects: []string{"metrics: share"}, check: scenariosFailed},
		{name: "a named share serving another share's payload fails", argsFor: plain, before: keep, fail: "named-misrouted",
			wants:   []string{"named share: 'http://scenario-", "answered status 200 with 262144 bytes that are not the payload"},
			rejects: []string{"metrics: share"}, check: scenariosFailed},
		{name: "an access left on the controller fails", argsFor: plain, before: keep, fail: "access-not-released",
			wants: []string{"holds 1 live accesses of 'scenario-", "not 0"}, check: scenariosFailed},
		{name: "a share left on the controller fails", argsFor: plain, before: keep, fail: "share-not-released",
			wants: []string{"holds the share 'shr1' as 'live', not 'released'"}, check: scenariosFailed},

		// unattributed usage
		{name: "usage of other shares alone fails", argsFor: plain, before: keep, fail: "metrics-unrelated",
			wants: []string{"metrics: share 'shr1': after 24 attempts InfluxDB holds backend 0 and frontend 0 bytes, for at least 524288 each, and 2 rows that are not this share's"},
			check: scenariosFailed},
		{name: "usage attributed to another environment fails", argsFor: plain, before: keep, fail: "metrics-misattributed",
			wants: []string{"metrics: share 'shr1': backend usage attributed to environment '102' and account '2', not the share's environment '101' and account '2'"},
			check: scenariosFailed},
		{name: "a trickle of usage fails", argsFor: plain, before: keep, fail: "metrics-thin",
			wants: []string{"InfluxDB holds backend 100 and frontend 120 bytes, for at least 524288 each"}, check: scenariosFailed},

		// incomplete recovery
		{name: "an interruption the broker does not apply fails", argsFor: recovery, before: keep, fail: "broker-close-ignored",
			wants:   []string{"recovery: the interruption is not confirmed: the broker holds 1 queues of the frontend's with 1 consumers"},
			rejects: []string{"retired, with the subscription down"}, check: scenariosFailed},
		{name: "a removal delivered despite the interruption fails", argsFor: recovery, before: keep, fail: "amqp-leaks",
			wants:   []string{"recovery: the frontend's log shows no full reconciliation dropping 'scenario-"},
			rejects: []string{"the full reconciliation dropped"}, check: scenariosFailed},
		{name: "a frontend that never resubscribes fails", argsFor: recovery, before: keep, fail: "no-reconnect",
			wants: []string{"recovery: the frontend did not resubscribe: the broker holds 0 queues"}, check: scenariosFailed},
		{name: "a frontend that never reconciles fails", argsFor: recovery, before: keep, fail: "no-reconcile",
			wants: []string{"recovery: the frontend's log shows no full reconciliation dropping 'scenario-"}, check: scenariosFailed},
		{name: "a reconciliation that leaves the moved name stale fails", argsFor: recovery, before: keep, fail: "reconcile-drops-only",
			wants: []string{"recovery: the full reconciliation dropped the stale mapping",
				"recovery: the moved name: 'http://scenario-", "answered status 404 with"},
			rejects: []string{"answers as a host the frontend never mapped"}, check: scenariosFailed},
		{name: "a frontend restarted during the scenario fails", argsFor: recovery, before: keep, fail: "frontend-restarts",
			wants: []string{"recovery: the frontend's or the controller's process changed during the scenario"}, check: scenariosFailed},
		{name: "a frontend configuration that cannot be changed fails", argsFor: recovery, before: keep, fail: "frontend-config",
			wants: []string{"could not reconfigure the frontend's subscription:", "    | sed: can't create temp file"},
			check: scenariosFailed},

		// before anything is created
		{name: "scenarios without a candidate image", argsFor: plain,
			wants: []string{"the candidate image 'localhost/zrok2-candidate:", "does not exist on this host",
				"dangerous.docker.test: scenarios FAILED"},
			rejects: []string{"Scenario: private access"}},
		{name: "recovery without scenarios is refused", args: []string{"--recovery"}, before: keep,
			wants: []string{"Usage: dangerous.docker.test.bash"}},
	})
}

// the scenarios' queries on the store's own schema, as TestInventoryQuery runs the inventory's: a share's state,
// environment and account; the share a frontend host maps to; and an account's live accesses
func TestScenarioQueries(t *testing.T) {
	requireTools(t, "bash")
	str, err := store.Open(&store.Config{Path: ":memory:", Type: "sqlite3"})
	if err != nil {
		t.Fatal(err)
	}
	trx, err := str.Begin()
	if err != nil {
		t.Fatal(err)
	}
	must := func(id int, err error) int {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner := must(str.CreateAccount(&store.Account{Email: "scenario-0a1b2c3d-owner@zrok.internal", Salt: "s", Password: "p", Token: "t1"}, trx))
	accessor := must(str.CreateAccount(&store.Account{Email: "scenario-0a1b2c3d-accessor@zrok.internal", Salt: "s", Password: "p", Token: "t2"}, trx))
	env := must(str.CreateEnvironment(owner, &store.Environment{Description: "owner", ZId: "zenv1"}, trx))
	other := must(str.CreateEnvironment(accessor, &store.Environment{Description: "accessor", ZId: "zenv2"}, trx))
	must(str.CreateShare(env, &store.Share{ZId: "zshr1", Token: "shrlive", ShareMode: "public", BackendMode: "web",
		PermissionMode: store.OpenPermissionMode}, trx))
	gone := must(str.CreateShare(env, &store.Share{ZId: "zshr2", Token: "shrgone", ShareMode: "private", BackendMode: "web",
		PermissionMode: store.OpenPermissionMode}, trx))
	must(str.CreateFrontend(other, &store.Frontend{Token: "acc1", ZId: "zacc1", PrivateShareId: &gone, PermissionMode: store.OpenPermissionMode}, trx))
	released := must(str.CreateFrontend(other, &store.Frontend{Token: "acc2", ZId: "zacc2", PrivateShareId: &gone, PermissionMode: store.OpenPermissionMode}, trx))
	if err := str.DeleteFrontend(released, trx); err != nil {
		t.Fatal(err)
	}
	if err := str.DeleteShare(gone, trx); err != nil {
		t.Fatal(err)
	}
	if _, err := trx.Exec("insert into frontend_mappings (frontend_token, name, share_token) values ('qR7xLm2KpZ9w', 'scenario-0a1b2c3d-named.zrok.example', 'shrlive')"); err != nil {
		t.Fatal(err)
	}
	query := func(fn, value string) []string {
		t.Helper()
		res := run(t, t.TempDir(), []string{"PATH=" + os.Getenv("PATH")}, 10*time.Second, "bash", "-c",
			`eval "$(sed -n "/^$1() {/,/^}/p" "$2")"; "$1" "$3"`, "sql", fn, filepath.Join(repoRoot(t), dockerScript), value)
		if res.status != 0 || !strings.HasPrefix(res.output, "select 'scenario'") {
			t.Fatalf("'%s' gave no query: %s", fn, oneLine(res.output))
		}
		rows, err := trx.Queryx(res.output)
		if err != nil {
			t.Fatalf("the query of '%s' fails on the store's schema: %v", fn, err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			cols, err := rows.SliceScan()
			if err != nil {
				t.Fatal(err)
			}
			var fields []string
			for _, c := range cols {
				if b, ok := c.([]byte); ok {
					c = string(b)
				}
				fields = append(fields, strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(fmt.Sprint(c), "\n", ""), "\r", "")))
			}
			got = append(got, strings.Join(fields, "|"))
		}
		return got
	}
	want := func(fn, value string, rows ...string) {
		t.Helper()
		got := query(fn, value)
		if strings.Join(got, "\n") != strings.Join(rows, "\n") {
			t.Errorf("%s '%s' gives %q, want %q", fn, value, got, rows)
		}
	}
	envID, ownerID := strconv.Itoa(env), strconv.Itoa(owner)
	want("sc_share_sql", "shrlive", "scenario|share|shrlive|live|"+envID+"|"+ownerID)
	want("sc_share_sql", "shrgone", "scenario|share|shrgone|released|"+envID+"|"+ownerID)
	want("sc_share_sql", "shrnone")
	want("sc_mapping_sql", "scenario-0a1b2c3d-named.zrok.example", "scenario|mapping|scenario-0a1b2c3d-named.zrok.example|shrlive")
	want("sc_mapping_sql", "scenario-0a1b2c3d-retired.zrok.example")
	want("sc_access_sql", "scenario-0a1b2c3d-accessor@zrok.internal", "scenario|access|scenario-0a1b2c3d-accessor@zrok.internal|1")
	want("sc_access_sql", "scenario-0a1b2c3d-owner@zrok.internal")
}
