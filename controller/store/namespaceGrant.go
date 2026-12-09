package store

import (
	"github.com/jmoiron/sqlx"
	"github.com/pkg/errors"
)

type NamespaceGrant struct {
	Model
	NamespaceId int
	AccountId   int
}

func (str *Store) CreateNamespaceGrant(ng *NamespaceGrant, trx *sqlx.Tx) (int, error) {
	stmt, err := trx.Prepare("insert into namespace_grants (namespace_id, account_id) values ($1, $2) returning id")
	if err != nil {
		return 0, errors.Wrap(err, "error preparing namespace grant insert statement")
	}
	var id int
	if err := stmt.QueryRow(ng.NamespaceId, ng.AccountId).Scan(&id); err != nil {
		return 0, errors.Wrap(err, "error executing namespace grant insert statement")
	}
	return id, nil
}

func (str *Store) GetNamespaceGrant(id int, trx *sqlx.Tx) (*NamespaceGrant, error) {
	ng := &NamespaceGrant{}
	if err := trx.QueryRowx("select * from namespace_grants where id = $1 and not deleted", id).StructScan(ng); err != nil {
		return nil, errors.Wrap(err, "error selecting namespace grant by id")
	}
	return ng, nil
}

func (str *Store) FindNamespaceGrantsForAccount(accountId int, trx *sqlx.Tx) ([]*NamespaceGrant, error) {
	rows, err := trx.Queryx("select * from namespace_grants where account_id = $1 and not deleted", accountId)
	if err != nil {
		return nil, errors.Wrap(err, "error finding namespace grants for account")
	}
	var grants []*NamespaceGrant
	for rows.Next() {
		ng := &NamespaceGrant{}
		if err := rows.StructScan(&ng); err != nil {
			return nil, errors.Wrap(err, "error scanning namespace grant")
		}
		grants = append(grants, ng)
	}
	return grants, nil
}

func (str *Store) FindNamespaceGrantsForNamespace(namespaceId int, trx *sqlx.Tx) ([]*NamespaceGrant, error) {
	rows, err := trx.Queryx("select * from namespace_grants where namespace_id = $1 and not deleted", namespaceId)
	if err != nil {
		return nil, errors.Wrap(err, "error finding namespace grants for namespace")
	}
	var grants []*NamespaceGrant
	for rows.Next() {
		ng := &NamespaceGrant{}
		if err := rows.StructScan(&ng); err != nil {
			return nil, errors.Wrap(err, "error scanning namespace grant")
		}
		grants = append(grants, ng)
	}
	return grants, nil
}

func (str *Store) CheckNamespaceGrant(namespaceId, accountId int, trx *sqlx.Tx) (bool, error) {
	var count int
	if err := trx.QueryRow("select count(*) from namespace_grants where namespace_id = $1 and account_id = $2 and not deleted", namespaceId, accountId).Scan(&count); err != nil {
		return false, errors.Wrap(err, "error checking namespace grant")
	}
	return count > 0, nil
}

func (str *Store) DeleteNamespaceGrant(id int, trx *sqlx.Tx) error {
	stmt, err := trx.Prepare("update namespace_grants set updated_at = current_timestamp, deleted = true where id = $1")
	if err != nil {
		return errors.Wrap(err, "error preparing namespace grant delete statement")
	}
	_, err = stmt.Exec(id)
	if err != nil {
		return errors.Wrap(err, "error executing namespace grant delete statement")
	}
	return nil
}

// DeleteNamespaceGrantsForNamespace soft-deletes every live grant on the namespace and returns how many it
// deleted.
func (str *Store) DeleteNamespaceGrantsForNamespace(namespaceId int, trx *sqlx.Tx) (int64, error) {
	res, err := trx.Exec("update namespace_grants set updated_at = current_timestamp, deleted = true where namespace_id = $1 and not deleted", namespaceId)
	if err != nil {
		return 0, errors.Wrap(err, "error executing namespace grants delete for namespace statement")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, errors.Wrap(err, "error reading namespace grants deleted for namespace")
	}
	return n, nil
}

// NamespaceGrantRepairDetail is a live grant of a deleted namespace, found by the store repair sweep.
type NamespaceGrantRepairDetail struct {
	Id             int    `db:"id"`
	AccountId      int    `db:"account_id"`
	NamespaceToken string `db:"namespace_token"`
}

// a live grant whose namespace is deleted.
const grantsOfDeletedNamespacesWhere = `where not ng.deleted
	  and exists (select 1 from namespaces dns where dns.id = ng.namespace_id and dns.deleted)`

// CountGrantsOfDeletedNamespaces counts the live grants whose namespace is deleted.
func (str *Store) CountGrantsOfDeletedNamespaces(trx *sqlx.Tx) (int, error) {
	var count int
	if err := trx.QueryRow("select count(*) from namespace_grants ng " + grantsOfDeletedNamespacesWhere).Scan(&count); err != nil {
		return 0, errors.Wrap(err, "error counting grants of deleted namespaces")
	}
	return count, nil
}

// FindGrantsOfDeletedNamespaces lists, lowest id first, up to limit live grants whose namespace is deleted.
func (str *Store) FindGrantsOfDeletedNamespaces(limit int, trx *sqlx.Tx) ([]*NamespaceGrantRepairDetail, error) {
	sql := `select ng.id, ng.account_id, ns.token as namespace_token
	        from namespace_grants ng
	        join namespaces ns on ng.namespace_id = ns.id
	        ` + grantsOfDeletedNamespacesWhere + ` order by ng.id limit $1`
	var grants []*NamespaceGrantRepairDetail
	if err := trx.Select(&grants, sql, limit); err != nil {
		return nil, errors.Wrap(err, "error finding grants of deleted namespaces")
	}
	return grants, nil
}

// DeleteNamespaceGrants soft-deletes the live grants among ids and returns how many it deleted.
func (str *Store) DeleteNamespaceGrants(ids []int, trx *sqlx.Tx) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	query, args, err := sqlx.In("update namespace_grants set updated_at = current_timestamp, deleted = true where id in (?) and not deleted", ids)
	if err != nil {
		return 0, errors.Wrap(err, "error building namespace grants delete statement")
	}
	res, err := trx.Exec(trx.Rebind(query), args...)
	if err != nil {
		return 0, errors.Wrap(err, "error executing namespace grants delete statement")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, errors.Wrap(err, "error reading namespace grants deleted")
	}
	return n, nil
}
