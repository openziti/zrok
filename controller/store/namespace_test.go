package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// FindNamespacesForAccount lists the namespaces an account may use: open ones, and closed ones on which it
// holds a live grant, each once. it is the SQL statement of the rule controller.accountMayUseNamespace
// states.
func TestFindNamespacesForAccount(t *testing.T) {
	f := setupRepairStoreFixture(t)
	other, err := f.str.CreateAccount(&Account{Email: "other@example.com", Salt: "salt", Password: "password", Token: "other-token"}, f.trx)
	require.NoError(t, err)

	create := func(token string, open bool) int {
		id, err := f.str.CreateNamespace(&Namespace{Token: token, Name: token + ".example.com", Open: open}, f.trx)
		require.NoError(t, err)
		return id
	}
	grant := func(nsId, accountId int) int {
		id, err := f.str.CreateNamespaceGrant(&NamespaceGrant{NamespaceId: nsId, AccountId: accountId}, f.trx)
		require.NoError(t, err)
		return id
	}

	create("open", true)
	grant(create("granted", false), f.acct)
	require.NoError(t, f.str.DeleteNamespaceGrant(grant(create("revoked", false), f.acct), f.trx))
	regranted := create("regranted", false)
	require.NoError(t, f.str.DeleteNamespaceGrant(grant(regranted, f.acct), f.trx))
	grant(regranted, f.acct)
	grant(create("others", false), other)
	deleted := create("deleted", false)
	grant(deleted, f.acct)
	require.NoError(t, f.str.DeleteNamespace(deleted, f.trx))

	tokens := func(accountId int) []string {
		nss, err := f.str.FindNamespacesForAccount(accountId, f.trx)
		require.NoError(t, err)
		var out []string
		for _, ns := range nss {
			out = append(out, ns.Token)
		}
		return out
	}

	// ordered by name; the fixture's open namespace is 'example.com'
	require.Equal(t, []string{"public", "granted", "open", "regranted"}, tokens(f.acct))
	require.Equal(t, []string{"public", "open", "others"}, tokens(other))
}

// the sweep's queries for what a deleted namespace left: its names no live share holds, the names a live
// share still holds, its grants and its frontend mappings; and the deletes by id behind them.
func TestDeletedNamespaceRepairQueries(t *testing.T) {
	f := setupRepairStoreFixture(t)
	old, err := f.str.CreateNamespace(&Namespace{Token: "old", Name: "old.example.com"}, f.trx)
	require.NoError(t, err)
	fe, err := f.str.CreateGlobalFrontend(&Frontend{Token: "fe", ZId: "fe-zid", PermissionMode: OpenPermissionMode}, f.trx)
	require.NoError(t, err)
	oldMapping, err := f.str.CreateNamespaceFrontendMapping(old, fe, true, f.trx)
	require.NoError(t, err)
	_, err = f.str.CreateNamespaceFrontendMapping(f.nsId, fe, false, f.trx)
	require.NoError(t, err)
	oldGrant, err := f.str.CreateNamespaceGrant(&NamespaceGrant{NamespaceId: old, AccountId: f.acct}, f.trx)
	require.NoError(t, err)
	_, err = f.str.CreateNamespaceGrant(&NamespaceGrant{NamespaceId: f.nsId, AccountId: f.acct}, f.trx)
	require.NoError(t, err)

	// names in the old namespace: idle, severed from a deleted share, with a removed mapping to a live
	// share, held by a live share, and already deleted; and one name in the live namespace
	live := f.nsId
	f.nsId = old
	idle, err := f.str.CreateName(&Name{NamespaceId: old, Name: "idle", AccountId: f.acct, Reserved: true}, f.trx)
	require.NoError(t, err)
	f.mapping(t, "severed-token", "severed", true, true, false)
	torn := f.mapping(t, "torn-token", "torn", false, false, false)
	require.NoError(t, f.str.DeleteShareNameMapping(torn, f.trx))
	f.mapping(t, "held-token", "held", true, false, false)
	f.mapping(t, "gone-token", "gone", true, true, true)
	f.nsId = live
	f.mapping(t, "live-token", "live", true, true, false)
	require.NoError(t, f.str.DeleteNamespace(old, f.trx))

	count, err := f.str.CountNamesOfDeletedNamespaces(f.trx)
	require.NoError(t, err)
	require.Equal(t, 3, count)
	names, err := f.str.FindNamesOfDeletedNamespaces(2, f.trx)
	require.NoError(t, err)
	require.Len(t, names, 2)
	require.Equal(t, NameRepairDetail{Id: idle, Name: "idle", Reserved: true, AccountId: f.acct, NamespaceToken: "old"}, *names[0])
	names, err = f.str.FindNamesOfDeletedNamespaces(10, f.trx)
	require.NoError(t, err)
	require.Equal(t, []string{"idle", "severed", "torn"}, []string{names[0].Name, names[1].Name, names[2].Name})
	require.Equal(t, f.names["torn"], names[2].Id)

	count, err = f.str.CountHeldNamesOfDeletedNamespaces(f.trx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	held, err := f.str.FindHeldNamesOfDeletedNamespaces(10, f.trx)
	require.NoError(t, err)
	require.Len(t, held, 1)
	require.Equal(t, HeldNameRepairDetail{
		NameRepairDetail: NameRepairDetail{Id: f.names["held"], Name: "held", Reserved: true, AccountId: f.acct, NamespaceToken: "old"},
		ShareToken:       "held-token",
	}, *held[0])

	count, err = f.str.CountGrantsOfDeletedNamespaces(f.trx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	grants, err := f.str.FindGrantsOfDeletedNamespaces(10, f.trx)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Equal(t, NamespaceGrantRepairDetail{Id: oldGrant, AccountId: f.acct, NamespaceToken: "old"}, *grants[0])

	count, err = f.str.CountNamespaceFrontendMappingsOfDeletedNamespaces(f.trx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	mappings, err := f.str.FindNamespaceFrontendMappingsOfDeletedNamespaces(10, f.trx)
	require.NoError(t, err)
	require.Len(t, mappings, 1)
	require.Equal(t, NamespaceFrontendMappingRepairDetail{Id: oldMapping, NamespaceToken: "old", FrontendToken: "fe", IsDefault: true}, *mappings[0])

	// the deletes by id touch only live rows, and a repeat deletes nothing
	n, err := f.str.DeleteNamespaceGrants([]int{oldGrant}, f.trx)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	n, err = f.str.DeleteNamespaceGrants([]int{oldGrant}, f.trx)
	require.NoError(t, err)
	require.Zero(t, n)
	n, err = f.str.DeleteNamespaceFrontendMappings([]int{oldMapping}, f.trx)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	n, err = f.str.DeleteNamespaceFrontendMappings(nil, f.trx)
	require.NoError(t, err)
	require.Zero(t, n)
	count, err = f.str.CountGrantsOfDeletedNamespaces(f.trx)
	require.NoError(t, err)
	require.Zero(t, count)
	count, err = f.str.CountNamespaceFrontendMappingsOfDeletedNamespaces(f.trx)
	require.NoError(t, err)
	require.Zero(t, count)
}

// the namespace delete releases a namespace's live grants and frontend mappings, and nothing of another
// namespace's.
func TestDeleteGrantsAndFrontendMappingsForNamespace(t *testing.T) {
	f := setupRepairStoreFixture(t)
	other, err := f.str.CreateAccount(&Account{Email: "other@example.com", Salt: "salt", Password: "password", Token: "other-token"}, f.trx)
	require.NoError(t, err)
	ns, err := f.str.CreateNamespace(&Namespace{Token: "team", Name: "team.example.com"}, f.trx)
	require.NoError(t, err)
	fe1, err := f.str.CreateGlobalFrontend(&Frontend{Token: "fe1", ZId: "fe1-zid", PermissionMode: OpenPermissionMode}, f.trx)
	require.NoError(t, err)
	fe2, err := f.str.CreateGlobalFrontend(&Frontend{Token: "fe2", ZId: "fe2-zid", PermissionMode: OpenPermissionMode}, f.trx)
	require.NoError(t, err)

	_, err = f.str.CreateNamespaceGrant(&NamespaceGrant{NamespaceId: ns, AccountId: f.acct}, f.trx)
	require.NoError(t, err)
	removed, err := f.str.CreateNamespaceGrant(&NamespaceGrant{NamespaceId: ns, AccountId: other}, f.trx)
	require.NoError(t, err)
	require.NoError(t, f.str.DeleteNamespaceGrant(removed, f.trx))
	_, err = f.str.CreateNamespaceGrant(&NamespaceGrant{NamespaceId: ns, AccountId: other}, f.trx)
	require.NoError(t, err)
	_, err = f.str.CreateNamespaceGrant(&NamespaceGrant{NamespaceId: f.nsId, AccountId: f.acct}, f.trx)
	require.NoError(t, err)
	_, err = f.str.CreateNamespaceFrontendMapping(ns, fe1, true, f.trx)
	require.NoError(t, err)
	_, err = f.str.CreateNamespaceFrontendMapping(ns, fe2, false, f.trx)
	require.NoError(t, err)
	_, err = f.str.CreateNamespaceFrontendMapping(f.nsId, fe2, true, f.trx)
	require.NoError(t, err)

	n, err := f.str.DeleteNamespaceGrantsForNamespace(ns, f.trx)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
	n, err = f.str.DeleteNamespaceFrontendMappingsForNamespace(ns, f.trx)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)

	grants, err := f.str.FindNamespaceGrantsForNamespace(ns, f.trx)
	require.NoError(t, err)
	require.Empty(t, grants)
	nfms, err := f.str.FindNamespaceFrontendMappingsForNamespace(ns, f.trx)
	require.NoError(t, err)
	require.Empty(t, nfms)
	grants, err = f.str.FindNamespaceGrantsForNamespace(f.nsId, f.trx)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	nfms, err = f.str.FindNamespaceFrontendMappingsForNamespace(f.nsId, f.trx)
	require.NoError(t, err)
	require.Len(t, nfms, 1)

	// with its default mapping released, fe1 takes a new default
	_, err = f.str.CreateNamespaceFrontendMapping(f.nsId, fe1, true, f.trx)
	require.NoError(t, err)
}
