//go:build linux

package integrationworkflow

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openziti/zrok/v2/controller/store"
)

// what a passing inventory shows: each count the fakes answer with, and its verdict
var inventoryPassed = []string{"inventory: account 'canary': 1 (retained test account)",
	"inventory: environment 'temporary': 0 (released)", "inventory: share 'temporary': 0 (released)",
	"inventory: access 'temporary': 0 (released)", "inventory: frontend 'bootstrap': 1 (bootstrap)",
	"inventory: namespace 'bootstrap': 1 (bootstrap)",
	"inventory: name 'canary-reserved': 1 (retained: the canary's reserved name)",
	"every temporary environment, share and access was released"}

// inventoryReported checks a passing inventory's step summary: every count, and no verdict of failure
func inventoryReported(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	summary := r.summaryText(t)
	assertContains(t, summary, "| controller resource | kind | count | verdict |", "| account | canary | 1 | retained test account |",
		"| environment | temporary | 0 | released |", "| share | temporary | 0 | released |", "| access | temporary | 0 | released |",
		"| name | canary-reserved | 1 | retained: the canary's reserved name |")
	for _, verdict := range []string{"**Unexpected resources remain", "**The controller inventory could not"} {
		if strings.Contains(summary, verdict) {
			t.Errorf("the summary of a passing inventory says '%s'", verdict)
		}
	}
}

// inventoryFailed and inventoryUnobtained check the summary of an inventory that found unexpected resources, or
// could not be read
func inventoryFailed(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	assertContains(t, r.summaryText(t), "**Unexpected resources remain on the controller.**")
}

func inventoryUnobtained(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	summary := r.summaryText(t)
	assertContains(t, summary, "**The controller inventory could not be obtained.**")
	if strings.Contains(summary, "Unexpected resources remain") {
		t.Errorf("the summary takes an incomplete inventory for a complete one")
	}
}

// dockerTornDown checks that a tear down was verified, and that nothing of the compose project is left in the fake
// docker: no container, network or volume labelled with it
func dockerTornDown(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	assertContains(t, res.stdout+res.stderr, "no container, network or volume of 'zrok2-instance' remains")
	assertContains(t, r.summaryText(t), "- containers of `zrok2-instance` after the tear down: none",
		"- networks of `zrok2-instance` after the tear down: none", "- volumes of `zrok2-instance` after the tear down: none")
	for _, kind := range []string{"containers", "networks", "volumes"} {
		entries, _ := os.ReadDir(filepath.Join(r.state, kind))
		for _, e := range entries {
			if data, err := os.ReadFile(filepath.Join(r.state, kind, e.Name())); err == nil &&
				strings.Contains(string(data), "project=zrok2-instance\n") {
				t.Errorf("the %s '%s' remains", strings.TrimSuffix(kind, "s"), oneLine(e.Name()))
			}
		}
	}
}

// linuxTornDown checks that a tear down was verified: every unit stopped, and every package and path it removes gone
func linuxTornDown(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	assertContains(t, res.stdout+res.stderr, "every unit is stopped, and no package or data directory of the instance remains",
		"(influxdb2, its repository and the caches are kept)")
	assertContains(t, r.summaryText(t), "- after the tear down: every unit stopped, no package or data directory of the instance remains")
	calls := r.calls(t)
	for _, want := range []string{"systemctl is-active zrok2-controller", "systemctl is-active postgresql", "sudo test ! -e /var/lib/postgresql",
		"sudo test ! -e /root/.zrok2"} {
		if !strings.Contains(calls, want+"\n") {
			t.Errorf("the tear down was not verified with '%s'", want)
		}
	}
}

func teardownUnverified(t *testing.T, r *deployRepo, res deployRun) {
	t.Helper()
	assertContains(t, r.summaryText(t), "**The tear down is not verified.**")
}

// the docker script's inventory and tear down: the inventory passes when the tests released every temporary resource
// and fails on one they left, on anything of no known kind, and when it cannot be read in full; every tear down is
// verified, and fails when compose fails or anything of the project remains, without hiding an earlier failure
func TestDockerInventoryAndTeardown(t *testing.T) {
	requireTools(t, "bash", "git", "tar", "sha256sum", "sed", "grep", "sort")
	keep := keptDocker("")
	runDeployCases(t, dockerScript, []deployCase{
		{name: "inventory of a kept stack", args: []string{"--inventory"}, runner: true, pass: true, before: keep,
			wants: inventoryPassed, check: func(t *testing.T, r *deployRepo, res deployRun) {
				inventoryReported(t, r, res)
				wantRegistered(t, res, generated(1), generated(2), generated(3), generated(4), generated(5))
				calls := r.calls(t)
				assertContains(t, calls, "docker compose exec -T postgresql psql -X -q -w -A -t -v ON_ERROR_STOP=1 -U zrok2 -d zrok2\n")
				// read-only: the stack stays as the kept run left it
				if strings.Count(calls, dockerDown) != 1 || strings.Contains(calls, "docker rm") {
					t.Errorf("the inventory changed the stack:\n%s", inert(calls))
				}
			}},
		{name: "inventory finds a leaked environment and share", args: []string{"--inventory"}, before: keep,
			vars: map[string]string{"FAKE_INVENTORY": "environment|temporary|1,share|temporary|2"},
			wants: []string{"inventory: environment 'temporary': 1 (not released)", "inventory: share 'temporary': 2 (not released)",
				"inventory: access 'temporary': 0 (released)", "dangerous.docker.test: inventory FAILED"},
			rejects: []string{"every temporary environment, share and access was released"}, check: inventoryFailed},
		{name: "inventory finds an unexpected account and name", args: []string{"--inventory"}, before: keep,
			vars:  map[string]string{"FAKE_INVENTORY": "account|unexpected|1,name|unexpected|2"},
			wants: []string{"inventory: account 'unexpected': 1 (unexpected)", "inventory: name 'unexpected': 2 (unexpected)"},
			check: inventoryFailed},
		{name: "inventory without a running database", args: []string{"--inventory"},
			wants: []string{"    | service \"postgresql\" is not running", "the inventory could not be obtained: the query failed (exit 1)",
				"it has no environment count"},
			check: inventoryUnobtained},
		{name: "inventory with counts missing", args: []string{"--inventory"}, before: keep, fail: "psql-partial",
			wants: []string{"inventory: environment 'temporary': 0 (released)", "it has no share count", "it has no access count"},
			check: inventoryUnobtained},
		{name: "clean verifies the tear down of a kept stack", args: []string{"--only-clean"}, pass: true, before: keep,
			wants: []string{"clean complete"}, check: dockerTornDown},
		{name: "clean fails when compose cannot remove the stack", args: []string{"--only-clean"}, before: keep, fail: "down",
			wants: []string{"the tear down failed (exit 1)", "containers of 'zrok2-instance' remain after the tear down:",
				"networks of 'zrok2-instance' remain", "volumes of 'zrok2-instance' remain", "dangerous.docker.test: clean FAILED"},
			rejects: []string{"clean complete"}, check: teardownUnverified},
		// compose reports success; the verification alone shows what it left
		{name: "clean fails when a volume remains", args: []string{"--only-clean"}, before: keep, fail: "down-keeps-volume",
			wants:   []string{"volumes of 'zrok2-instance' remain after the tear down:", "    | zrok2-instance_pg-data"},
			rejects: []string{"the tear down failed (exit"}, check: teardownUnverified},
		{name: "clean fails when docker cannot list the project", args: []string{"--only-clean"}, before: keep, fail: "docker-ls",
			wants:   []string{"could not list the containers of 'zrok2-instance', so the tear down is not shown:", "    | Cannot connect"},
			rejects: []string{"no container, network or volume"}, check: teardownUnverified},
		// another project's container is outside the tear down and its check
		{name: "clean leaves another project's container alone", args: []string{"--only-clean"}, pass: true,
			vars: map[string]string{"FAKE_FOREIGN_CANARY": "1"}, check: func(t *testing.T, r *deployRepo, res deployRun) {
				dockerTornDown(t, r, res)
				if _, err := os.Stat(filepath.Join(r.state, "containers", "zrok2-instance-canary-candidate")); err != nil {
					t.Errorf("the tear down removed another project's container")
				}
			}},
		{name: "a run whose tear down leaves a volume fails", fail: "down-keeps-volume",
			wants: []string{"volumes of 'zrok2-instance' remain after the tear down:", "dangerous.docker.test: FAILED",
				"the tear down failed or left the stack behind"},
			check: teardownUnverified},
		// the canary's failure stays the one reported; the tear down's is shown as well
		{name: "a failed run reports its own failure and its tear down's", fail: "canary,down-keeps-volume",
			wants:   []string{"    | looper #0: 3 errors", "dangerous.docker.test: FAILED", "a function called on this line failed (exit 1)", "volumes of 'zrok2-instance' remain after the tear down:"},
			rejects: []string{"the tear down failed or left the stack behind"}, check: teardownUnverified},
	})
}

// the linux script's inventory and tear down, as for docker
func TestLinuxInventoryAndTeardown(t *testing.T) {
	requireTools(t, "bash", "git", "sha256sum", "sed", "grep", "awk", "jq", "sort")
	keep := keptLinux("")
	pkg := []string{"--ziti-version", "2.0.0", "--pkg-dir", "../pkgs"}
	runDeployCases(t, linuxScript, []deployCase{
		{name: "inventory of a kept instance", args: []string{"--inventory"}, runner: true, pass: true, before: keep,
			wants: inventoryPassed, check: func(t *testing.T, r *deployRepo, res deployRun) {
				inventoryReported(t, r, res)
				wantRegistered(t, res, generated(1), generated(2))
				calls := r.calls(t)
				assertContains(t, calls, "sudo -u postgres psql -X -q -w -A -t -v ON_ERROR_STOP=1 -d zrok2\n")
				// read-only: the only stop and purge are the kept run's pre-test cleanup
				if strings.Count(calls, linuxPurge) != 1 || strings.Count(calls, "sudo systemctl stop zrok2-controller\n") != 1 {
					t.Errorf("the inventory changed the instance:\n%s", inert(calls))
				}
			}},
		{name: "inventory finds a leaked access", args: []string{"--inventory"}, before: keep,
			vars:  map[string]string{"FAKE_INVENTORY": "access|temporary|1"},
			wants: []string{"inventory: access 'temporary': 1 (not released)", "dangerous.linux.test: inventory FAILED"},
			check: inventoryFailed},
		{name: "inventory cannot reach the database", args: []string{"--inventory"}, before: keep, fail: "psql",
			wants: []string{"    | psql: error: connection to server", "    | " + workflowCommand,
				"the inventory could not be obtained: the query failed (exit 2)"},
			check: inventoryUnobtained},
		{name: "clean verifies the tear down of a kept instance", args: []string{"--only-clean"}, pass: true, before: keep,
			wants: []string{"cleanup complete"}, check: linuxTornDown},
		// the stop's failure is silent; the verification shows the unit still running
		{name: "clean fails when a unit keeps running", args: []string{"--only-clean"}, before: keep, fail: "stop-zrok2-controller",
			wants:   []string{"the unit 'zrok2-controller' is 'active' after the tear down, not stopped", "dangerous.linux.test: cleanup FAILED"},
			rejects: []string{"cleanup complete", "the tear down failed (exit"}, check: teardownUnverified},
		{name: "clean fails when data cannot be removed", args: []string{"--only-clean"}, before: keep, fail: "rm",
			wants: []string{"    | rm: cannot remove", "the tear down failed (exit 1)",
				"'/var/lib/postgresql' remains after the tear down, or could not be checked", "dangerous.linux.test: cleanup FAILED"},
			check: teardownUnverified},
		{name: "clean fails when packages remain", args: []string{"--only-clean"}, before: keep, fail: "apt-purge",
			wants: []string{"the tear down failed (exit 100)", "packages remain after the tear down:", "    | postgresql-16 (install ok installed)",
				"    | rabbitmq-server (install ok installed)"},
			rejects: []string{"    | influxdb2", "    | libpq5", "    | zrok2 "}, check: teardownUnverified},
		{name: "a run whose tear down leaves a unit running fails", args: pkg, argsFor: expectedRevision, fail: "stop-zrok2-controller",
			wants: []string{"the unit 'zrok2-controller' is 'active' after the tear down", "dangerous.linux.test: FAILED",
				"the tear down failed or left the instance behind"},
			check: teardownUnverified},
		{name: "a failed run reports its own failure and its tear down's", args: pkg, fail: "canary,stop-zrok2-controller",
			wants:   []string{"    | looper #0: 3 errors", "FAILED at line", "the unit 'zrok2-controller' is 'active' after the tear down"},
			rejects: []string{"the tear down failed or left the instance behind"}, check: teardownUnverified},
	})
}

// the two scripts take the controller inventory with the same query and judge it the same way
func TestControllerInventoryMatches(t *testing.T) {
	block := func(path string) string {
		data, err := os.ReadFile(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		s := string(data)
		i := strings.Index(s, "# ============================================================\n# Controller inventory\n")
		j := strings.Index(s, "# ============================================================\n# Utilities")
		if i < 0 || j < i {
			t.Fatalf("%s has no controller inventory block", path)
		}
		return s[i:j]
	}
	if block(dockerScript) != block(linuxScript) {
		t.Errorf("the controller inventory in %s and %s differs", dockerScript, linuxScript)
	}
}

// inventorySQL returns the inventory query the deployment scripts run
func inventorySQL(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), dockerScript))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(data), "inventory_sql() {\n    cat <<'SQL'\n")
	query, _, ok2 := strings.Cut(rest, "\nSQL\n}")
	if !ok || !ok2 {
		t.Fatalf("%s has no inventory query", dockerScript)
	}
	return query
}

// inventoryOf runs the inventory query on the store and returns its counts by '<kind>|<class>'
func inventoryOf(t *testing.T, str *store.Store) map[string]int {
	t.Helper()
	trx, err := str.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = trx.Rollback() }()
	rows, err := trx.Queryx(inventorySQL(t))
	if err != nil {
		t.Fatalf("the inventory query fails on the store's schema: %v", err)
	}
	defer rows.Close()
	got := map[string]int{}
	for rows.Next() {
		var marker, kind, class string
		var count int
		if err := rows.Scan(&marker, &kind, &class, &count); err != nil {
			t.Fatal(err)
		}
		if marker != "inventory" {
			t.Errorf("a row begins '%s', not 'inventory'", marker)
		}
		got[kind+"|"+class] += count
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

func wantInventory(t *testing.T, got, want map[string]int) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("inventory '%s' is %d, want %d", k, got[k], v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("inventory has an unexpected '%s': %d", k, got[k])
		}
	}
}

// the inventory query on the store's own schema, migrated as the controller migrates it (sqlite here, with like made
// case-sensitive as PostgreSQL's is): released resources, which soft deletion leaves in their tables, are not live;
// each test account and the canary's reserved name are counted by kind; and live environments, shares and accesses,
// and anything of no known kind, are counted as such
func TestInventoryQuery(t *testing.T) {
	str, err := store.Open(&store.Config{Path: ":memory:", Type: "sqlite3"})
	if err != nil {
		t.Fatal(err)
	}
	trx, err := str.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trx.Exec("pragma case_sensitive_like = on"); err != nil {
		t.Fatal(err)
	}
	must := func(id int, err error) int {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	next := func(prefix string) string { n++; return fmt.Sprintf("%s%d", prefix, n) }
	account := func(email string) int {
		return must(str.CreateAccount(&store.Account{Email: email, Salt: "s", Password: "p", Token: next("acct")}, trx))
	}
	environment := func(acct int) int {
		return must(str.CreateEnvironment(acct, &store.Environment{Description: "test", ZId: next("zenv")}, trx))
	}
	share := func(env int) int {
		return must(str.CreateShare(env, &store.Share{ZId: next("zshr"), Token: next("shr"), ShareMode: "private", BackendMode: "proxy",
			PermissionMode: store.OpenPermissionMode}, trx))
	}
	access := func(env, shr int) int {
		return must(str.CreateFrontend(env, &store.Frontend{Token: next("acc"), ZId: next("zacc"), PrivateShareId: &shr,
			PermissionMode: store.OpenPermissionMode}, trx))
	}
	public := "public"

	// the bootstrap's
	ns := must(str.CreateNamespace(&store.Namespace{Token: "public", Name: "zrok.example"}, trx))
	must(str.CreateGlobalFrontend(&store.Frontend{Token: "public-fe", ZId: "zpublic", PublicName: &public, Dynamic: true,
		PermissionMode: store.OpenPermissionMode}, trx))

	// the test accounts, as the canaries, the tests and the examples name them; the store keeps them in lower case
	canary := account("canary-1797716370@zrok.internal")
	python := account("integration-test-0a1b2c3d@zrok.internal")
	account("example-4242-1797716370@zrok.internal")
	account("example-4243-1797716371@zrok.internal")
	account("integ-TestIntegrationShareLifecycle-0a1b2c3d@zrok.internal")
	account("test@example.com")
	// the Node SDK's integration suites and its packed consumer (tests/node-sdk-scenario) follow the scenario convention
	account("scenario-node-sdk-0a1b2c3d4e5f6a7b@zrok.internal")
	account("scenario-node-sdk-consumer-0a1b2c3d4e5f6a7b@zrok.internal")

	// what the tests created and released: an environment with a share, an access and the share's allocated name, the
	// python test's reserved name, and an account deleted since
	env := environment(canary)
	shr := share(env)
	acc := access(env, shr)
	allocated := must(str.CreateName(&store.Name{NamespaceId: ns, Name: "shr-allocated", AccountId: canary}, trx))
	reserved := must(str.CreateName(&store.Name{NamespaceId: ns, Name: "integ-test-name", AccountId: python, Reserved: true}, trx))
	gone := account("someone@example.org")
	check(str.DeleteName(allocated, trx))
	check(str.DeleteName(reserved, trx))
	check(str.DeleteFrontend(acc, trx))
	check(str.DeleteShare(shr, trx))
	check(str.DeleteEnvironment(env, trx))
	check(str.DeleteAccount(gone, trx))

	// the canary's reserved name, which outlives its share
	must(str.CreateName(&store.Name{NamespaceId: ns, Name: "citest-1797716370", AccountId: canary, Reserved: true}, trx))
	check(trx.Commit())

	released := map[string]int{"account|canary": 1, "account|python-integration": 1, "account|python-example": 2,
		"account|go-integration": 1, "account|linux-test": 1, "account|scenario": 2, "environment|temporary": 0, "share|temporary": 0,
		"access|temporary": 0, "frontend|bootstrap": 1, "namespace|bootstrap": 1, "name|canary-reserved": 1}
	t.Run("released", func(t *testing.T) { wantInventory(t, inventoryOf(t, str), released) })

	// what a leaking test leaves: a live environment, share and access, and things of no known kind: an account, a
	// reserved name of an account other than the canary's, an allocated citest name, a global frontend and a namespace
	trx, err = str.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trx.Exec("pragma case_sensitive_like = on"); err != nil {
		t.Fatal(err)
	}
	env = environment(python)
	access(env, share(env))
	stranger := account("Stranger@Example.org")
	// the Node SDK's integration suites named their accounts so before they followed the scenario convention
	account("test-1797716370@integration.zrok.io")
	must(str.CreateName(&store.Name{NamespaceId: ns, Name: "kept-name", AccountId: python, Reserved: true}, trx))
	must(str.CreateName(&store.Name{NamespaceId: ns, Name: "citest-1797716999", AccountId: canary}, trx))
	must(str.CreateName(&store.Name{NamespaceId: ns, Name: "citest-1797716998", AccountId: stranger, Reserved: true}, trx))
	other := "other"
	must(str.CreateGlobalFrontend(&store.Frontend{Token: "other-fe", ZId: "zother", PublicName: &other,
		PermissionMode: store.OpenPermissionMode}, trx))
	must(str.CreateNamespace(&store.Namespace{Token: "other", Name: "other.example"}, trx))
	check(trx.Commit())

	leaked := map[string]int{}
	for k, v := range released {
		leaked[k] = v
	}
	leaked["environment|temporary"] = 1
	leaked["share|temporary"] = 1
	leaked["access|temporary"] = 1
	leaked["account|unexpected"] = 2
	leaked["name|unexpected"] = 3
	leaked["frontend|unexpected"] = 1
	leaked["namespace|unexpected"] = 1
	t.Run("leaked", func(t *testing.T) { wantInventory(t, inventoryOf(t, str), leaked) })
}
