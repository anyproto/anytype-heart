# Account-device P2P v2: Phase A design

Own devices find each other through the signed pkarr account record and connect over iroh. Phase A covers transport, discovery, warm sync and file reads. The startup path changes in one place: the account Object is never created for an existing account (2.10). Anchors are `file:line` in develop at `82584925f`; "old PR" is `6f2b6defc`; "SDK" is any-sync-sdk v0.8.5; "any-sync" is v0.13.9.

## 1. Component map

| Path | Status | Role |
|---|---|---|
| `net/accountp2p/internal/account/{record,client}.go` | carried | pkarr record codec and client. Changed: own `http.Transport`, redirects refused, lookup returns the first valid record and merges later answers. SDK interop test and fixture dropped. |
| `net/accountp2p/internal/privatecache/` | carried | private record cache file |
| `net/accountp2p/accountlayer.go` | carried | resolve → merge → publish cycle; writes tickets into the address book |
| `net/accountp2p/admission.go` | carried | unknown-peer budget |
| `net/accountp2p/transport.go` | carried, reshaped | wrapper named `transport.IrohCName`; ticket validation, outbound account check, both filters. `ConnectionID` is gone. Owns open/close of the stock endpoint (2.8). |
| `net/accountp2p/addrbook.go` | new (SDK design) | only writer of own-device addresses into `peerservice` |
| `net/accountp2p/connector.go` | new (SDK design) | only dialer of iroh; old limits; tie-break |
| `net/accountp2p/service.go` | rewritten | lifecycle: toggle, app state, record cycle, connector, live set, debug stat |
| `core/anytype/config/globalp2p.go`, `nodes/production.yml` | carried | `p2p.global` block, `readNetwork()`, `GetIroh()`; default flips to on |
| `space/spacecore/devicepeers.go` | new | space hints for iroh devices (2.3) |
| `space/spacecore/peer.go`, `service.go`, `peerstore/peerstore.go` | changed | LAN addresses go through the book; second peer list for iroh devices |
| `space/spacecore/peermanager/{manager,provider}.go` | changed | device source while no node; push to subscribers (2.4) |
| `core/files/filestorage/rpcstore/store.go`, `core/files/{file,image}.go`, `core/block/editor/fileobject/fileobject.go`, `core/files/filedownloader/*` | changed | backup status on the read path, device reads, auto-download lane (2.5, 2.6) |
| `core/peerstatus/status.go`, `pb/protos/{commands,events}.proto`, `pb/protos/service/service.proto`, `core/application/*`, `core/account.go` | changed | P2P status, toggle RPC (2.7, 2.9) |

Not ported: `space/spacecore/{accountbootstrap,accountgrant,accountstreams,globalpeers}.go`, `peerstore/account.go` (`AccountRoutes`), `Demand`/`More`, `GetSpacePullPeers`/`MoreSpacePullPeers`, the per-connection stream pools, `net/rpcwatch` (develop already has the idle-bytes watchdog, `rpcstore/store.go:501-570`; Phase B decides whether to extract it).

Registration (`core/anytype/bootstrap.go`): the address book, the wrapper, the service and the head-sync counters are always registered, after `device.New()`. With `LocalOnly`, a network without the block, or an opted-out device the service is inert and the wrapper never binds.

## 2. Design answers

### 2.1 Address book, LAN discovery and handover

- Heart's single writer of LAN addresses is `setLocalPeerAddrs` (`space/spacecore/peer.go:197-212`, `SetPeerAddrs` at 211). It calls `book.SetLAN(peerId, addrs)` instead. The account layer calls `book.SetTicket(peerId, ticket)`.
- Per peer the book keeps `lan []string`, `lanActive bool`, `ticket string`. It installs **the LAN list when `lanActive` or when there is no ticket, otherwise the ticket**. A peer without a ticket (every peer when global P2P is off, every foreign LAN peer) gets exactly develop's behaviour, including the stale list develop leaves installed after a removal.
- `lanActive` turns on in `PeerDiscovered` before the exchange (`peer.go:56-71`) and in `recordLocalPeer` (`rpchandler.go:99-114`). It turns off in the peer-store removal observer (`service.go:183-188`) and after a failed discovery exchange for a peer that is not in the peer store (`peer.go:77-80`), as the SDK does (`p2p/exchange.go:140-147`).
- **iroh → LAN is make-before-break.** `pool.Get` returns the pooled incoming connection first (any-sync `net/pool/pool.go:332-345`), so the discovery exchange would run over the live iroh connection and prove nothing about the LAN. In `exchangeOutbound` (`peer.go:92`): when the pooled connection's address starts with `iroh://`, dial with `peerService.Dial` (no global flag, so only the LAN list is tried) and hand the result to `pool.AddPeer`. `AddPeer` replaces the entry with the same peer id and closes the old one (`pool.go:664-729`). If the LAN dial fails, the iroh connection stays and `lanActive` goes off. A LAN that discovers but cannot connect (client isolation) therefore never kills a working iroh connection.
- **LAN → iroh:** the removal observer turns `lanActive` off, the ticket is installed, the book wakes the connector and clears that peer's backoff.
- The incoming filter refuses an iroh connection from a peer whose pooled connection is a live LAN one. Together with the pool's one-entry-per-id rule this keeps one connection per device.

### 2.2 Connector on the single pool

- One loop, one dial at a time, as the SDK (`p2p/connector.go:521-590`): `peerservice.Dial(CtxWithGlobalDial(ctx))` with a 6-second timeout, then `pool.AddPeer`. `ErrAddrsNotFound` is a 5-second retry, never a failure.
- Candidates: record entries with a ticket and `!lanActive`, most recently seen first. Limits as carried: 12 live or pending, 4 maintained outbound, 6 dials a minute, backoff 30 s to 30 min.
- Inbound connections reach the pool through stock `peerservice.Accept` (`peerservice.go:351-382`). The connector learns of them from `net/peerobservermux` (`KindConnected`, `Scheme == iroh`) and tracks `CloseChan` itself.
- **Tie-break:** the connection dialed by the smaller peer id wins.
  1. Winner: while its own dial to a peer is in flight, and for 8 s after it connected, its handshake filter refuses that peer's inbound connection.
  2. Loser: never refuses the winner. When its dial returns and a live iroh connection from that peer is already pooled, it closes the dialed one and reports "connected".
  3. A dial that is refused, or closed within 2 s, is a failure only if no live connection to that peer is pooled when the 2 s end. Losing the tie is not a failure and adds no backoff.
- **Same-direction reconnect:** outside the 8-second tie window an inbound connection from a known device is never refused because one is already open. `AddPeer` replaces the stale one. The 12-connection cap does not count the reconnecting peer against itself.
- **Not peer failures:** endpoint not bound, home relay not connected (the connector does not dial then and waits for `TicketUpdates`), a pool `Flush`, the toggle, app background. Backoff is cleared on a network-generation bump (`RegisterConnectivityHook`, `core/device/networkstate.go:601`), when the home relay recovers, on a ticket change and on an inbound connection from that peer.
- **On-demand connections: none in Phase A.** Every device maintains 4 outbound and accepts inbound, so an account of up to 5 devices is a full mesh. See open question 3.

### 2.3 Which Spaces a device holds (hint)

- New `devicepeers.go`. When an iroh connection goes live in either direction, and on every re-exchange round (`reexchange.go:106-125`), run `spaceExchangeV2(ctx, p, peerId, ids, nil)` over it (`peer.go:121-147`). `LocalServer` is nil, so the remote records nothing.
- The device's published list is develop's proven-peer list: `provenListLocked(confirmed, techId, pending)` (`accountpeers.go:113-119`). The handshake already proved the account, so no tech-space token is required.
- The list goes to a second peer-store map: `UpdateDevicePeer`, `RemoveDevicePeer`, `DevicePeerIds(spaceId)` next to the local-peer methods (`peerstore/peerstore.go:29-38`), with the same observer callback. `refreshProvenPeers` (`accountpeers.go:123-143`) republishes both.
- It is only a routing hint. A Space on disk is head-synced only with devices that confirmed it, because `HeadSync` on the remote loads the Space (`rpchandler.go:205-211`) and would make a device without it pull it. A pending Space may be pulled from any connected device; `SpacePull` answers from disk (`rpchandler.go:152-159`). The serving side checks nothing.

### 2.4 Peer manager: devices only while no node

- Third source next to `nodePeer` and `localPeers` (`peermanager/manager.go:120-125`): `devicePeers`, filled in `fetchResponsiblePeers` (395-398) from `DevicePeerIds(spaceId)` and the connector's live set (`ConnectedDevice`), which holds iroh connections only. It never dials.
- **One** device is served, only when `nodePeer` is nil or closed: `devicePeers[(unixTime/20) % len]`. The slot is the 20-second head-sync period (`config.go:579`), so the diff, its `KeepAlive` and the broadcasts of one round use the same device. The device is picked when the list is read (`GetResponsiblePeers`), so no timer is needed; `publishLocked` (586-610) gives the candidates their close watchers and wakes the waiters.
- A LAN peer whose pooled connection runs over iroh (its LAN connection died and the device came back over iroh) is dropped from the LAN list by the manager's local pass. Its address goes to the ticket and it stays connected as a device.
- The provider signals a fetch to the affected managers when the device list changes, as `onLocalPeerUpdated` does (`provider.go:156-172`). Waiters in `GetResponsiblePeers` (246-276) wake through the existing channel.
- **Head updates, device without a node:** nothing new. `BroadcastMessage` (225-235) sends to the served list, which now holds the device.
- **Head updates, device with a node, to a sibling without one:** push to subscribers over the existing wire. A no-node device already sends `SpaceSubscription{Subscribe}` to the device it serves (`streamopener.go:50-65`, `manager.go:659-661`), and the receiver already tags that stream (`streamopener.go:81-82`). In `BroadcastMessage`, after the existing `Send`, take the peer ids of `streamPool.Streams(spaceId)` that are connected iroh devices and not in the served list, and `streamPool.SendById` to them.
- When a node peer is served again (`setNodePeer`, `manager.go:548-553`), send one `Unsubscribe` for the Space to the connected devices with `SendById`. A lost one only causes duplicate head updates until the stream closes. `KeepAlive` goes to the responsible peers only: pushed to a subscriber it would subscribe this device to it.
- LAN peers are untouched. No path uses `CtxResponsiblePeers` for an open.

### 2.5 Backup status on the block read path

- New `rpcstore.ContextWithBackupState(ctx, BackupState)` next to `ContextWithWaitAvailable` (`rpcstore/store.go:44-55`), with `BackupUnknown`, `BackedUp` and `NotBackedUp`. `fileobject.BackupStateOf` maps the status values.
- One injection point instead of four call sites: `fileObject.GetFile` / `GetImage` (`core/block/editor/fileobject/fileobject.go:41-55`) pass the object's `fileBackupStatus` into `files.NewFile` / `files.NewImage` (`core/files/file.go:174`, `image.go:40`), and their readers (`file.go:157`) wrap the ctx. FileDownload, the gateway, the API and the HTML converter all go through `GetFileData` / `GetImageData`. Raw-id paths and the cache warmer carry no status, which means unknown.
- Read order in `getLocalThenNode` (`store.go:308-319`). Step 1 is develop's `getFromLocalPeers`, untouched.
  - **Backed up or unknown:** LAN peer → node. Only when the node cannot be reached (`getNodePeer` fails, 221-228) → connected devices. A "not found" from the node is final.
  - **Not backed up:** LAN peer → connected devices → node (see section 3).
- Device read: connected iroh devices, those hinting the Space first, banned ones skipped (the existing ban map). It reuses `fetchBlockFromLocalPeer` (467-490) for the idle-bytes watchdog, then checks `k.Prefix().Sum(data)` against `k`. A mismatch strikes the device. "Not found" moves to the next device without a strike; for that the device-side `BlockGet` handler now answers a missing block with `ErrCIDNotFound` (`core/files/filestorage/rpchandler.go:63-78`). `GetMany` (603-646) gets this through `getLocalThenNode`.
- "The node cannot be reached" means no node connection could be made, or it closed under the call. A node that answered, also with an error, is final.
- The local-cache write in `proxystore.go` is not touched.

### 2.6 `fileBackupStatus` and auto-download

- **How it travels:** it is a synced detail of the file object (`pkg/lib/bundle/relations.json`, `"source": "details"`). It starts as `Queued` at creation (`core/files/fileobject/service.go:494`). Only devices of the creating account queue the upload (`core/block/editor/files.go:100-118`) and write later values (`core/syncstatus/service.go:67-76`). `Synced` is sticky. Other devices, and other members, receive it with the object's tree.
- **Read order per value:** `Synced` (4) is backed up. `Queued` (5), `Syncing` (2), `Limited` (3) are not backed up. `Unknown` (0) and `SyncedLegacy` (1) are unknown, so backed up. The value can lag: an upload can finish before the `Synced` change arrives.
- **Auto-download:** the existing lane (filter `Synced`, `filedownloader/downloader.go:111-127`) is unchanged. A second subscription holds not-backed-up files in a parked set that workers never see.
  - A prober runs when a device connects and at most every 5 minutes. It batches the parked root CIDs per Space into `BlocksCheck` to the connected devices (LAN peers of the Space and iroh devices).
  - Only a file a device reports becomes a task, with the not-backed-up status in its ctx.
  - A failed task returns to the parked set with a per-file backoff from 1 minute to 1 hour, and needs a fresh positive `BlocksCheck`. A failure is not counted when no device answers afterwards (the endpoint closed).
  - Downloads of this lane are strict: a DAG walk that breaks off fails the download. The existing lane keeps develop's behaviour, which drops the walk's error (`filedownloader/service.go:301-304`).
- **Wi-Fi only:** `Run` (`filedownloader/service.go:121-131`) applies the same predicate as `networkStateChanged` (252-270) to `GetNetworkState()`. The predicate no longer overwrites the setting: on develop, leaving Wi-Fi cleared `isEnabled`, so the downloader never came back. A network that was never reported still reads as Wi-Fi, as on develop.

### 2.7 Runtime toggle

- Proto: `Rpc.Account.GlobalP2PSet { Request { bool enabled = 1; } Response { Error } }`, with the error codes of `EnableLocalNetworkSync` (`commands.proto:1286`), and `rpc AccountGlobalP2PSet` (`service.proto:59`). `enum GlobalP2PPreference { UseSaved, Enabled, Disabled }` and `globalP2P = 12` on the `AccountCreate` and `AccountSelect` requests are kept from the old PR. `ChangeNetworkConfigAndRestart` gets no field, and `AccountSelect` gets no restart logic.
- Persistence: the opt-out is its own file, `<repo>/globalp2p.off`, written atomically. `config.json` recovery rewrites the whole file (`config.go:395-410`), so a flag stored there would be cleared silently.
- Effective state = not `LocalOnly` && the YAML block is enabled and valid && no opt-out && (not mobile || foreground). An invalid block is logged and counts as disabled when the device opted out; otherwise it is a config error as in the old PR.
- `Service.SetEnabled` writes the file first, then sets the desired state (2.8). Disabling publishes the record once without the own entry, then closes. An initial value other than `UseSaved` is written during config init. On an already running account `AccountSelect` calls `SetEnabled`.

### 2.8 Endpoint lifecycle and mobile foreground

- A stock `irohTransport` cannot run again after `Close`: its run context is made in `Init` and cancelled in `Close` (any-sync `net/transport/iroh/iroh.go:136-186`, `660-668`). The wrapper keeps the `*app.App` and the accepter that `peerservice` set once (`peerservice.go:88-90`), and builds a new stock instance per open: `iroh.New()`, set accepter and filters, `Init(app)`, `Run(serviceCtx)`.
- The bind retry (1 s to 1 min) runs on the service's context. `Dial` with no instance returns `iroh.ErrNotRunning`.
- One lifecycle goroutine owns open and close. It reads a desired state where the latest value wins, so a burst of events costs one transition. No lock is held across `Close` or a callback.
- Mobile (`runtime.GOOS`, as `networkstate.go:411`): the service implements `StateChange` (as `networkstate.go:299`). Background schedules a close after a 3-second grace; a foreground inside the grace cancels it. A foreground after a longer background always closes and reopens, also when the process was suspended before the timer fired. That is at most one close and one open per background interval.
- Closing also stops the record cycle and the connector, so the pkarr client makes no requests in the background.
- An in-flight read fails with a closed connection. The block read moves to its next source or returns the error at once. Nothing waits for the foreground. The peer manager drops the device through its existing close watcher (`manager.go:635-646`).

### 2.9 P2P status

- `countOpenConnections` (`core/peerstatus/status.go:280-283`) counts LAN peers of the Space plus `DevicePeerIds(spaceId)` that the connector holds an iroh connection to. One connection per device makes the two sets disjoint; a device named by both is counted as a LAN peer.
- `P2PStatus.Update` (`events.proto:1453-1458`) keeps `devicesCounter = 3` as the sum and adds `repeated string localDiscoveryPeerIds = 4` and `repeated string irohPeerIds = 5`, as the old PR did. `Connected` is reported when either list is non-empty, also when LAN discovery is `NotPossible` or `Restricted`.

### 2.10 The account Object is never created for an existing account

With devices as sources, a fresh device can pull the Tech Space from a device through develop's startup path. Develop's `techspace.Run` then created the account Object when it could not be opened within 15 seconds (`space/techspace/techspace.go:160-175,233-243` at `82584925f`). That fallback was the migration for accounts from before the account Object. On a device still fetching the account it writes a second Object, a parallel branch that can win over the real one. It is removed.

- **One decision:** `space.service.mayCreateAccountObject` (`space/service.go`). A start may create the account Object:
  - in `AccountCreate`;
  - on the device whose `AccountCreate` was interrupted, known by the marker file `<repo>/account.creating` (`core/anytype/config/accountcreation.go`). It is written before the Tech Space is created and removed once the account Object exists. It is in the account's repository, so no other device has it. A start that finds it creates the Tech Space and the account Object instead of loading them;
  - with the Tech Space of an account from before the Tech Space (`createTechSpaceForOldAccounts`), and only while this device has no Tech Space storage. Once the storage exists, the account Object is waited for.
- **The wait:** `techSpace.waitAccountObject`. Each attempt opens the Object through the responsible peers (node, LAN peers, the own device of the round) under a 15-second bound. Every failure is retried, with a pause from 1 to 10 seconds. The wait ends when the Object is open, the start's ctx is done or the tech space is closed.
- **No leak:** the factory registers a tech space only after its `Run` succeeded. A failed or cancelled run closes it (`spacefactory.runTechSpace`).
- **Publishing:** a device publishes itself in the account record only once its account is ready (`Service.AccountReady`, called where `techSpaceReady` closes, `space/init.go`). Until then it reads the record and dials out. A fetch that never finishes leaves no entry.
- **Known gap, left open:** an account that has a Tech Space but that no device has opened since the account Object was introduced (September 2024) has no account Object anywhere and now waits forever. Creating it there would need a node that holds the Tech Space to answer that the tree does not exist.
- The outer 15-second deadline in `initAccount` stays: after it, a device without the personal space loads again without a deadline, as on develop.

### 2.11 Proto changes in Phase A

`Rpc.Account.GlobalP2PSet` with its service method; `GlobalP2PPreference` with `globalP2P = 12` on `AccountCreate` and `AccountSelect`; `P2PStatus.Update` fields 4 and 5. `AccountRecovery.PeerKind.GlobalPeer = 2` waits for Phase B.

## 3. Settled decisions that cost more than expected

- **Decision 10, a file that isn't backed up: "a LAN peer, then own devices".** Develop ends every read at the node with `Wait = IsWaitWhenAvailable(ctx)` (`rpcstore/store.go:572-598`), and all user read paths set it (`core/block/files.go:69`, `gateway.go:442,500`, `api/filecontent/content.go:51`, `filedownloader/service.go:273`). The status is written only by the creating account and can lag. Without the node, a member opening a file that another account is still uploading gets "not found" where develop waits and then shows it; so does a device whose `Synced` change has not arrived. The design keeps the node as the last step for these files. This deviates from the letter of the decision: open question 1.
- **Decision 13 and the runtime toggle.** The stock transport is single-use (2.8). It costs a new instance per open, not an any-sync change.
- **Decision 10 anchors.** The read logic at `store.go:204-236` in the brief is now `store.go:308-345`: a 2-second connect budget, a 5-second idle-bytes watchdog and bans growing from 10 s to 5 min. "Keep exactly" is applied to that code.
- **Decision 1 and LAN arrival.** The SDK lets a LAN entry take over while the pooled connection is still iroh (`p2p/exchange.go:140-147`, `pool.go:332-345`). In Heart that would let a relay connection act as a LAN peer for head sync and file reads. 2.1 adds the make-before-break dial. It uses only stock `peerservice.Dial` and `pool.AddPeer`.

- **Decisions 9 and 13, a reopened endpoint.** Found while implementing, with a probe against two real endpoints and a local relay (eight dials in a row failed the same way; `TestTransportReopens` dials from a third device for this reason). After a device reopens its endpoint, a dial from an endpoint that connected to the old one fails with `0-RTT rejected`, every time, until the dialing endpoint is reopened too. The dialer resumes the session of the old endpoint, and the stock `Dial` (any-sync `net/transport/iroh/iroh.go:446-468`) closes the connection instead of continuing without early data; go-iroh keeps the error and the session cache internal. The device that reopened has an empty cache and dials out fine, so the pair still connects, from that side only. The connector counts the failed direction as an ordinary failure with backoff. An app restart should behave the same way; that was not measured. The clean fix is in any-sync's iroh transport. **Accepted for PR A**; the fix is tracked upstream.

Nothing else needs an any-sync change.

## 4. Phase B hook

The seed step sits in `space/service.go` `initAccount`, before `loadTechSpace`, and runs when `repoWasMissing` (`core/application/account_select.go:139-188`), when there is no Tech Space storage, or when the `_client` document says `seed: pending`. It replaces the 15-second deadline and `createTechSpaceForOldAccounts` for those cases: creating a Tech Space for an account that may have one elsewhere is still possible in Phase A, for a device that has the personal space and no Tech Space storage. It pulls with stock `spacePullWithPeer` from the devices of 2.3. The `AclRecords` change in `SpacePull` (`rpchandler.go:152-186`), restore progress, the shorter expiry of entries that never served and `PeerKind.GlobalPeer` also belong to Phase B. Never creating the account Object, the creation marker and publish-after-ready moved into Phase A (2.10).

## 5. Decisions

Settled after the first review of this note.

1. **Files that aren't backed up** read from a LAN peer, then devices, then the node last (2.5).
2. **A device joins head sync whenever no live node peer is served**, also while a node lookup is still running (2.4).
3. **No on-demand connections in PR A.**
4. **The opt-out is its own file**, `<repo>/globalp2p.off` (2.7).
5. **`P2PStatus` reports `Connected` over iroh alone.** `devicesCounter` is LAN plus iroh devices; the new fields are `localDiscoveryPeerIds = 4` and `irohPeerIds = 5` (2.9).
6. **The `SpacePull` `AclRecords` change and `PeerKind.GlobalPeer` stay in PR B.**
7. **Two devices that both lack a node head-sync in both directions for now.** There is no dedup. Instead Heart counts the cost, so dedup can be decided on numbers. For head sync with iroh devices, per Space and peer:
   - diff rounds, split into initiated by this device and received;
   - rounds that found no difference;
   - bytes the diff RPCs sent and received;
   - trees synced after the diff.

   The counters are a debug-stat provider (`net.accountp2p.headsync`) and a summary log line at most every 10 minutes. No telemetry events.

8. **A reopened endpoint cannot be dialed by the siblings that knew the old one** (section 3): accepted for PR A, fixed upstream.
9. **The account Object is never created for an existing account, in PR A** (2.10), with the creation marker and publish-after-ready.
10. **The Wi-Fi-only fix stays in PR A.** Develop's dropped walk error on the existing auto-download lane stays as it is and gets its own ticket.

How the counters of decision 7 are taken:

- Initiated rounds: head sync gets the device behind a wrapper (`peermanager.countedPeer`) that counts the `HeadSync` requests on the sub-connection of one diff. A round of a single request found the Space hashes equal.
- Trees synced: the tree syncer reports them to the same wrapper (`treesyncer.SyncAll`).
- Received rounds: counted in the `HeadSync` handler for callers over iroh. The receiving side does not see where a round ends: a round starts with the request for the whole key range, and one that finds a difference sends that request twice in a row, so two of them within 5 seconds are one round. A received round counts as "no difference" once the next one starts and it had one request.
- A round that differs only in the ACL or the key-value store syncs no tree and is not counted as "no difference".
