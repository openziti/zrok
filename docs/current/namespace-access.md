# Namespace access

## The rule

An account may use a namespace when the namespace is open, or when the account holds a live grant on it. A grant is live until `zrok2 admin delete namespace-grant` soft-deletes it; a removed grant counts for nothing, and granting the account again makes a new live row.

Use means creating a name in the namespace, creating a share on a name in it, changing or deleting a name through the account's own endpoints, and seeing the namespace and its names in the account's listings.

Ownership is a separate fact. A name belongs to the account that created it until the name is deleted, and access decides only whether the account may use it.

Frontend grants and a frontend's closed permission mode play no part in this rule on the v2 line; the namespace grant is the gate. See the journal for 2026-12-08.

## Where it is asked

`accountMayUseNamespace` (`controller/namespaceAccess.go`) is the rule in Go. It is asked by:

- Share create, in `processNameSelections` (`controller/share.go`), once for each name selection of a public share, right after the namespace is found and before the name is looked up, whether the request names a name or the controller allocates one. An account without access is answered 409, `account '<email>' is not granted access to namespace '<token>'`, and the answer is the same whether or not the name exists, so the account learns nothing about the namespace's names. A store error answers 500.
- `createShareName`, `updateShareName`, `deleteShareName` and `listNamesForNamespace`, each right after the namespace is found. An account without access is answered 401.

## The two statements of the rule

The account's namespace listing, `FindNamespacesForAccount` (`controller/store/namespace.go`), states the same rule in SQL, because it filters namespaces in the query and cannot call the Go function. It counts a grant only while the grant is live, and returns a namespace once however many grant rows it has. `zrok2 list namespaces` (`listShareNamespaces`), `zrok2 list names` (`listAllNames`) and the account overview are built on it.

`TestAccessRuleAgreesWithNamespaceListing` (`controller/share_namespace_grant_test.go`) walks both statements through the same states, open, granted, granted and removed, removed and granted again, granted only to another account, closed with no grant, and deleted, and requires them to agree for every namespace that is not deleted. A change to one statement is a change to both.

## What removing a grant leaves in place

Removing a grant, or closing a namespace that was open, stops new use at once: the account cannot create a name or a share in the namespace, and the namespace and the names it holds there drop out of its listings. It leaves three things:

- A share that is already running keeps serving on its name until it ends, by its owner's hand or because its process stops. It cannot be started again.
- The account's names stay owned, unusable and unavailable to anyone else, until they are deleted or the account is granted again. The account cannot see or delete them itself.
- Those names still count toward the account's reserved-name limit: `CanReserveName` (`controller/limits/agent.go`) counts every live reserved name of the account, in any namespace. An account can therefore be refused a new name because of names it cannot see.

Closing a namespace that was open does this to every account without a grant. Names they reserved while it was open stay theirs and stop working until a grant arrives; an operator who closes a namespace grants the accounts that should keep using it.

Granting the account again restores everything: its names reappear in its listings and its shares on them can be created.

## Releasing names after removing access

Run `zrok2 admin list names <namespaceToken>` to see the namespace's names, or pass the account's email as a second argument to see only its names. Each row includes the owner, whether the name is reserved, when it was created, and the token of the share holding it, if any.

Run `zrok2 admin delete name <namespaceToken> <name>` for each name to release. The command can delete another account's name even when that account has lost access to the namespace. If a share still holds the name, the command reports the share token. Delete the name again after the owner ends the share.

The admin API exposes these operations as `GET /names/{namespaceToken}` with an optional `email` query parameter and `DELETE /name/{namespaceToken}/{name}`. A held name returns 409.
