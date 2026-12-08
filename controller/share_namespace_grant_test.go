package controller

import (
	"testing"

	"github.com/openziti/zrok/v2/controller/store"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	shareops "github.com/openziti/zrok/v2/rest_server_zrok/operations/share"
	"github.com/stretchr/testify/require"
)

const notGrantedPrivate = "account 'owner@example.com' is not granted access to namespace 'private'"

// addClosedNamespace adds the closed namespace 'private' to the share-create fixture and maps it to the
// fixture's frontend, so a share selecting it gets a dial policy as one on 'public' does.
func addClosedNamespace(t *testing.T) int {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	nsID, err := str.CreateNamespace(&store.Namespace{Token: "private", Name: "private.example.com", Description: "closed namespace", Open: false}, trx)
	require.NoError(t, err)
	fe, err := str.FindFrontendWithToken("frontend", trx)
	require.NoError(t, err)
	_, err = str.CreateNamespaceFrontendMapping(nsID, fe.Id, false, trx)
	require.NoError(t, err)
	require.NoError(t, trx.Commit())
	return nsID
}

// setNamespaceOpen opens or closes the namespace with the given id.
func setNamespaceOpen(t *testing.T, nsID int, open bool) {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	ns, err := str.GetNamespace(nsID, trx)
	require.NoError(t, err)
	ns.Open = open
	require.NoError(t, str.UpdateNamespace(ns, trx))
	require.NoError(t, trx.Commit())
}

// grantNamespace grants the account on the namespace and returns the grant id.
func grantNamespace(t *testing.T, nsID, accountID int) int {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	id, err := str.CreateNamespaceGrant(&store.NamespaceGrant{NamespaceId: nsID, AccountId: accountID}, trx)
	require.NoError(t, err)
	require.NoError(t, trx.Commit())
	return id
}

// revokeGrant removes a grant the way 'zrok2 admin delete namespace-grant' does.
func revokeGrant(t *testing.T, grantID int) {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	require.NoError(t, str.DeleteNamespaceGrant(grantID, trx))
	require.NoError(t, trx.Commit())
}

// reserveName reserves name in the namespace for the account and returns its id.
func reserveName(t *testing.T, nsID, accountID int, name string) int {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	id, err := str.CreateName(&store.Name{NamespaceId: nsID, Name: name, AccountId: accountID, Reserved: true}, trx)
	require.NoError(t, err)
	require.NoError(t, trx.Commit())
	return id
}

// addAccount creates another account and returns its id.
func addAccount(t *testing.T, email string) int {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	id, err := str.CreateAccount(&store.Account{Email: email, Salt: "salt", Password: "password", Token: email + "-token"}, trx)
	require.NoError(t, err)
	require.NoError(t, trx.Commit())
	return id
}

func privateShareRequestFor(name string) *rest_model_zrok.ShareRequest {
	req := publicShareRequest(string(store.OpenPermissionMode))
	req.NameSelections = []*rest_model_zrok.NameSelection{{NamespaceToken: "private", Name: name}}
	return req
}

// requireRefusedNotGranted asserts the share create was answered 409 with the not-granted message and
// left nothing behind: no share, no mapping on the name, and no create against openziti.
func requireRefusedNotGranted(t *testing.T, f *shareCreateFixture, resp interface{}, nameID int) {
	t.Helper()
	conflict, ok := resp.(*shareops.ShareConflict)
	require.True(t, ok, "%T", resp)
	require.Equal(t, notGrantedPrivate, string(conflict.Payload))
	f.requireNoShares(t)
	if nameID != 0 {
		requireNameMappings(t, nameID, map[int]bool{})
	}
	created, _ := f.fake.Log()
	require.Empty(t, created)
}

func requireShareCreated(t *testing.T, resp interface{}, endpoint string) {
	t.Helper()
	created, ok := resp.(*shareops.ShareCreated)
	require.True(t, ok, "%T", resp)
	if endpoint != "" {
		require.Equal(t, []string{endpoint}, created.Payload.FrontendProxyEndpoints)
	}
}

func TestShareCreateRefusesReservedNameAfterGrantRemoved(t *testing.T) {
	f := setupShareCreateFixture(t)
	nsID := addClosedNamespace(t)
	grantID := grantNamespace(t, nsID, int(f.principal.ID))
	nameID := reserveName(t, nsID, int(f.principal.ID), "demo")
	revokeGrant(t, grantID)

	resp := f.share(privateShareRequestFor("demo"))

	requireRefusedNotGranted(t, f, resp, nameID)
}

func TestShareCreateRefusesNameReservedBeforeNamespaceClosed(t *testing.T) {
	f := setupShareCreateFixture(t)
	nsID := addClosedNamespace(t)
	setNamespaceOpen(t, nsID, true)
	nameID := reserveName(t, nsID, int(f.principal.ID), "demo")
	setNamespaceOpen(t, nsID, false)

	resp := f.share(privateShareRequestFor("demo"))

	requireRefusedNotGranted(t, f, resp, nameID)
}

// an account without access learns nothing about which names exist in a closed namespace.
func TestShareCreateNotGrantedAnswerIsSameForExistingAndMissingNames(t *testing.T) {
	f := setupShareCreateFixture(t)
	nsID := addClosedNamespace(t)
	other := addAccount(t, "other@example.com")
	grantNamespace(t, nsID, other)
	nameID := reserveName(t, nsID, other, "taken")

	existing := f.share(privateShareRequestFor("taken"))
	requireRefusedNotGranted(t, f, existing, nameID)

	missing := f.share(privateShareRequestFor("absent"))
	requireRefusedNotGranted(t, f, missing, 0)

	require.Equal(t, existing.(*shareops.ShareConflict).Payload, missing.(*shareops.ShareConflict).Payload)
}

func TestShareCreateAllowedAfterGrantRestored(t *testing.T) {
	f := setupShareCreateFixture(t)
	nsID := addClosedNamespace(t)
	grantID := grantNamespace(t, nsID, int(f.principal.ID))
	reserveName(t, nsID, int(f.principal.ID), "demo")
	revokeGrant(t, grantID)
	grantNamespace(t, nsID, int(f.principal.ID))

	resp := f.share(privateShareRequestFor("demo"))

	requireShareCreated(t, resp, "demo.private.example.com")
}

func TestShareCreateRefusesAllocatedNameWithoutGrantControl(t *testing.T) {
	f := setupShareCreateFixture(t)
	addClosedNamespace(t)

	resp := f.share(privateShareRequestFor(""))

	requireRefusedNotGranted(t, f, resp, 0)
}

func TestShareCreateGrantedOwnNameControl(t *testing.T) {
	f := setupShareCreateFixture(t)
	nsID := addClosedNamespace(t)
	grantNamespace(t, nsID, int(f.principal.ID))
	reserveName(t, nsID, int(f.principal.ID), "demo")

	resp := f.share(privateShareRequestFor("demo"))

	requireShareCreated(t, resp, "demo.private.example.com")
}

func TestShareCreateGrantedAllocatedNameControl(t *testing.T) {
	f := setupShareCreateFixture(t)
	nsID := addClosedNamespace(t)
	grantNamespace(t, nsID, int(f.principal.ID))

	resp := f.share(privateShareRequestFor(""))

	requireShareCreated(t, resp, "")
}

// the access rule is stated twice: accountMayUseNamespace in the controller and FindNamespacesForAccount
// in SQL. walk both through the same states and require them to agree for every live namespace.
func TestAccessRuleAgreesWithNamespaceListing(t *testing.T) {
	f := setupShareCreateFixture(t)
	acct := int(f.principal.ID)
	other := addAccount(t, "other@example.com")

	trx, err := str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()

	create := func(token string, open bool) int {
		id, err := str.CreateNamespace(&store.Namespace{Token: token, Name: token + ".example.com", Open: open}, trx)
		require.NoError(t, err)
		return id
	}
	grant := func(nsID, accountID int) int {
		id, err := str.CreateNamespaceGrant(&store.NamespaceGrant{NamespaceId: nsID, AccountId: accountID}, trx)
		require.NoError(t, err)
		return id
	}

	create("open", true)
	grant(create("granted", false), acct)
	require.NoError(t, str.DeleteNamespaceGrant(grant(create("revoked", false), acct), trx))
	regranted := create("regranted", false)
	require.NoError(t, str.DeleteNamespaceGrant(grant(regranted, acct), trx))
	grant(regranted, acct)
	grant(create("others", false), other)
	create("closed", false)
	deleted := create("deleted", false)
	grant(deleted, acct)
	require.NoError(t, str.DeleteNamespace(deleted, trx))

	listed, err := str.FindNamespacesForAccount(acct, trx)
	require.NoError(t, err)
	inListing := make(map[int]bool)
	for _, ns := range listed {
		inListing[ns.Id] = true
	}

	all, err := str.FindNamespaces(trx)
	require.NoError(t, err)
	want := map[string]bool{"public": true, "open": true, "granted": true, "revoked": false, "regranted": true, "others": false, "closed": false}
	require.Len(t, all, len(want))
	for _, ns := range all {
		may, err := accountMayUseNamespace(ns, acct, trx)
		require.NoError(t, err)
		require.Equal(t, want[ns.Token], may, "rule for namespace '%v'", ns.Token)
		require.Equal(t, may, inListing[ns.Id], "listing for namespace '%v'", ns.Token)
	}
	require.Len(t, listed, 4)
}

func TestListAllNamesOmitsNamespaceAfterGrantRemoved(t *testing.T) {
	f := setupShareCreateFixture(t)
	nsID := addClosedNamespace(t)
	grantID := grantNamespace(t, nsID, int(f.principal.ID))
	reserveName(t, nsID, int(f.principal.ID), "demo")
	publicNS := func() int {
		trx, err := str.Begin()
		require.NoError(t, err)
		defer func() { _ = trx.Rollback() }()
		ns, err := str.FindNamespaceWithToken("public", trx)
		require.NoError(t, err)
		return ns.Id
	}()
	reserveName(t, publicNS, int(f.principal.ID), "open-name")

	list := func() []string {
		resp := newListAllNamesHandler().Handle(shareops.ListAllNamesParams{}, f.principal)
		ok, isOK := resp.(*shareops.ListAllNamesOK)
		require.True(t, isOK, "%T", resp)
		var out []string
		for _, n := range ok.Payload {
			out = append(out, n.NamespaceToken+"/"+n.Name)
		}
		return out
	}

	require.ElementsMatch(t, []string{"private/demo", "public/open-name"}, list())
	revokeGrant(t, grantID)
	require.Equal(t, []string{"public/open-name"}, list())
}

// nameEndpointsFixture is a closed namespace holding the name 'demo', owned by the fixture's account.
type nameEndpointsFixture struct {
	f      *shareCreateFixture
	nsID   int
	nameID int
}

func setupNameEndpointsFixture(t *testing.T, granted bool) *nameEndpointsFixture {
	t.Helper()
	f := setupShareCreateFixture(t)
	nsID := addClosedNamespace(t)
	if granted {
		grantNamespace(t, nsID, int(f.principal.ID))
	}
	nameID := reserveName(t, nsID, int(f.principal.ID), "demo")
	return &nameEndpointsFixture{f: f, nsID: nsID, nameID: nameID}
}

// names returns the live names in the fixture's namespace, by name and reserved state.
func (nf *nameEndpointsFixture) names(t *testing.T) map[string]bool {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()
	names, err := str.FindNamesForNamespace(nf.nsID, trx)
	require.NoError(t, err)
	out := make(map[string]bool)
	for _, n := range names {
		out[n.Name] = n.Reserved
	}
	return out
}

func (nf *nameEndpointsFixture) create(name string) interface{} {
	return newCreateShareNameHandler().Handle(shareops.CreateShareNameParams{Body: shareops.CreateShareNameBody{NamespaceToken: "private", Name: name}}, nf.f.principal)
}

func (nf *nameEndpointsFixture) update(reserved bool) interface{} {
	return newUpdateShareNameHandler().Handle(shareops.UpdateShareNameParams{Body: shareops.UpdateShareNameBody{NamespaceToken: "private", Name: "demo", Reserved: reserved}}, nf.f.principal)
}

func (nf *nameEndpointsFixture) delete() interface{} {
	return newDeleteShareNameHandler().Handle(shareops.DeleteShareNameParams{Body: shareops.DeleteShareNameBody{NamespaceToken: "private", Name: "demo"}}, nf.f.principal)
}

func (nf *nameEndpointsFixture) list() interface{} {
	return newListNamesForNamespaceHandler().Handle(shareops.ListNamesForNamespaceParams{NamespaceToken: "private"}, nf.f.principal)
}

func TestNameEndpointsRefuseAccountWithoutGrant(t *testing.T) {
	nf := setupNameEndpointsFixture(t, false)
	before := map[string]bool{"demo": true}
	require.Equal(t, before, nf.names(t))

	require.IsType(t, &shareops.CreateShareNameUnauthorized{}, nf.create("other"))
	require.Equal(t, before, nf.names(t))

	require.IsType(t, &shareops.UpdateShareNameUnauthorized{}, nf.update(false))
	require.Equal(t, before, nf.names(t))

	require.IsType(t, &shareops.DeleteShareNameUnauthorized{}, nf.delete())
	require.Equal(t, before, nf.names(t))

	require.IsType(t, &shareops.ListNamesForNamespaceUnauthorized{}, nf.list())
}

func TestNameEndpointsServeGrantedAccount(t *testing.T) {
	nf := setupNameEndpointsFixture(t, true)

	require.IsType(t, &shareops.CreateShareNameCreated{}, nf.create("other"))
	require.Equal(t, map[string]bool{"demo": true, "other": true}, nf.names(t))

	listed, ok := nf.list().(*shareops.ListNamesForNamespaceOK)
	require.True(t, ok)
	require.Len(t, listed.Payload, 2)

	require.IsType(t, &shareops.UpdateShareNameOK{}, nf.update(false))
	require.Equal(t, map[string]bool{"demo": false, "other": true}, nf.names(t))

	require.IsType(t, &shareops.DeleteShareNameOK{}, nf.delete())
	require.Equal(t, map[string]bool{"other": true}, nf.names(t))
}
