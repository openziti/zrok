package controller

import (
	"database/sql"
	"errors"

	"github.com/go-openapi/runtime/middleware"
	"github.com/go-openapi/swag"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/zrok/v2/controller/store"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/admin"
)

type listNamesHandler struct{}

func newListNamesHandler() *listNamesHandler {
	return &listNamesHandler{}
}

func (h *listNamesHandler) Handle(params admin.ListNamesParams, principal *rest_model_zrok.Principal) middleware.Responder {
	if !principal.Admin {
		dl.Error("invalid admin principal")
		return admin.NewListNamesUnauthorized()
	}

	trx, err := str.Begin()
	if err != nil {
		dl.Errorf("error starting transaction: %v", err)
		return admin.NewListNamesInternalServerError()
	}
	defer func() { _ = trx.Rollback() }()

	ns, err := str.FindNamespaceWithToken(params.NamespaceToken, trx)
	if errors.Is(err, sql.ErrNoRows) {
		return admin.NewListNamesNotFound()
	}
	if err != nil {
		dl.Errorf("error finding namespace with token '%s': %v", params.NamespaceToken, err)
		return admin.NewListNamesInternalServerError()
	}

	var accountId *int
	if params.Email != nil {
		account, err := str.FindAccountWithEmail(*params.Email, trx)
		if errors.Is(err, store.ErrAccountNotFound) {
			return admin.NewListNamesNotFound()
		}
		if err != nil {
			dl.Errorf("error finding account with email '%s': %v", *params.Email, err)
			return admin.NewListNamesInternalServerError()
		}
		accountId = &account.Id
	}

	names, err := str.FindNamesWithOwnersForNamespace(ns.Id, accountId, trx)
	if err != nil {
		dl.Errorf("error finding names for namespace '%s': %v", ns.Token, err)
		return admin.NewListNamesInternalServerError()
	}

	out := make([]*admin.ListNamesOKBodyItems0, 0, len(names))
	for _, name := range names {
		shareToken := name.ShareToken
		if shareToken == nil {
			shareToken = swag.String("")
		}
		out = append(out, &admin.ListNamesOKBodyItems0{
			NamespaceToken: swag.String(ns.Token),
			NamespaceName:  swag.String(ns.Name),
			Name:           swag.String(name.Name.Name),
			AccountEmail:   swag.String(name.AccountEmail),
			ShareToken:     shareToken,
			Reserved:       swag.Bool(name.Reserved),
			CreatedAt:      swag.Int64(name.CreatedAt.Unix()),
		})
	}
	return admin.NewListNamesOK().WithPayload(out)
}
