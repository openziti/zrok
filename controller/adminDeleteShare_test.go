package controller

import (
	"testing"

	"github.com/openziti/zrok/v2/controller/automation/zitifake"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/admin"
	"github.com/stretchr/testify/require"
)

// adminDeleteShareTables are the rows a share teardown releases, for comparing before and after.
var adminDeleteShareTables = []string{"shares", "names", "share_name_mappings", "frontend_mappings", "frontends"}

// adminDeleteShare deletes the share as a new admin account, which owns none of the fixture's shares.
func adminDeleteShare(t *testing.T, token string) interface{} {
	t.Helper()
	return newDeleteShareHandler().Handle(admin.DeleteShareParams{ShareToken: token}, getNameAdminPrincipal(t))
}

func TestAdminDeleteShareRejectsNonAdmin(t *testing.T) {
	f := setupShareNameFixture(t, true)
	useZitiFake(t)
	pub := installRecordingPublisher(t)
	before := storeState(t, adminDeleteShareTables...)

	resp := newDeleteShareHandler().Handle(admin.DeleteShareParams{ShareToken: "share-token"}, f.principal)

	require.IsType(t, &admin.DeleteShareUnauthorized{}, resp)
	require.Equal(t, before, storeState(t, adminDeleteShareTables...))
	require.Empty(t, pub.recorded())
}

func TestAdminDeleteShareReleasesAnotherAccountsShare(t *testing.T) {
	f := setupShareNameFixture(t, true)
	attachDynamicFrontend(t, f, "dynamic-fe")
	insertFrontendMapping(t, "dynamic-fe", "demo.example.com", "share-token")
	useZitiFake(t)
	pub := installRecordingPublisher(t)
	principal := getNameAdminPrincipal(t)
	require.NotEqual(t, f.accountID, int(principal.ID))

	resp := newDeleteShareHandler().Handle(admin.DeleteShareParams{ShareToken: "share-token"}, principal)

	require.IsType(t, &admin.DeleteShareOK{}, resp)
	requireShareReleased(t, f.shareID, f.nameID, "share-token", "demo", true, f.principal)
	// readable and without its row: published once the teardown had committed
	require.Equal(t, []recordedUpdate{unbindOf("dynamic-fe", "demo.example.com")}, pub.recorded())

	deleted := newDeleteNameHandler().Handle(admin.DeleteNameParams{NamespaceToken: "public", Name: "demo"}, principal)
	require.IsType(t, &admin.DeleteNameOK{}, deleted)
}

func TestAdminDeleteShareUnknownToken(t *testing.T) {
	setupShareNameFixture(t, true)
	useZitiFake(t)

	resp := adminDeleteShare(t, "unknown-token")

	require.IsType(t, &admin.DeleteShareNotFound{}, resp)
}

func TestAdminDeleteShareZitiFailureRollsBack(t *testing.T) {
	f := setupShareCreateFixture(t)
	addDynamicFrontend(t, "dynamic-fe")
	pub := installRecordingPublisher(t)
	token := f.createPublicShare(t)
	pub.reset()
	before := storeState(t, adminDeleteShareTables...)
	f.fake.RejectOperations(true)

	resp := adminDeleteShare(t, token)

	require.IsType(t, &admin.DeleteShareInternalServerError{}, resp)
	f.fake.RejectOperations(false)
	require.Empty(t, pub.recorded())
	require.Len(t, f.fake.Tagged("zrokShareToken", token), 5)
	require.Equal(t, before, storeState(t, adminDeleteShareTables...))
}

func TestAdminDeleteShareRateLimitedRollsBack(t *testing.T) {
	f := setupShareCreateFixture(t)
	addDynamicFrontend(t, "dynamic-fe")
	pub := installRecordingPublisher(t)
	token := f.createPublicShare(t)
	pub.reset()
	before := storeState(t, adminDeleteShareTables...)
	for _, kind := range []string{zitifake.Configs, zitifake.Services, zitifake.ServicePolicies, zitifake.ServiceEdgeRouterPolicies} {
		f.fake.RateLimitDeletes(kind, true)
	}

	resp := adminDeleteShare(t, token)

	requireRateLimitedResponse(t, resp)
	require.Empty(t, pub.recorded())
	require.Len(t, f.fake.Tagged("zrokShareToken", token), 5)
	require.Equal(t, before, storeState(t, adminDeleteShareTables...))
}
