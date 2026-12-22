# Sync grants: what the middleware tells clients

Sync and file nodes accept writes only from accounts that hold a write grant in a receipt signed by the coordinator. The middleware fetches and keeps the receipt (`core/syncgrants` over any-sync's `authclient`) and stops offering the nodes writes they would refuse. While neither the coordinator nor a node requires write grants, the account reads as writable, no space or object shows `GrantRequired`, and no participant is flagged.

Clients are told on three levels, each from its own source:

| Level | What | Follows |
| --- | --- | --- |
| Account | event `accountSyncGrantsUpdate {syncWrite, fileWrite}`, RPC `AccountSyncGrantsGet` | whether the nodes take the account's writes now (`syncgrants.CanWrite` for the account) |
| Space | `Event.Space.Status.GrantRequired` on the space's `spaceSyncStatusUpdate` | the same question per space, hidden where the account's role cannot write |
| Object | sync status `Error` with sync error `GrantRequired` | a change of the object that waits on the account's devices |
| Own participant | `participantWriteGrantRequired` | this device makes no changes in the space (a clear refusal of the coordinator, a member who may write, not the owner, no one-to-one space) |

The first three say "the nodes do not take this now"; only the last one says "this device will not make the change". A space can show `GrantRequired` without being read-only on this device: the owner's own spaces, a receipt that ended while the device was offline, the refusal of a single node. A client must not derive the read-only state from the account event or from the space status.

## The account: `accountSyncGrantsUpdate` and `AccountSyncGrantsGet`

- `Event.Account.SyncGrants.Update { bool syncWrite; bool fileWrite }` (`accountSyncGrantsUpdate`): whether the sync nodes take the account's changes and the file nodes its uploads. It carries nothing else: no dates, no receipt, and not whether the network requires grants. While it does not, both are true.
- It is broadcast once after the start of the account and then whenever one of the two values changes, after the middleware itself has acted on the change (routes, statuses, uploads, the resumed head sync), and it is sent to every new session.
- `Rpc.Account.SyncGrants.Get` returns the same two values; `ACCOUNT_IS_NOT_RUNNING` (101) when no account runs.
- A session is never left on a value the others were not told: when a session joins while the answer has changed and no change was announced yet (the receipt has ended and its renewal is being fetched), the next announcement is broadcast whatever it says.

## A space: `Event.Space.Status.GrantRequired`

- `GrantRequired = 5` is the status of `spaceSyncStatusUpdate` while the nodes take no changes or no uploads of the account to the space. `error` stays `Null`.
- Priority, highest first: `IncompatibleVersion`, `NetworkNeedsUpdate`, `Offline`, **`GrantRequired`**, the storage warning, `Syncing`, `Synced`. The counters are filled as ever.
- It is hidden in a space the account's role cannot write (a reader, a guest): such a space shows what it showed before. The role is read from the ACL alone, so a member space that is read-only on this device for want of a grant shows `GrantRequired`. The role is asked without starting or waiting for a space; while a space cannot answer (it is still loading) its last known answer is used, and with none the status stays hidden until the space's next refresh.
- The tech space gets the status like any other space.
- It is set on the status of every affected space, with or without the account event, so a client that does not know the account event still gets it. A client that does not know the value 5 shows its default.
- A change of the receipt refreshes the spaces it may have changed; a new session is sent the current value of every loaded space.

## The local API

- `GET /v2/spaces/{space_id}/sync`: `status: grant_required` for the space status above, whether or not the connection to the node was tried. In `objects`, an object whose changes wait for a write grant is `status: error`, `error: grant_required` (a file object too, before its `not_backed_up`); `pending_object_count` leaves such objects out while the grant is missing, as the app's counter does. Once the nodes take the account's writes, an object still marked so counts as pending (and the space as `Syncing`, not `Synced`) until the first round after the grant has pushed or confirmed it.
- `GET /v2/spaces/{space_id}`: `write_grant_required: true` while this device makes no changes in the space until the account has a write grant (omitted when false). It is the answer the route gate got from the space service for the request, the one that refuses the write routes with `403 grant_required`; the `role` stays the member's real role.
- The OpenAPI documents under `core/api/docs` are generated (`make openapi`).

## Tests against a node that requires grants

`tests/accountp2p` (build tag `integration`) has an in-process node that answers as coordinator, tree node and file node, checks grants the way the nodes do, and counts what each account tried to write before the check. `TestSyncGrantsEnforced` runs an account with a grant and a two-device account without one through it; `TestSyncGrantsNotEnforced` runs the same node while nothing is required. See `tests/accountp2p/README.md`.

## `participantWriteGrantRequired` on the account's own participant

`participantWriteGrantRequired` is a checkbox detail of the participant object of the account itself in a space (the object apps already read for the account's role there). While it is true, this device makes no changes in the space until the account has a write grant. Reading, local details, chat read marks and the account's own widgets of the space keep working. It is never set on the participant of another member.

What the middleware does while the flag is true:

- **Requests that start a change are refused where they start**, before they have any effect, with an error whose description contains `write grant required` (it is also an insufficient-permissions error): creating, duplicating and deleting objects, uploading, preloading and dropping files, importing, typing into a text block, renaming a chat, and sending, editing, reacting to, deleting and pinning chat messages.
- **The local API treats every API key as read-only for the space.** The decision is made once per request, where the request comes in, from the space's state at that moment; nothing is stored with the key. A loaded space answers from its ACL and the receipt; a space that is not loaded yet is read-only when its last load locked it (it is in the mark described below) and the refusal still holds, and no index is opened to answer. If the mark cannot be read, such a space is not treated as read-only: only a clear refusal makes a space read-only. On `/v1`, where a route may name its target by id alone, the space the target is in is asked as well, and a request that is let in is let in for that space too. A write route answers `403` with the code `grant_required` and the message `write grant required: this shared space is read-only for your account until it has a write grant` (on `/v2` with an issue that names the space, on `/v1` in its own error shape), with the `WWW-Authenticate: Bearer error="insufficient_scope", scope="space:<id>:readwrite"` challenge a read-only key gets. Read routes are served. A key that is read-only by its own grant keeps its `write_not_granted` answer. A request that was let in is finished, also when the refusal arrives in the middle of it.
- **Background writers do not start**: migrations at the load of the space, the installation of bundled objects, the layout conversion at the opening of an object, the creation of the space chat.
- **Nothing is refused after it has started.** A request that was let begin is finished, also when the refusal arrives in the middle.
- **A change that is stored all the same is withheld from the node**, as every change of an account without a write grant is: the object shows the sync error `GrantRequired`, and the change is pushed when the grant arrives.

The flag itself:

- It is set while the coordinator has refused the account's sync writes to a space in which the account's role is Writer or Admin and which is no one-to-one space. The owner of a space is never flagged, and neither is a Reader: a role that drops to Reader takes the flag off, as does the transfer of the ownership to the account. A receipt that covered the writes and ended without a renewal (the device was offline, the coordinator out of reach) does not set it, and neither does the refusal of a single node. A receipt that never covered them keeps the refusal after it has ended.
- It is a boolean of its own. `participantPermissions` is unchanged: a writer stays a writer.
- It is local to the device. Participant objects are kept in the index of their space only; the flag is written there and nowhere else, is derived from the receipt and the ACL, is never synced, and can differ between the devices of an account for a while.
- The key is absent unless the flag is set: a record that is not flagged is the record it always was. An absent value means false.
- It reaches clients through the participant subscriptions they already hold, as an ordinary change of details.
- It has one writer: a single background worker of the space service, woken by every change of the receipt and every time the ACL of a loaded space was processed (the load of a space ends with that). The processing of the ACL does not write the flag itself. The worker touches only spaces whose ACL was processed in this run, and opens no index: it writes to an index that is already open. The processing of an ACL hands the worker what it needs of that ACL (whether the account's role can be locked), so the worker asks no space and waits for none: a space is known to it from the moment its ACL was processed. A space that was offloaded since has no index any more: none is made for it, and the space keeps its place in the mark. The flag is set only on a record whose role is Writer or Admin (checked in the same write), and the write of the ACL that changes the role to anything else takes the flag off in that same write.
- An account that was never refused pays nothing for it: its participant records are not read for the flag and no index is opened for it. The worker keeps a mark in the account's local store (the system collection of the account's objects database, key `participant_grant_flags`; never synced): the list of the spaces whose record may carry the flag. A space is put into the mark before its flag is set, and is taken out only after its record was read without a flag while no lock is wanted; both are done by the worker, so no flag is written while a space leaves the mark. A record that cannot be read, or a mark that cannot be saved, keeps the space in the mark for the next pass. While nothing is refused and the mark is empty, a pass reads the mark once per run and nothing else.
- A space of the mark that is not loaded stays in it and keeps its flag until it loads: the app loads every active space at the start (in lazy mode the rest follows the first space within about ten seconds), and the worker sees to a space when its ACL was processed. So a grant that arrived while the app was closed takes the flag off when the space has loaded, also for a space whose view reaches this device late. A space that never loads again (the account left it, or its storage is missing) keeps its place in the mark; its index, and the flag with it, is deleted with the space.
- A space whose participant record does not exist yet (the ACL was not processed on this device) gets the flag when its ACL is processed.
