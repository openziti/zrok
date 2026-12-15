package controller

import (
	"github.com/go-openapi/runtime/middleware"
	"github.com/jmoiron/sqlx"
	"github.com/michaelquigley/df/dl"
	rest_model_edge "github.com/openziti/edge-api/rest_model"
	"github.com/openziti/zrok/v2/controller/automation"
	"github.com/openziti/zrok/v2/controller/store"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/share"
)

type updateShareHandler struct{}

func newUpdateShareHandler() *updateShareHandler {
	return &updateShareHandler{}
}

func (h *updateShareHandler) Handle(params share.UpdateShareParams, principal *rest_model_zrok.Principal) middleware.Responder {
	shrToken := params.Body.ShareToken

	trx, err := str.Begin()
	if err != nil {
		dl.Errorf("error starting transaction: %v", err)
		return share.NewUpdateShareInternalServerError()
	}
	defer func() { _ = trx.Rollback() }()

	sshr, err := str.FindShareWithToken(shrToken, trx)
	if err != nil {
		dl.Errorf("share '%v' not found: %v", shrToken, err)
		return share.NewUpdateShareNotFound()
	}

	senvs, err := str.FindEnvironmentsForAccount(int(principal.ID), trx)
	if err != nil {
		dl.Errorf("error finding environments for account '%v': %v", principal.Email, err)
		return share.NewUpdateShareInternalServerError()
	}

	envFound := false
	for _, senv := range senvs {
		if senv.Id == sshr.EnvironmentId {
			envFound = true
			break
		}
	}
	if !envFound {
		dl.Errorf("environment not found for share '%v'", shrToken)
		return share.NewUpdateShareNotFound()
	}

	doCommit := false
	var revokedFrontends []*store.Frontend
	for _, addr := range params.Body.AddAccessGrants {
		acct, err := str.FindAccountWithEmail(addr, trx)
		if err != nil {
			dl.Errorf("error looking up account by email '%v' for user '%v': %v", addr, principal.Email, err)
			return share.NewUpdateShareBadRequest()
		}
		if _, err := str.CreateAccessGrant(sshr.Id, acct.Id, trx); err != nil {
			dl.Errorf("error adding access grant '%v' for share '%v': %v", acct.Email, shrToken, err)
			return share.NewUpdateShareInternalServerError()
		}
		dl.Infof("added access grant '%v' to share '%v'", acct.Email, shrToken)
		doCommit = true
	}

	for _, addr := range params.Body.RemoveAccessGrants {
		acct, err := str.FindAccountWithEmail(addr, trx)
		if err != nil {
			dl.Errorf("error looking up account by email '%v' for user '%v': %v", addr, principal.Email, err)
			return share.NewUpdateShareBadRequest()
		}
		if err := str.DeleteAccessGrantsForShareAndAccount(sshr.Id, acct.Id, trx); err != nil {
			dl.Errorf("error removing access grant '%v' for share '%v': %v", acct.Email, shrToken, err)
			return share.NewUpdateShareInternalServerError()
		}
		dl.Infof("removed access grant '%v' from share '%v'", acct.Email, shrToken)

		revoked, err := revokeAccountFrontendsForShare(sshr, acct.Id, trx)
		if err != nil {
			dl.Errorf("error revoking accesses of '%v' to share '%v': %v", acct.Email, shrToken, err)
			return share.NewUpdateShareInternalServerError()
		}
		revokedFrontends = append(revokedFrontends, revoked...)
		doCommit = true
	}

	if len(revokedFrontends) > 0 {
		ziti, err := automation.NewZitiAutomation(cfg.Ziti)
		if err != nil {
			dl.Error(err)
			return share.NewUpdateShareInternalServerError()
		}
		if err := deleteFrontendDialPolicies(ziti, shrToken, revokedFrontends); err != nil {
			dl.Errorf("error removing revoked access dial policies for share '%v': %v", shrToken, err)
			return share.NewUpdateShareInternalServerError()
		}
	}

	if doCommit {
		if err := trx.Commit(); err != nil {
			dl.Errorf("error committing transaction for share '%v' update: %v", shrToken, err)
			return share.NewUpdateShareInternalServerError()
		}
	}

	return share.NewUpdateShareOK()
}

func deleteFrontendDialPolicies(ziti *automation.ZitiAutomation, shrToken string, fes []*store.Frontend) error {
	for _, fe := range fes {
		filter := automation.BuildTagFilter("zrokShareToken", shrToken) + " and " + automation.BuildTagFilter("zrokFrontendToken", fe.Token)
		if err := ziti.ServicePolicies.DeleteByTagAndType(filter, rest_model_edge.DialBindDial); err != nil {
			return err
		}
		dl.Infof("revoked access frontend '%v' to share '%v'", fe.Token, shrToken)
	}
	return nil
}

func revokeAccountFrontendsForShare(shr *store.Share, acctId int, trx *sqlx.Tx) ([]*store.Frontend, error) {
	shrEnv, err := str.GetEnvironment(shr.EnvironmentId, trx)
	if err != nil {
		return nil, err
	}
	if shrEnv.AccountId != nil && *shrEnv.AccountId == acctId {
		return nil, nil
	}
	fes, err := str.FindFrontendsForPrivateShare(shr.Id, trx)
	if err != nil {
		return nil, err
	}
	var revoked []*store.Frontend
	for _, fe := range fes {
		if fe.EnvironmentId == nil {
			continue
		}
		feEnv, err := str.GetEnvironment(*fe.EnvironmentId, trx)
		if err != nil {
			return nil, err
		}
		if feEnv.AccountId == nil || *feEnv.AccountId != acctId {
			continue
		}
		if err := str.DeleteFrontend(fe.Id, trx); err != nil {
			return nil, err
		}
		revoked = append(revoked, fe)
	}
	return revoked, nil
}
