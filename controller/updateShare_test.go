package controller

import (
	"testing"

	rest_model_edge "github.com/openziti/edge-api/rest_model"
	"github.com/openziti/zrok/v2/controller/automation"
	"github.com/openziti/zrok/v2/controller/automation/zitifake"
	"github.com/openziti/zrok/v2/controller/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRevokeAccountFrontendsForShare(t *testing.T) {
	testStore := newTestControllerStore(t)
	_, ownerEnv := newTestPrincipalWithEnvironment(t, testStore, "owner@test.com", "owner-env")
	revokedPrincipal, revokedEnv := newTestPrincipalWithEnvironment(t, testStore, "revoked@test.com", "revoked-env")
	_, otherEnv := newTestPrincipalWithEnvironment(t, testStore, "other@test.com", "other-env")

	trx, err := testStore.Begin()
	require.NoError(t, err)
	shrId, err := testStore.CreateShare(ownerEnv.Id, &store.Share{ZId: "shr-zid", Token: "shr", ShareMode: "private", BackendMode: "proxy", PermissionMode: store.ClosedPermissionMode}, trx)
	require.NoError(t, err)
	otherShrId, err := testStore.CreateShare(ownerEnv.Id, &store.Share{ZId: "other-shr-zid", Token: "other-shr", ShareMode: "private", BackendMode: "proxy", PermissionMode: store.ClosedPermissionMode}, trx)
	require.NoError(t, err)
	shr, err := testStore.FindShareWithToken("shr", trx)
	require.NoError(t, err)
	newFe := func(envId, shareId int, token string) int {
		id, err := testStore.CreateFrontend(envId, &store.Frontend{PrivateShareId: &shareId, Token: token, ZId: token + "-zid", PermissionMode: store.ClosedPermissionMode}, trx)
		require.NoError(t, err)
		return id
	}
	revokedFe := newFe(revokedEnv.Id, shrId, "revoked-fe")
	revokedOtherShrFe := newFe(revokedEnv.Id, otherShrId, "revoked-other-shr-fe")
	otherFe := newFe(otherEnv.Id, shrId, "other-fe")
	ownerFe := newFe(ownerEnv.Id, shrId, "owner-fe")

	revoked, err := revokeAccountFrontendsForShare(shr, int(revokedPrincipal.ID), trx)
	require.NoError(t, err)
	require.Len(t, revoked, 1)
	assert.Equal(t, "revoked-fe", revoked[0].Token)

	ownerRevoked, err := revokeAccountFrontendsForShare(shr, *ownerEnv.AccountId, trx)
	require.NoError(t, err)
	assert.Empty(t, ownerRevoked)
	require.NoError(t, trx.Commit())

	assertFrontendDeletedState(t, testStore, revokedFe, true)
	assertFrontendDeletedState(t, testStore, revokedOtherShrFe, false)
	assertFrontendDeletedState(t, testStore, otherFe, false)
	assertFrontendDeletedState(t, testStore, ownerFe, false)
}

func TestDeleteFrontendDialPolicies(t *testing.T) {
	for _, gen := range zitifake.Generations {
		t.Run(gen.Name, func(t *testing.T) {
			fake := zitifake.New()
			t.Cleanup(fake.Close)
			fake.IntegerTypeMatchesNothing(gen.IntegerTypeMatchesNothing)
			feTags := func(feToken string) *rest_model_edge.Tags {
				return automation.ZrokShareTags("shr").WithTag("zrokFrontendToken", feToken).ToRestModel()
			}
			fake.SeedPolicyWithID("revoked-dial", "revoked-dial", feTags("revoked-fe"), rest_model_edge.DialBindDial)
			fake.SeedPolicyWithID("revoked-bind", "revoked-bind", feTags("revoked-fe"), rest_model_edge.DialBindBind)
			fake.SeedPolicyWithID("other-dial", "other-dial", feTags("other-fe"), rest_model_edge.DialBindDial)
			ziti := automation.NewZitiAutomationWithEdge(fake.Edge())

			require.NoError(t, deleteFrontendDialPolicies(ziti, "shr", []*store.Frontend{{Token: "revoked-fe"}}))

			_, deleted := fake.Log()
			assert.Equal(t, []string{zitifake.ServicePolicies + "/revoked-dial"}, deleted)
			assert.True(t, fake.Has(zitifake.ServicePolicies, "revoked-bind"))
			assert.True(t, fake.Has(zitifake.ServicePolicies, "other-dial"))
		})
	}
}
