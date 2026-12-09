package controller

import (
	"database/sql"
	"testing"

	"github.com/go-openapi/swag"
	"github.com/openziti/zrok/v2/controller/store"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/admin"
	shareops "github.com/openziti/zrok/v2/rest_server_zrok/operations/share"
	"github.com/stretchr/testify/require"
)

func TestAdminNamesRejectNonAdmin(t *testing.T) {
	f := setupShareNameFixture(t, true)
	trx, err := str.Begin()
	require.NoError(t, err)
	freeName, err := str.CreateName(&store.Name{NamespaceId: f.namespaceID, Name: "free", AccountId: f.accountID, Reserved: true}, trx)
	require.NoError(t, err)
	require.NoError(t, trx.Commit())

	listed := newListNamesHandler().Handle(admin.ListNamesParams{NamespaceToken: "public"}, f.principal)
	require.IsType(t, &admin.ListNamesUnauthorized{}, listed)
	deleted := newDeleteNameHandler().Handle(admin.DeleteNameParams{NamespaceToken: "public", Name: "free"}, f.principal)
	require.IsType(t, &admin.DeleteNameUnauthorized{}, deleted)

	trx, err = str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()
	_, err = str.GetName(freeName, trx)
	require.NoError(t, err)
}

func TestAdminListNamesShowsOwnersAndLiveHolders(t *testing.T) {
	f := setupShareNameFixture(t, true)
	principal := getNameAdminPrincipal(t)
	trx, err := str.Begin()
	require.NoError(t, err)
	_, err = str.CreateName(&store.Name{NamespaceId: f.namespaceID, Name: "admin-name", AccountId: int(principal.ID), Reserved: true}, trx)
	require.NoError(t, err)
	severedName, err := str.CreateName(&store.Name{NamespaceId: f.namespaceID, Name: "severed", AccountId: f.accountID}, trx)
	require.NoError(t, err)
	severedShare, err := str.CreateShare(f.environmentID, &store.Share{
		ZId: "severed-zid", Token: "severed-token", ShareMode: "public", BackendMode: "proxy", PermissionMode: store.OpenPermissionMode,
	}, trx)
	require.NoError(t, err)
	_, err = str.CreateShareNameMapping(&store.ShareNameMapping{ShareId: severedShare, NameId: severedName}, trx)
	require.NoError(t, err)
	require.NoError(t, str.DeleteShare(severedShare, trx))
	require.NoError(t, trx.Commit())

	h := newListNamesHandler()
	resp := h.Handle(admin.ListNamesParams{NamespaceToken: "public"}, principal)
	require.IsType(t, &admin.ListNamesOK{}, resp)
	all := resp.(*admin.ListNamesOK).Payload
	require.Len(t, all, 3)
	require.Equal(t, "admin-name", *all[0].Name)
	require.Equal(t, principal.Email, *all[0].AccountEmail)
	require.Equal(t, "public", *all[1].NamespaceToken)
	require.Equal(t, "example.com", *all[1].NamespaceName)
	require.Equal(t, "demo", *all[1].Name)
	require.Equal(t, f.principal.Email, *all[1].AccountEmail)
	require.Equal(t, "share-token", *all[1].ShareToken)
	require.True(t, *all[1].Reserved)
	require.Positive(t, *all[1].CreatedAt)
	require.Equal(t, "severed", *all[2].Name)
	require.Equal(t, f.principal.Email, *all[2].AccountEmail)
	require.Equal(t, "", *all[2].ShareToken)
	require.False(t, *all[2].Reserved)

	resp = h.Handle(admin.ListNamesParams{NamespaceToken: "public", Email: swag.String("TEST@example.com")}, principal)
	require.IsType(t, &admin.ListNamesOK{}, resp)
	require.Equal(t, all[1:], resp.(*admin.ListNamesOK).Payload)

	resp = h.Handle(admin.ListNamesParams{NamespaceToken: "unknown"}, principal)
	require.IsType(t, &admin.ListNamesNotFound{}, resp)
	resp = h.Handle(admin.ListNamesParams{NamespaceToken: "public", Email: swag.String("unknown@example.com")}, principal)
	require.IsType(t, &admin.ListNamesNotFound{}, resp)
}

func TestAdminDeleteNameReleasesNameOfAccountWithoutGrant(t *testing.T) {
	f := setupShareNameFixture(t, true)
	principal := getNameAdminPrincipal(t)
	trx, err := str.Begin()
	require.NoError(t, err)
	ns, err := str.FindNamespaceWithToken("public", trx)
	require.NoError(t, err)
	ns.Open = false
	require.NoError(t, str.UpdateNamespace(ns, trx))
	_, err = str.CreateName(&store.Name{NamespaceId: ns.Id, Name: "free", AccountId: f.accountID, Reserved: true}, trx)
	require.NoError(t, err)
	granteeId, err := str.CreateAccount(&store.Account{
		Email: "grantee@example.com", Salt: "salt", Password: "password", Token: "grantee-token",
	}, trx)
	require.NoError(t, err)
	_, err = str.CreateNamespaceGrant(&store.NamespaceGrant{NamespaceId: ns.Id, AccountId: granteeId}, trx)
	require.NoError(t, err)
	require.NoError(t, trx.Commit())

	deleted := newDeleteNameHandler().Handle(admin.DeleteNameParams{NamespaceToken: ns.Token, Name: "free"}, principal)
	require.IsType(t, &admin.DeleteNameOK{}, deleted)
	grantee := &rest_model_zrok.Principal{ID: int64(granteeId), Email: "grantee@example.com"}
	recreated := newCreateShareNameHandler().Handle(shareops.CreateShareNameParams{
		Body: shareops.CreateShareNameBody{NamespaceToken: ns.Token, Name: "free"},
	}, grantee)
	require.IsType(t, &shareops.CreateShareNameCreated{}, recreated)
}

func TestAdminDeleteNameRefusesLiveHolder(t *testing.T) {
	f := setupShareNameFixture(t, true)
	attachDynamicFrontend(t, f, "dynamic")
	insertFrontendMapping(t, "dynamic", "demo.example.com", "share-token")
	pub := installRecordingPublisher(t)

	resp := newDeleteNameHandler().Handle(admin.DeleteNameParams{NamespaceToken: "public", Name: "demo"}, getNameAdminPrincipal(t))
	require.IsType(t, &admin.DeleteNameConflict{}, resp)
	require.Equal(t, "name 'demo' in namespace 'public' is in use by share 'share-token'; run 'zrok2 admin delete share share-token' to end it", string(resp.(*admin.DeleteNameConflict).Payload))
	require.Empty(t, pub.recorded())

	trx, err := str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()
	_, err = str.GetName(f.nameID, trx)
	require.NoError(t, err)
	mappings, err := str.FindShareNameMappingsByNameId(f.nameID, trx)
	require.NoError(t, err)
	require.Len(t, mappings, 1)
	require.Equal(t, f.shareID, mappings[0].ShareId)
	fm, err := str.FindFrontendMappingByFrontendTokenAndNameWithShareState("dynamic", "demo.example.com", trx)
	require.NoError(t, err)
	require.Equal(t, "share-token", fm.ShareToken)
}

func TestAdminDeleteNameHealsAndPublishesAfterCommit(t *testing.T) {
	f := setupShareNameFixture(t, true)
	attachDynamicFrontend(t, f, "dynamic")
	insertFrontendMapping(t, "dynamic", "demo.example.com", "share-token")
	pub := installRecordingPublisher(t)
	trx, err := str.Begin()
	require.NoError(t, err)
	require.NoError(t, str.DeleteShare(f.shareID, trx))
	require.NoError(t, trx.Commit())

	resp := newDeleteNameHandler().Handle(admin.DeleteNameParams{NamespaceToken: "public", Name: "demo"}, getNameAdminPrincipal(t))
	require.IsType(t, &admin.DeleteNameOK{}, resp)
	require.Equal(t, []recordedUpdate{unbindOf("dynamic", "demo.example.com")}, pub.recorded())
	requireFrontendMappings(t, "share-token", 0)

	trx, err = str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()
	_, err = str.GetName(f.nameID, trx)
	require.ErrorIs(t, err, sql.ErrNoRows)
	mappings, err := str.FindShareNameMappingsByNameId(f.nameID, trx)
	require.NoError(t, err)
	require.Empty(t, mappings)
}

func TestAdminDeleteNameUnknownNamespaceOrName(t *testing.T) {
	setupShareNameFixture(t, true)
	principal := getNameAdminPrincipal(t)
	h := newDeleteNameHandler()
	require.IsType(t, &admin.DeleteNameNotFound{}, h.Handle(admin.DeleteNameParams{NamespaceToken: "unknown", Name: "demo"}, principal))
	require.IsType(t, &admin.DeleteNameNotFound{}, h.Handle(admin.DeleteNameParams{NamespaceToken: "public", Name: "unknown"}, principal))
}
