package controller

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-openapi/runtime/middleware"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/admin"
)

// deleteNamespaceConflictListed is how many held names the namespace delete's refusal lists by name.
const deleteNamespaceConflictListed = 10

type deleteNamespaceHandler struct{}

func newDeleteNamespaceHandler() *deleteNamespaceHandler {
	return &deleteNamespaceHandler{}
}

// Handle deletes a namespace once no share is running on it, and takes its names, grants and frontend
// mappings with it. each live name is asked of healSeveredName, which releases a name whose share is gone
// and reports a name a live share holds; any held name refuses the delete with 409, and the rollback
// discards the heals made on the way. the names are healed before the namespace frontend mappings are
// deleted, because healSeveredName finds the namespace's dynamic frontends through those mappings. the
// pass is one transaction, linear in the namespace's names.
func (h *deleteNamespaceHandler) Handle(params admin.DeleteNamespaceParams, principal *rest_model_zrok.Principal) middleware.Responder {
	if !principal.Admin {
		dl.Errorf("invalid admin principal")
		return admin.NewDeleteNamespaceUnauthorized()
	}

	trx, err := str.Begin()
	if err != nil {
		dl.Errorf("error starting transaction: %v", err)
		return admin.NewDeleteNamespaceInternalServerError()
	}
	defer func() { _ = trx.Rollback() }()

	ns, err := str.FindNamespaceWithToken(params.Body.NamespaceToken, trx)
	if errors.Is(err, sql.ErrNoRows) {
		return admin.NewDeleteNamespaceNotFound()
	}
	if err != nil {
		dl.Errorf("error finding namespace with token '%s': %v", params.Body.NamespaceToken, err)
		return admin.NewDeleteNamespaceInternalServerError()
	}

	names, err := str.FindNamesForNamespace(ns.Id, trx)
	if err != nil {
		dl.Errorf("error finding names for namespace '%s': %v", ns.Token, err)
		return admin.NewDeleteNamespaceInternalServerError()
	}
	var conflicts []*severedNameConflict
	var unbinds []pendingMappingUpdate
	nameIds := make([]int, 0, len(names))
	for _, name := range names {
		conflict, healed, err := healSeveredName(ns, name, trx)
		if err != nil {
			dl.Errorf("error healing severed name '%s' in namespace '%s': %v", name.Name, ns.Token, err)
			return admin.NewDeleteNamespaceInternalServerError()
		}
		if conflict != nil {
			conflicts = append(conflicts, conflict)
			continue
		}
		unbinds = append(unbinds, healed...)
		nameIds = append(nameIds, name.Id)
	}
	if len(conflicts) > 0 {
		return admin.NewDeleteNamespaceConflict().WithPayload(rest_model_zrok.ErrorMessage(deleteNamespaceConflictMessage(ns.Token, conflicts)))
	}

	if _, err := str.DeleteNames(nameIds, trx); err != nil {
		dl.Errorf("error deleting names of namespace '%s': %v", ns.Token, err)
		return admin.NewDeleteNamespaceInternalServerError()
	}
	grants, err := str.DeleteNamespaceGrantsForNamespace(ns.Id, trx)
	if err != nil {
		dl.Errorf("error deleting grants of namespace '%s': %v", ns.Token, err)
		return admin.NewDeleteNamespaceInternalServerError()
	}
	mappings, err := str.DeleteNamespaceFrontendMappingsForNamespace(ns.Id, trx)
	if err != nil {
		dl.Errorf("error deleting frontend mappings of namespace '%s': %v", ns.Token, err)
		return admin.NewDeleteNamespaceInternalServerError()
	}
	if err := str.DeleteNamespace(ns.Id, trx); err != nil {
		dl.Errorf("error deleting namespace '%s': %v", ns.Token, err)
		return admin.NewDeleteNamespaceInternalServerError()
	}

	if err := trx.Commit(); err != nil {
		dl.Errorf("error committing transaction: %v", err)
		return admin.NewDeleteNamespaceInternalServerError()
	}
	publishMappingUpdates(unbinds)

	dl.Infof("deleted namespace '%s' with '%d' names, '%d' grants and '%d' frontend mappings", ns.Token, len(nameIds), grants, mappings)
	return admin.NewDeleteNamespaceOK()
}

// deleteNamespaceConflictMessage names the namespace, how many of its names running shares hold, up to
// deleteNamespaceConflictListed of them with their shares, how many more there are, and the remedy.
func deleteNamespaceConflictMessage(namespaceToken string, conflicts []*severedNameConflict) string {
	var listed []string
	for i, c := range conflicts {
		if i == deleteNamespaceConflictListed {
			break
		}
		listed = append(listed, fmt.Sprintf("'%s' (share '%s')", c.name, c.shareToken))
	}
	message := fmt.Sprintf("namespace '%s' has running shares on '%d' of its names: %s", namespaceToken, len(conflicts), strings.Join(listed, ", "))
	if more := len(conflicts) - len(listed); more > 0 {
		message += fmt.Sprintf(", and '%d' more", more)
	}
	return message + "; run 'zrok2 admin delete share <shareToken>' for each, then delete the namespace"
}
