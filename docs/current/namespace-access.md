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

Run `zrok2 admin delete name <namespaceToken> <name>` for each name to release. The command can delete another account's name even when that account has lost access to the namespace. If a share still holds the name, the command reports the share token and the command that ends it. End the share as described below, then delete the name again.

The admin API exposes these operations as `GET /names/{namespaceToken}` with an optional `email` query parameter and `DELETE /name/{namespaceToken}/{name}`. A held name returns 409.

## Ending another account's share

Run `zrok2 admin delete share <shareToken>` to end any account's share, as `zrok2 delete share` does for the account's own. The admin API exposes it as `DELETE /unshare/{shareToken}`; the path is not under `/share`, whose fixed children (`/share/name`, `/share/names`, `/share/namespaces`) a private share's chosen token could collide with.

`deleteShareHandler` (`controller/deleteShare.go`) finds the share by token and tears it down through `teardownShare`, the same as `unshare` and the other teardown paths, then publishes the unbinds after its commit (see `share-teardown.md`). It answers 401 to a caller who is not an admin, 404 for a token with no live share, 503 with `Retry-After` when OpenZiti is rate limiting and 500 for any other failure; on a failure the store is left as it was. It logs the deleted share and its owning account. An admin principal never carries an email, so the log names no admin.

What the owner's side does is what it does when the owner runs `zrok2 delete share` from another terminal; on 2026-12-09 both were run against a dev controller on PostgreSQL with OpenZiti, for a public share on a reserved name, and behaved the same:

- A share started standalone (`zrok2 share public`) keeps running. Its OpenZiti listener fails to re-bind the deleted service and logs the failure in a tight loop for about 20 seconds (some 60,000 lines), then goes quiet; the process does not exit. Interrupted, it tries to delete the share and reports the controller's 404.
- A share managed by an agent stays `active` in `zrok2 agent status` for as long as was watched (65 seconds); the worker's stderr carries the same burst into the agent log, and the agent neither retries nor marks the share failed. `zrok2 agent release share` stops the worker.
- The frontend answers 502 for the first seconds and then 404, the not-found page that asks whether `zrok2 share` is running.

It evicts and does not ban. An account that may still use the namespace can create the share again. To keep an account off a closed namespace, remove its grant first; the recreate is then refused with the 409 above. The cleanup for a revoked account that keeps a share up is: remove the grant, list its names, delete the share that holds one, delete the names.

## Deleting a namespace

`zrok2 admin delete namespace <token>` deletes a namespace only when no share is running on it. `deleteNamespaceHandler` (`controller/deleteNamespace.go`) reads the namespace's live names and asks `healSeveredName` of each, collecting every conflict, a name a live share holds, and every unbind. A name whose share is gone is healed on the way, as the account's own name delete would heal it.

If any name is held, the delete answers 409 and commits nothing, so the heals made on the way roll back too. The message names the namespace, says how many of its names running shares hold, lists the first ten in name order with their share tokens, counts the rest, and ends with the remedy: `namespace '<token>' has running shares on '<n>' of its names: '<name>' (share '<shareToken>'), ..., and '<m>' more; run 'zrok2 admin delete share <shareToken>' for each, then delete the namespace`. The command exits 2 with that message. This is stricter than removing a grant on purpose: a grant can be given back, but a deleted namespace cannot be managed at all, and its domain can be handed to a new namespace while old shares still answer on it.

When nothing is running, the same transaction soft-deletes the namespace's names, reserved or not, its live grants, its live frontend mappings, and the namespace, then publishes the unbinds after its commit. The names go before the frontend mappings because `healSeveredName` finds the namespace's dynamic frontends through those mappings. The owners' reserved-name allowance comes back with the names. A new namespace can take the same token and name, and become the default for the same frontend, because the unique indexes on `namespaces` and `uk_default_namespace_frontend` count only live rows.

The pass is one transaction and linear in the namespace's names: one heal per name, each a handful of queries. It is not batched; a namespace with very many names is a long transaction, and it holds every row it touches until it commits.

The answers follow the admin operations around it: 401 to a caller who is not an admin, 404 for a namespace that does not exist, 409 for a namespace a share is running on, and 500 for any other failure. The log line for a delete names the namespace and how many names, grants and frontend mappings went with it, and no admin.

`healSeveredName` counts a frontend mapping that has no share row at all as a live holder. Such a name blocks the namespace delete, and the 409 names a token that `zrok2 admin delete share` answers 404 for. That row is `zrok2 admin repair-store`'s to remove (condition 3 in `repair-store.md`); run it, then delete the namespace again.

## Accepted limits

These were decided when this behaviour was designed (2026-12-08), and each names what would reopen it.

- Removing a grant does not end running shares or release names by itself. A running share may stay, and the cleanup is the operator's act, with the commands above. Reopen if operators find every removal followed by the same three commands.
- An account that has lost access cannot see or delete the names it still holds; the operator releases them. Reopen if an account reports a reserved-name limit it cannot see the cause of.
- The admin name listing has no paging and there is no bulk delete. A namespace's names come back in one answer, which is large for a very large open namespace; the account filter bounds the case the listing exists for. Reopen when someone needs the unfiltered list of a large namespace.
- Deleting a namespace refuses while shares run on it and does not end them itself. Ending a share is a separate act with its own command, and ending every share on a namespace would make many OpenZiti calls inside one request. Reopen if operators need to retire a busy namespace in one step.
- Any account can tell a namespace that exists from one that does not: share create answers "not found" for one and "not granted" for the other, and the account's name endpoints answer 404 and 401. Only the namespace's names are hidden from an account without access.
- The v1 line is unchanged. From reading and not from a test, a v1 reserved share on a closed frontend outlives its frontend grant in the same way; that line takes only fixes that protect the shared infrastructure.

## After a namespace is gone

A share can still outlive its namespace: one left running by a namespace delete from before this refusal, or one whose create raced the delete. When that share ends, `releaseShareFromStore` deletes its names with it, reserved or not, because a name in a deleted namespace has nowhere to be used again (see `share-teardown.md`). What earlier namespace deletes left behind, names no running share holds, grants and frontend mappings, is released by `zrok2 admin repair-store`, which lists and leaves the names running shares still hold (see `repair-store.md`).
