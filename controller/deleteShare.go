package controller

import (
	"database/sql"
	"errors"

	"github.com/go-openapi/runtime/middleware"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/zrok/v2/controller/automation"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/admin"
)

// deleteShareHandler ends any account's share by token. it tears the share down through teardownShare,
// as unshare does for the account's own, and repeats no part of the teardown. it evicts and does not
// ban: an account that may still use the namespace can create the share again.
type deleteShareHandler struct{}

func newDeleteShareHandler() *deleteShareHandler {
	return &deleteShareHandler{}
}

func (h *deleteShareHandler) Handle(params admin.DeleteShareParams, principal *rest_model_zrok.Principal) middleware.Responder {
	if !principal.Admin {
		dl.Error("invalid admin principal")
		return admin.NewDeleteShareUnauthorized()
	}

	trx, err := str.Begin()
	if err != nil {
		dl.Errorf("error starting transaction: %v", err)
		return admin.NewDeleteShareInternalServerError()
	}
	defer func() { _ = trx.Rollback() }()

	shr, err := str.FindShareWithToken(params.ShareToken, trx)
	if errors.Is(err, sql.ErrNoRows) {
		return admin.NewDeleteShareNotFound()
	}
	if err != nil {
		dl.Errorf("error finding share '%s': %v", params.ShareToken, err)
		return admin.NewDeleteShareInternalServerError()
	}

	owner := ""
	env, err := str.GetEnvironment(shr.EnvironmentId, trx)
	if err != nil {
		dl.Errorf("error finding environment for share '%s': %v", shr.Token, err)
		return admin.NewDeleteShareInternalServerError()
	}
	if env.AccountId != nil {
		acct, err := str.GetAccount(*env.AccountId, trx)
		if err != nil {
			dl.Errorf("error finding account for share '%s': %v", shr.Token, err)
			return admin.NewDeleteShareInternalServerError()
		}
		owner = acct.Email
	}

	ziti, err := automation.NewZitiAutomation(cfg.Ziti)
	if err != nil {
		dl.Errorf("error getting automation client for share '%s': %v", shr.Token, err)
		if automation.IsRateLimited(err) {
			return admin.NewDeleteShareServiceUnavailable().WithRetryAfter(rateLimitedRetryAfter)
		}
		return admin.NewDeleteShareInternalServerError()
	}

	updates, err := teardownShare(shr, trx, ziti)
	if err != nil {
		dl.Errorf("error tearing down share '%s': %v", shr.Token, err)
		if automation.IsRateLimited(err) {
			return admin.NewDeleteShareServiceUnavailable().WithRetryAfter(rateLimitedRetryAfter)
		}
		return admin.NewDeleteShareInternalServerError()
	}

	if err := trx.Commit(); err != nil {
		dl.Errorf("error committing transaction for share '%s': %v", shr.Token, err)
		return admin.NewDeleteShareInternalServerError()
	}
	publishMappingUpdates(updates)

	dl.Infof("deleted share '%s' owned by account '%s'", shr.Token, owner)
	return admin.NewDeleteShareOK()
}
