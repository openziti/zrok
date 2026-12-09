package controller

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-openapi/runtime/middleware"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/admin"
)

type deleteNameHandler struct{}

func newDeleteNameHandler() *deleteNameHandler {
	return &deleteNameHandler{}
}

func (h *deleteNameHandler) Handle(params admin.DeleteNameParams, principal *rest_model_zrok.Principal) middleware.Responder {
	if !principal.Admin {
		dl.Error("invalid admin principal")
		return admin.NewDeleteNameUnauthorized()
	}

	trx, err := str.Begin()
	if err != nil {
		dl.Errorf("error starting transaction: %v", err)
		return admin.NewDeleteNameInternalServerError()
	}
	defer func() { _ = trx.Rollback() }()

	ns, err := str.FindNamespaceWithToken(params.NamespaceToken, trx)
	if errors.Is(err, sql.ErrNoRows) {
		return admin.NewDeleteNameNotFound()
	}
	if err != nil {
		dl.Errorf("error finding namespace with token '%s': %v", params.NamespaceToken, err)
		return admin.NewDeleteNameInternalServerError()
	}

	name, err := str.FindNameByNamespaceAndName(ns.Id, params.Name, trx)
	if errors.Is(err, sql.ErrNoRows) {
		return admin.NewDeleteNameNotFound()
	}
	if err != nil {
		dl.Errorf("error finding name '%s' in namespace '%s': %v", params.Name, ns.Token, err)
		return admin.NewDeleteNameInternalServerError()
	}

	conflict, unbinds, err := healSeveredName(ns, name, trx)
	if err != nil {
		dl.Errorf("error healing severed name '%s' in namespace '%s': %v", params.Name, ns.Token, err)
		return admin.NewDeleteNameInternalServerError()
	}
	if conflict != nil {
		message := fmt.Sprintf("name '%s' in namespace '%s' is in use by share '%s'; run 'zrok2 admin delete share %s' to end it",
			conflict.name, conflict.namespace, conflict.shareToken, conflict.shareToken)
		return admin.NewDeleteNameConflict().WithPayload(rest_model_zrok.ErrorMessage(message))
	}

	owner, err := str.GetAccount(name.AccountId, trx)
	if err != nil {
		dl.Errorf("error finding account for name '%s' in namespace '%s': %v", params.Name, ns.Token, err)
		return admin.NewDeleteNameInternalServerError()
	}
	if err := str.DeleteName(name.Id, trx); err != nil {
		dl.Errorf("error deleting name '%s' in namespace '%s': %v", params.Name, ns.Token, err)
		return admin.NewDeleteNameInternalServerError()
	}
	if err := trx.Commit(); err != nil {
		dl.Errorf("error committing transaction: %v", err)
		return admin.NewDeleteNameInternalServerError()
	}
	publishMappingUpdates(unbinds)

	dl.Infof("deleted name '%s' in namespace '%s' owned by account '%s'", params.Name, ns.Token, owner.Email)
	return admin.NewDeleteNameOK()
}
