package store

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFindNameWithShareTokenByNamespaceAndName(t *testing.T) {
	f := setupRepairStoreFixture(t)
	f.mapping(t, "live-token", "live", true, false, false)
	f.mapping(t, "deleted-token", "deleted-share", true, true, false)
	_, err := f.str.CreateName(&Name{NamespaceId: f.nsId, Name: "unmapped", AccountId: f.acct, Reserved: true}, f.trx)
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		wantToken string
	}{
		{name: "live", wantToken: "live-token"},
		{name: "deleted-share"},
		{name: "unmapped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			an, err := f.str.FindNameWithShareTokenByNamespaceAndName(f.nsId, tc.name, f.trx)
			require.NoError(t, err)
			require.Equal(t, tc.name, an.Name.Name)
			if tc.wantToken == "" {
				require.Nil(t, an.ShareToken)
			} else {
				require.Equal(t, tc.wantToken, *an.ShareToken)
			}
		})
	}

	t.Run("absent", func(t *testing.T) {
		an, err := f.str.FindNameWithShareTokenByNamespaceAndName(f.nsId, "absent", f.trx)
		require.Nil(t, an)
		require.True(t, errors.Is(err, sql.ErrNoRows))
	})
}

func TestFindNamesWithOwnersForNamespace(t *testing.T) {
	f := setupRepairStoreFixture(t)
	f.mapping(t, "live", "demo", true, false, false)
	f.mapping(t, "ended", "severed", false, true, false)
	f.mapping(t, "gone", "deleted", true, false, true)
	removedMapping := f.mapping(t, "unbound", "unbound", false, false, false)
	require.NoError(t, f.str.DeleteShareNameMapping(removedMapping, f.trx))

	otherAccount, err := f.str.CreateAccount(&Account{Email: "other@example.com", Salt: "salt", Password: "password", Token: "other-token"}, f.trx)
	require.NoError(t, err)
	_, err = f.str.CreateName(&Name{NamespaceId: f.nsId, Name: "abandoned", AccountId: otherAccount, Reserved: true}, f.trx)
	require.NoError(t, err)
	require.NoError(t, f.str.DeleteAccount(otherAccount, f.trx))
	anotherNamespace, err := f.str.CreateNamespace(&Namespace{Token: "another", Name: "another.example.com", Open: true}, f.trx)
	require.NoError(t, err)
	_, err = f.str.CreateName(&Name{NamespaceId: anotherNamespace, Name: "outside", AccountId: f.acct, Reserved: true}, f.trx)
	require.NoError(t, err)

	all, err := f.str.FindNamesWithOwnersForNamespace(f.nsId, nil, f.trx)
	require.NoError(t, err)
	require.Len(t, all, 4)
	require.Equal(t, "abandoned", all[0].Name.Name)
	require.Equal(t, "other@example.com", all[0].AccountEmail)
	require.Nil(t, all[0].ShareToken)
	require.Equal(t, "demo", all[1].Name.Name)
	require.Equal(t, "owner@example.com", all[1].AccountEmail)
	require.True(t, all[1].Reserved)
	require.NotNil(t, all[1].ShareToken)
	require.Equal(t, "live", *all[1].ShareToken)
	require.Equal(t, "severed", all[2].Name.Name)
	require.False(t, all[2].Reserved)
	require.Nil(t, all[2].ShareToken)
	require.Equal(t, "unbound", all[3].Name.Name)
	require.Nil(t, all[3].ShareToken)

	filtered, err := f.str.FindNamesWithOwnersForNamespace(f.nsId, &f.acct, f.trx)
	require.NoError(t, err)
	require.Equal(t, all[1:], filtered)
}
