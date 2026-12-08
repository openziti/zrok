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
