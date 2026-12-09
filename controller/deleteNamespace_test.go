package controller

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/openziti/zrok/v2/controller/store"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/admin"
	shareops "github.com/openziti/zrok/v2/rest_server_zrok/operations/share"
	"github.com/stretchr/testify/require"
)

// deleteNamespaceTables are the rows a namespace delete reads or releases, for comparing before and after.
var deleteNamespaceTables = []string{"namespaces", "names", "namespace_grants", "namespace_frontend_mappings", "shares", "share_name_mappings", "frontend_mappings"}

func deleteNamespaceAs(principal *rest_model_zrok.Principal, token string) interface{} {
	return newDeleteNamespaceHandler().Handle(admin.DeleteNamespaceParams{Body: admin.DeleteNamespaceBody{NamespaceToken: token}}, principal)
}

func publicNamespaceId(t *testing.T) int {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()
	ns, err := str.FindNamespaceWithToken("public", trx)
	require.NoError(t, err)
	return ns.Id
}

// seedNamedShare creates a share with token holding name in the namespace through a share name mapping,
// in the fixture's environment, and marks the share deleted when asked; it returns the name's id.
func (f *shareCreateFixture) seedNamedShare(t *testing.T, nsID int, name, token string, reserved, shareDeleted bool) int {
	t.Helper()
	envID := f.fixtureEnvironmentId(t)
	trx, err := str.Begin()
	require.NoError(t, err)
	nameID, err := str.CreateName(&store.Name{NamespaceId: nsID, Name: name, AccountId: int(f.principal.ID), Reserved: reserved}, trx)
	require.NoError(t, err)
	shareID, err := str.CreateShare(envID, &store.Share{ZId: token + "-zid", Token: token, ShareMode: "public", BackendMode: "proxy", PermissionMode: store.OpenPermissionMode}, trx)
	require.NoError(t, err)
	_, err = str.CreateShareNameMapping(&store.ShareNameMapping{ShareId: shareID, NameId: nameID}, trx)
	require.NoError(t, err)
	if shareDeleted {
		require.NoError(t, str.DeleteShare(shareID, trx))
	}
	require.NoError(t, trx.Commit())
	return nameID
}

// liveRows counts the live rows of table whose column equals value.
func liveRows(t *testing.T, table, column string, value int) int {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()
	var count int
	require.NoError(t, trx.QueryRow(fmt.Sprintf("select count(*) from %s where %s = $1 and not deleted", table, column), value).Scan(&count))
	return count
}

func TestDeleteNamespaceRejectsNonAdmin(t *testing.T) {
	f := setupShareCreateFixture(t)
	before := storeState(t, deleteNamespaceTables...)

	resp := deleteNamespaceAs(f.principal, "public")

	require.IsType(t, &admin.DeleteNamespaceUnauthorized{}, resp)
	require.Equal(t, before, storeState(t, deleteNamespaceTables...))
}

func TestDeleteNamespaceUnknown(t *testing.T) {
	setupShareCreateFixture(t)

	resp := deleteNamespaceAs(getNameAdminPrincipal(t), "unknown")

	require.IsType(t, &admin.DeleteNamespaceNotFound{}, resp)
}

func TestDeleteNamespaceRefusedWhileShareRuns(t *testing.T) {
	f := setupShareCreateFixture(t)
	addDynamicFrontend(t, "dynamic-fe")
	nsID := publicNamespaceId(t)
	grantNamespace(t, nsID, int(f.principal.ID))
	f.seedNamedShare(t, nsID, "held", "held-token", true, false)
	// a severed name that sorts ahead of the held one, with a frontend mapping a heal would remove
	severedID := f.seedNamedShare(t, nsID, "aaa", "aaa-token", true, true)
	insertFrontendMapping(t, "dynamic-fe", "aaa.example.com", "aaa-token")
	pub := installRecordingPublisher(t)
	before := storeState(t, deleteNamespaceTables...)

	resp := deleteNamespaceAs(getNameAdminPrincipal(t), "public")

	conflict, ok := resp.(*admin.DeleteNamespaceConflict)
	require.True(t, ok, "%T", resp)
	require.Equal(t, "namespace 'public' has running shares on '1' of its names: 'held' (share 'held-token'); "+
		"run 'zrok2 admin delete share <shareToken>' for each, then delete the namespace", string(conflict.Payload))
	// the heal of the severed name was rolled back with everything else
	require.Equal(t, before, storeState(t, deleteNamespaceTables...))
	require.Len(t, liveNameMappings(t, severedID), 1)
	require.Empty(t, pub.recorded())
}

func TestDeleteNamespaceRefusalListsTenHeldNames(t *testing.T) {
	f := setupShareCreateFixture(t)
	nsID := publicNamespaceId(t)
	var listed []string
	for i := 0; i < deleteNamespaceConflictListed+2; i++ {
		name := fmt.Sprintf("held-%02d", i)
		f.seedNamedShare(t, nsID, name, name+"-token", true, false)
		if i < deleteNamespaceConflictListed {
			listed = append(listed, fmt.Sprintf("'%s' (share '%s-token')", name, name))
		}
	}

	resp := deleteNamespaceAs(getNameAdminPrincipal(t), "public")

	conflict, ok := resp.(*admin.DeleteNamespaceConflict)
	require.True(t, ok, "%T", resp)
	require.Equal(t, "namespace 'public' has running shares on '12' of its names: "+strings.Join(listed, ", ")+", and '2' more; "+
		"run 'zrok2 admin delete share <shareToken>' for each, then delete the namespace", string(conflict.Payload))
}

func TestDeleteNamespaceReleasesEverything(t *testing.T) {
	f := setupShareCreateFixture(t)
	addDynamicFrontend(t, "dynamic-fe")
	nsID := publicNamespaceId(t)
	grantID := grantNamespace(t, nsID, int(f.principal.ID))
	idleID := reserveName(t, nsID, int(f.principal.ID), "idle")
	severedID := f.seedNamedShare(t, nsID, "severed", "severed-token", true, true)
	insertFrontendMapping(t, "dynamic-fe", "severed.example.com", "severed-token")
	require.Equal(t, 2, liveRows(t, "namespace_frontend_mappings", "namespace_id", nsID))
	pub := installRecordingPublisher(t)
	principal := getNameAdminPrincipal(t)

	resp := deleteNamespaceAs(principal, "public")

	require.IsType(t, &admin.DeleteNamespaceOK{}, resp)
	require.True(t, rowDeleted(t, "namespaces", nsID))
	require.True(t, nameDeleted(t, idleID))
	require.True(t, nameDeleted(t, severedID))
	require.Empty(t, liveNameMappings(t, severedID))
	require.True(t, rowDeleted(t, "namespace_grants", grantID))
	require.Zero(t, liveRows(t, "namespace_frontend_mappings", "namespace_id", nsID))
	// readable and without its row: published once the delete had committed
	require.Equal(t, []recordedUpdate{unbindOf("dynamic-fe", "severed.example.com")}, pub.recorded())

	trx, err := str.Begin()
	require.NoError(t, err)
	names, err := str.FindNamesForAccount(int(f.principal.ID), trx)
	require.NoError(t, err)
	require.Empty(t, names)
	_, err = str.FindFrontendMappingByFrontendTokenAndNameWithShareState("dynamic-fe", "severed.example.com", trx)
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.NoError(t, trx.Rollback())

	// a new namespace takes the same token and name and becomes the default for the same frontend
	created := newCreateNamespaceHandler().Handle(admin.CreateNamespaceParams{Body: admin.CreateNamespaceBody{Token: "public", Name: "example.com", Open: true}}, principal)
	require.IsType(t, &admin.CreateNamespaceCreated{}, created)
	mapped := newAddNamespaceFrontendMappingHandler().Handle(admin.AddNamespaceFrontendMappingParams{
		Body: admin.AddNamespaceFrontendMappingBody{NamespaceToken: "public", FrontendToken: "frontend", IsDefault: true},
	}, principal)
	require.IsType(t, &admin.AddNamespaceFrontendMappingOK{}, mapped)
}

// a share that outlived its namespace takes its reserved name with it when it ends; the existing teardown
// tests are the control for a reserved name on a live namespace surviving.
func TestUnshareReleasesReservedNameOfDeletedNamespace(t *testing.T) {
	f := setupShareCreateFixture(t)
	nsID := publicNamespaceId(t)
	nameID := reserveName(t, nsID, int(f.principal.ID), "demo")
	req := publicShareRequest(string(store.OpenPermissionMode))
	req.NameSelections = []*rest_model_zrok.NameSelection{{NamespaceToken: "public", Name: "demo"}}
	created, ok := f.share(req).(*shareops.ShareCreated)
	require.True(t, ok)
	trx, err := str.Begin()
	require.NoError(t, err)
	require.NoError(t, str.DeleteNamespace(nsID, trx))
	require.NoError(t, trx.Commit())

	resp := f.unshare(created.Payload.ShareToken)

	require.IsType(t, &shareops.UnshareOK{}, resp)
	require.True(t, nameDeleted(t, nameID))
	require.Empty(t, liveNameMappings(t, nameID))
}

// liveNameMappings returns the live share name mappings on the name.
func liveNameMappings(t *testing.T, nameID int) []*store.ShareNameMapping {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()
	mappings, err := str.FindShareNameMappingsByNameId(nameID, trx)
	require.NoError(t, err)
	return mappings
}
