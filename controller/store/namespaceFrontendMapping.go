package store

import (
	"github.com/jmoiron/sqlx"
	"github.com/pkg/errors"
)

type NamespaceFrontendMapping struct {
	Model
	NamespaceId int
	FrontendId  int
	IsDefault   bool
}

func (str *Store) CreateNamespaceFrontendMapping(nsId, feId int, isDefault bool, trx *sqlx.Tx) (int, error) {
	stmt, err := trx.Prepare("insert into namespace_frontend_mappings (namespace_id, frontend_id, is_default) values ($1, $2, $3) returning id")
	if err != nil {
		return 0, errors.Wrap(err, "error preparing namespace frontend mapping insert statement")
	}
	var id int
	if err := stmt.QueryRow(nsId, feId, isDefault).Scan(&id); err != nil {
		return 0, errors.Wrap(err, "error executing namespace frontend mapping insert statement")
	}
	return id, nil
}

func (str *Store) FindFrontendsForNamespace(namespaceId int, trx *sqlx.Tx) ([]*Frontend, error) {
	rows, err := trx.Queryx(`
		select f.* from frontends f 
		inner join namespace_frontend_mappings nfm on f.id = nfm.frontend_id 
		where nfm.namespace_id = $1 and not f.deleted and not nfm.deleted`, namespaceId)
	if err != nil {
		return nil, errors.Wrap(err, "error selecting frontends for namespace")
	}
	var frontends []*Frontend
	for rows.Next() {
		fe := &Frontend{}
		if err := rows.StructScan(fe); err != nil {
			return nil, errors.Wrap(err, "error scanning frontend")
		}
		frontends = append(frontends, fe)
	}
	return frontends, nil
}

func (str *Store) FindDynamicFrontendsForNamespace(namespaceId int, trx *sqlx.Tx) ([]*Frontend, error) {
	rows, err := trx.Queryx(`
		select f.* from frontends f 
		inner join namespace_frontend_mappings nfm on f.id = nfm.frontend_id 
		where nfm.namespace_id = $1 and f.dynamic = true and not f.deleted and not nfm.deleted`, namespaceId)
	if err != nil {
		return nil, errors.Wrap(err, "error selecting dynamic frontends for namespace")
	}
	var frontends []*Frontend
	for rows.Next() {
		fe := &Frontend{}
		if err := rows.StructScan(fe); err != nil {
			return nil, errors.Wrap(err, "error scanning frontend")
		}
		frontends = append(frontends, fe)
	}
	return frontends, nil
}

func (str *Store) FindNamespacesForFrontend(frontendId int, trx *sqlx.Tx) ([]*Namespace, error) {
	rows, err := trx.Queryx(`
		select n.* from namespaces n 
		inner join namespace_frontend_mappings nfm on n.id = nfm.namespace_id 
		where nfm.frontend_id = $1 and not n.deleted and not nfm.deleted`, frontendId)
	if err != nil {
		return nil, errors.Wrap(err, "error selecting namespaces for frontend")
	}
	var namespaces []*Namespace
	for rows.Next() {
		ns := &Namespace{}
		if err := rows.StructScan(ns); err != nil {
			return nil, errors.Wrap(err, "error scanning namespace")
		}
		namespaces = append(namespaces, ns)
	}
	return namespaces, nil
}

func (str *Store) FindNamespaceFrontendMappingsForNamespace(namespaceId int, trx *sqlx.Tx) ([]*NamespaceFrontendMapping, error) {
	rows, err := trx.Queryx(`
		select nfm.* from namespace_frontend_mappings nfm 
		where nfm.namespace_id = $1 and not nfm.deleted`, namespaceId)
	if err != nil {
		return nil, errors.Wrap(err, "error selecting namespace frontend mappings for namespace")
	}
	var mappings []*NamespaceFrontendMapping
	for rows.Next() {
		mapping := &NamespaceFrontendMapping{}
		if err := rows.StructScan(mapping); err != nil {
			return nil, errors.Wrap(err, "error scanning namespace frontend mapping")
		}
		mappings = append(mappings, mapping)
	}
	return mappings, nil
}

func (str *Store) FindNamespaceFrontendMappingsForFrontend(frontendId int, trx *sqlx.Tx) ([]*NamespaceFrontendMapping, error) {
	rows, err := trx.Queryx(`
		select nfm.* from namespace_frontend_mappings nfm 
		where nfm.frontend_id = $1 and not nfm.deleted`, frontendId)
	if err != nil {
		return nil, errors.Wrap(err, "error selecting namespace frontend mappings for frontend")
	}
	var mappings []*NamespaceFrontendMapping
	for rows.Next() {
		mapping := &NamespaceFrontendMapping{}
		if err := rows.StructScan(mapping); err != nil {
			return nil, errors.Wrap(err, "error scanning namespace frontend mapping")
		}
		mappings = append(mappings, mapping)
	}
	return mappings, nil
}

func (str *Store) DeleteNamespaceFrontendMapping(nsId, feId int, trx *sqlx.Tx) error {
	stmt, err := trx.Prepare("update namespace_frontend_mappings set updated_at = current_timestamp, deleted = true where namespace_id = $1 and frontend_id = $2")
	if err != nil {
		return errors.Wrap(err, "error preparing namespace frontend mapping delete statement")
	}
	_, err = stmt.Exec(nsId, feId)
	if err != nil {
		return errors.Wrap(err, "error executing namespace frontend mapping delete statement")
	}
	return nil
}

// DeleteNamespaceFrontendMappingsForNamespace soft-deletes every live frontend mapping of the namespace and
// returns how many it deleted.
func (str *Store) DeleteNamespaceFrontendMappingsForNamespace(namespaceId int, trx *sqlx.Tx) (int64, error) {
	res, err := trx.Exec("update namespace_frontend_mappings set updated_at = current_timestamp, deleted = true where namespace_id = $1 and not deleted", namespaceId)
	if err != nil {
		return 0, errors.Wrap(err, "error executing namespace frontend mappings delete for namespace statement")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, errors.Wrap(err, "error reading namespace frontend mappings deleted for namespace")
	}
	return n, nil
}

// NamespaceFrontendMappingRepairDetail is a live frontend mapping of a deleted namespace, found by the store
// repair sweep.
type NamespaceFrontendMappingRepairDetail struct {
	Id             int    `db:"id"`
	NamespaceToken string `db:"namespace_token"`
	FrontendToken  string `db:"frontend_token"`
	IsDefault      bool   `db:"is_default"`
}

// a live namespace frontend mapping whose namespace is deleted.
const namespaceFrontendMappingsOfDeletedNamespacesWhere = `where not nfm.deleted
	  and exists (select 1 from namespaces dns where dns.id = nfm.namespace_id and dns.deleted)`

// CountNamespaceFrontendMappingsOfDeletedNamespaces counts the live frontend mappings whose namespace is
// deleted.
func (str *Store) CountNamespaceFrontendMappingsOfDeletedNamespaces(trx *sqlx.Tx) (int, error) {
	var count int
	if err := trx.QueryRow("select count(*) from namespace_frontend_mappings nfm " + namespaceFrontendMappingsOfDeletedNamespacesWhere).Scan(&count); err != nil {
		return 0, errors.Wrap(err, "error counting frontend mappings of deleted namespaces")
	}
	return count, nil
}

// FindNamespaceFrontendMappingsOfDeletedNamespaces lists, lowest id first, up to limit live frontend
// mappings whose namespace is deleted.
func (str *Store) FindNamespaceFrontendMappingsOfDeletedNamespaces(limit int, trx *sqlx.Tx) ([]*NamespaceFrontendMappingRepairDetail, error) {
	sql := `select nfm.id, ns.token as namespace_token, f.token as frontend_token, nfm.is_default
	        from namespace_frontend_mappings nfm
	        join namespaces ns on nfm.namespace_id = ns.id
	        join frontends f on nfm.frontend_id = f.id
	        ` + namespaceFrontendMappingsOfDeletedNamespacesWhere + ` order by nfm.id limit $1`
	var mappings []*NamespaceFrontendMappingRepairDetail
	if err := trx.Select(&mappings, sql, limit); err != nil {
		return nil, errors.Wrap(err, "error finding frontend mappings of deleted namespaces")
	}
	return mappings, nil
}

// DeleteNamespaceFrontendMappings soft-deletes the live namespace frontend mappings among ids and returns
// how many it deleted.
func (str *Store) DeleteNamespaceFrontendMappings(ids []int, trx *sqlx.Tx) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	query, args, err := sqlx.In("update namespace_frontend_mappings set updated_at = current_timestamp, deleted = true where id in (?) and not deleted", ids)
	if err != nil {
		return 0, errors.Wrap(err, "error building namespace frontend mappings delete statement")
	}
	res, err := trx.Exec(trx.Rebind(query), args...)
	if err != nil {
		return 0, errors.Wrap(err, "error executing namespace frontend mappings delete statement")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, errors.Wrap(err, "error reading namespace frontend mappings deleted")
	}
	return n, nil
}
