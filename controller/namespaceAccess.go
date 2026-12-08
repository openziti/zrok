package controller

import (
	"github.com/jmoiron/sqlx"
	"github.com/openziti/zrok/v2/controller/store"
)

// accountMayUseNamespace is the access rule for namespaces: an account may use a namespace when the
// namespace is open, or when the account holds a live grant on it. every place that lets an account act in
// a namespace asks it here: share create, for each name selection, and the account's name endpoints.
//
// the account's namespace listing, store.FindNamespacesForAccount, states the same rule in SQL and cannot
// call this function; TestAccessRuleAgreesWithNamespaceListing binds the two statements together. change
// both or neither.
func accountMayUseNamespace(ns *store.Namespace, accountId int, trx *sqlx.Tx) (bool, error) {
	if ns.Open {
		return true, nil
	}
	return str.CheckNamespaceGrant(ns.Id, accountId, trx)
}
