# Account-device P2P v2: Phase A design

Own devices find each other through the signed pkarr account record and connect over iroh. Phase A covers transport, discovery, warm sync and file reads. The startup path changes in one place: the account Object is never created for an existing account (2.10). The note reflects the code after review round 3 and the verification of the bump; what rounds 2 and 3 and the two verifications changed is listed in section 6, decisions 12 to 22. Anchors are `file:line` in develop at `82584925f`; "old PR" is `6f2b6defc`; "SDK" is any-sync-sdk v0.8.5. Heart is on any-sync v0.13.11 (quic-go v0.66, drpc v1.1) with go-iroh raised to v0.6.1 (any-sync requires v0.5.1); the any-sync line anchors were taken at v0.13.9, whose iroh transport, peer service and pool code v0.13.11 does not change.

## 1. Component map

| Path | Status | Role |
|---|---|---|
| `net/accountp2p/internal/account/{record,client}.go` | carried | pkarr record codec and client. Changed: own `http.Transport`, redirects refused, lookup returns the first valid record and merges later answers. SDK interop test and fixture dropped. |
| `util/privatefile/` | carried, moved | files only the user can read or write: the record cache and the repository's markers (2.7, 2.10) |
| `net/accountp2p/accountlayer.go` | carried | resolve → merge → publish cycle; writes tickets into the address book |
| `net/accountp2p/admission.go` | carried | unknown-peer budget |
| `net/accountp2p/transport.go` | carried, reshaped | wrapper named `transport.IrohCName`; ticket validation, outbound account check, both filters. `ConnectionID` is gone. Owns open/close of the stock endpoint (2.8). |
| `net/accountp2p/addrbook.go` | new (SDK design) | only writer of own-device addresses into `peerservice` |
| `net/accountp2p/connector.go` | new (SDK design) | only dialer of iroh; old limits; tie-break |
| `net/accountp2p/service.go` | rewritten | lifecycle: toggle, app state, record cycle, connector, live set, debug stat |
| `core/anytype/config/globalp2p.go`, `nodes/production.yml` | carried | `p2p.global` block, `readNetwork()`, `GetIroh()`; default flips to on |
| `space/spacecore/devicepeers.go` | new | space hints for iroh devices (2.3) |
| `space/spacecore/peer.go`, `service.go`, `peerstore/peerstore.go` | changed | LAN addresses go through the book; second peer list for iroh devices |
| `space/spacecore/peermanager/{manager,provider,devices}.go` | changed | device source while no node; rotation kept across pull attempts (2.4) |
| `space/spacecore/peermanager/leases.go` | new (SDK design) | head updates to own devices on leases (2.4) |
| `core/files/filestorage/rpcstore/{store,devices}.go`, `core/files/{file,image}.go`, `core/block/editor/{files.go,fileobject/fileobject.go}`, `core/files/fileobject/fileindex.go` | changed | backup status on the read path, device reads (2.5) |
| `core/files/filedownloader/service.go`, `core/device/networkstate.go` | changed | Wi-Fi-only fix only (2.6) |
| `core/peerstatus/status.go`, `pb/protos/{commands,events}.proto`, `pb/protos/service/service.proto`, `core/application/*`, `core/account.go` | changed | P2P status, toggle RPC (2.7, 2.9) |
| `space/{service,init}.go`, `space/techspace/techspace.go`, `space/spacefactory/spacefactory.go`, `core/block/object/treemanager/treemanager.go`, `core/block/editor/accountobject/accountobject.go` | changed | never creating the account Object, the wait for it (2.10) |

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

- One loop, one dial at a time, 6-second timeout. The connector dials **through the account-checked transport directly** (`Transport.Dial` with the ticket the plan was made for, then `peer.NewPeer` and `pool.AddPeer`), not through `peerservice.Dial`. See section 3: asking the peer service for "a connection to this id" can return a node's or a LAN connection that never passed the account check.
- Candidates: record entries with a ticket and `!lanActive`, most recently seen first, never an id that is one of the network's nodes. Limits as carried: 12 live or pending, 4 maintained outbound, 6 dials a minute, backoff 30 s to 30 min. The dial in flight holds its slot.
- **A device with a live LAN connection in the pool is not dialed**, whatever the book says: an inbound LAN connection is pooled before discovery marks the device, and a device that left the LAN is marked off before its connection closes. The close of any connection wakes the loop; a 2-second look is the fallback.
- **A dialed connection gives way to the LAN only once a LAN connection is in the pool.** That discovery marked the device is not enough: on a network where devices see and cannot reach each other the iroh connection is the only path, and the LAN exchange replaces it itself when it succeeds (2.1). The pool is looked at once, right before the add, also by the tie-break loser, which never adds over a LAN connection.
- **The dial budget counts dials that say something.** A dial that gave way to the LAN or to the tie-break winner gives its attempt back. One that gave way to the LAN waits 2 seconds, without a backoff. So a run of refused dials can no longer use up the minute for every device (it took 58 s to reconnect after leaving the LAN).
- Only a connection that runs over iroh enters the live set. Inbound connections reach the pool through stock `peerservice.Accept` (`peerservice.go:351-382`); the connector learns of them from `net/peerobservermux` and adopts the connection that is not live yet, so a reconnect that replaces an old connection stays listed. The observer looks for 12 seconds (the stock accept path may take 10 to add the connection); after that the loop's sweep finds it, also for a sibling the record does not name.
- **Observers hear of connections in the order the live set changed.** Notifications are queued under the lock that changes the live set and delivered by one goroutine at a time, with no lock held. An old connection can therefore never be reported after its replacement.
- A dialed connection that a watcher finds in the pool before the dial recorded it is still an outbound connection: it counts against the 4, and it keeps its backoff until it outlived the 2 seconds.
- The recovery events of a dial always end: `DialFailed`, or `Connected` before the pool can report the close, and a `Closed` from the connector for a connection the pool never had.
- **Tie-break:** the connection dialed by the smaller peer id wins.
  1. Winner: while its own dial to a peer is in flight, and for 8 s after it connected, its handshake filter refuses that peer's inbound connection.
  2. Loser: never refuses the winner. It holds one lock (`handoffMu`) from its check for the winner's admitted connection until its own connection is in the pool, and the handshake filter takes the same lock before admitting. The winner's connection is therefore added last and is the one the pool keeps. The lock covers that check and the add only: giving the connection up, waiting for the winner's and calling observers happen after it is released.
  3. A dial that is refused, or closed within 2 s, is a failure only if no connection to that peer is pooled when the 2 s end: the winner's, or a LAN connection that replaced it (the device showed up on the LAN). Both sides get the whole window, and so does a refusal before the handshake, which is what a device answers that already holds a LAN connection to this one: its LAN connection reaches this device a moment later. Only an answered dial gets the window. One that timed out (its own deadline, or the transport's idle timeout, which surfaces as a closed connection) or never left this device is settled at once: the connector dials one device at a time, and the next must not wait behind a sibling that is offline.
- **Same-direction reconnect:** outside the 8-second tie window an inbound connection from a known device is never refused because one is already open. The 12-connection cap does not count the reconnecting peer against itself.
- **Siblings:** a device that proved the account in a handshake is a known sibling from then on, whether or not the record this device holds names it. The proof is recorded before anything can refuse the connection (no slot, the tie-break, a LAN connection). It is not rationed by the unknown-peer budget, and its inbound connection clears its backoff. A known device whose handshake reports no verdict (the transport turned its credentials down) is barred for a minute.
- **A node's peer id is never admitted**, inbound or outbound: the pool would hand such a connection to whoever asks for the node. Membership is checked by id: any id the configuration lists is a node, also an entry with neither a type nor an address.
- The workers that adopt accepted connections belong to the session of the open endpoint: they end with it, and stop as soon as the connection is live. A sibling the record does not name triggers a record lookup at once, at most every 30 s, repeated while it stays unnamed: without its ticket only it could dial.
- **Until its account is ready a device accepts nothing** and publishes nothing; it only dials out.
- **Not peer failures:** endpoint not bound, home relay not connected, a pool `Flush`, the toggle, app background, a dial to a ticket the record replaced meanwhile. Backoff is cleared on a network-generation bump, when the home relay is back (also the same relay, which changes no ticket; the relay's state is sampled every second, and a dial during which it was seen away is this device's own failure), on a ticket change and on an inbound connection from that peer. A dialed connection keeps its backoff until it outlives the 2 s, so a device that keeps closing right after the handshake backs off further each time.
- **On-demand connections: none in Phase A.**
- **Record:** a device that opts out leaves a tombstone entry (a relay URL no network lists) instead of no entry, so a sibling's cached record cannot bring it back. The tombstone carries the greatest stamp seen for the device, so an entry stamped by a clock that ran ahead does not beat it, and its relay is never trimmed from the relay table. In the record its writer seals it goes first among the entries of its second, so neither the 12-device cap nor the packet-size trim drops it, also when twelve siblings were stamped in the same second. It expires like any entry. The withdrawal needs no open endpoint (2.7).
- A later record version that a lookup saw is remembered also when the lookup is cut short (the app went to the background), so the next cycle does not publish this version over it.

### 2.3 Which Spaces a device holds (hint)

- New `devicepeers.go`. When an iroh connection goes live in either direction, and on every re-exchange round (`reexchange.go:106-125`), run `spaceExchangeV2(ctx, p, peerId, ids, nil)` over it (`peer.go:121-147`). `LocalServer` is nil, so the remote records nothing.
- The device's published list is develop's proven-peer list: `provenListLocked(confirmed, techId, pending)` (`accountpeers.go:113-119`). The handshake already proved the account, so no tech-space token is required.
- The list goes to a second peer-store map: `UpdateDevicePeer`, `RemoveDevicePeer`, `DevicePeerIds(spaceId)` next to the local-peer methods (`peerstore/peerstore.go:29-38`), with the same observer callback. `refreshProvenPeers` (`accountpeers.go:123-143`) republishes both.
- It is only a routing hint. A Space on disk is head-synced only with devices that confirmed it, because `HeadSync` on the remote loads the Space (`rpchandler.go:205-211`) and would make a device without it pull it. A pending Space may be pulled from any connected device; `SpacePull` answers from disk (`rpchandler.go:152-159`). The serving side checks nothing.

- The hints belong to the connection they came from: an old connection's disconnect does not drop the hints of the one that replaced it, and a probe that finishes late restores nothing.
- A probe tells the asker what the other side holds and tells the other side nothing. So a device that is asked about a changed Space list probes back: the asker got or lost a Space.
- A connection that replaces another starts with no hints: what the old one confirmed is dropped when the new one is reported.
- Connected devices are probed again every 3 minutes (plus up to a quarter of that, at random). Every other probe follows an event, and a hint that went stale without one (a device that restored a Space it had asked about before, a key that could not be read when the request was built) would otherwise stay stale.
- Probes of one connection never overlap: requests that arrive while one runs make one more. A probe that fails is repeated with a backoff (1 s to 1 min) until the device answers or the connection is gone.
- What is published for a device includes the Spaces this device lacks. That list is read again if a load started or ended since it was read, so a device is never hinted for a Space that was pulled while its probe ran.
- `LocalServer` addresses are taken from a LAN connection only, never from an exchange over iroh.

### 2.4 Peer manager: devices only while no node

- Third source next to `nodePeer` and `localPeers` (`peermanager/manager.go:120-125`): `devicePeers`, filled in `fetchResponsiblePeers` (395-398) from `DevicePeerIds(spaceId)` and the connector's live set (`ConnectedDevice`), which holds iroh connections only. It never dials.
- **One** device is served, only when `nodePeer` is nil or closed. The device of the round is a counter that a head-sync read advances at most once per 20 seconds, the head-sync period (`config.go:579`): the diff, its `KeepAlive` and the broadcasts of one round use the same device, and a round that used up its whole deadline still moves on by one device. The device is picked when the list is read (`GetResponsiblePeers`); `publishLocked` (586-610) gives the candidates their close watchers and wakes the waiters.
- A LAN peer whose pooled connection runs over iroh (its LAN connection died and the device came back over iroh) is dropped from the LAN list by the manager's local pass. Its address goes to the ticket and it stays connected as a device.
- The provider signals a fetch to the affected managers when the device list changes, as `onLocalPeerUpdated` does (`provider.go:156-172`). Waiters in `GetResponsiblePeers` (246-276) wake through the existing channel.
- **Head updates, device without a node:** nothing new. `BroadcastMessage` (225-235) sends to the served list, which now holds the device.
- **Head updates, device with a node, to a sibling without one: leases** (`peermanager/leases.go`, the design of any-sync-sdk v0.8.5). They replace the stream tags for own devices over iroh.
  - *Asking.* While a Space has no live node served, its peer manager asks the connected own devices over iroh that are hinted for the Space and are not LAN peers: one `SpaceSubscription{Subscribe}` each, every 30 seconds, at once when the node state changes and when a device connects. When a node is served again after an ask, it sends one `Unsubscribe`.
  - *Honouring.* A device that receives the message from an own device over iroh records the ask: Space → peer → time. It is honoured for 90 seconds from the last ask. Nothing else is involved: not the stream it came on, not its tags, not whether the Space is open. Only well-formed Space ids count, at most 64 per message, and an ask is recorded only for Spaces on this device's disk.
  - *Pushing.* A broadcast of a head update also goes to the peers with a live ask that are connected over iroh, are not LAN peers and are not among the peers the broadcast went to already. Each gets its own send. Expired asks are dropped as they are read.
  - *Sending.* Asks and pushes are written to the stream that is open to the device (`SendById`). They never go through the stream pool's `Send`: that runs on the four workers every Space shares for its nodes and LAN peers and opens a stream on one of them with no deadline. Without a stream, the provider opens one in the background: one opening per device, 10 seconds, with the provider's context, so the stream does not end with the Space manager that happened to need it. The goroutine of such a stream ends when the stream does, when the connection closes or when the provider closes, which waits for it.
  - Which transport the message's stream runs on decides whether it is a lease. Only a context that names no transport is told by the connector's live set.
  - Losing either message is harmless: a lost ask is sent again within 30 seconds, a lost withdrawal expires within 90.
  - **The wire is unchanged**: the existing `SpaceSubscription` message, no proto change. Only what the receiver does with one from an own device over iroh is different. A LAN or node stream keeps develop's tags, because older clients reach us only over those; a stream to a device over iroh opens without the subscription preamble.
  - **30 s and 90 s are a contract between versions** (`DeviceLeaseRefresh`, `DeviceLeaseExpiry`): a sender must ask again well within the expiry of every receiver it may meet, and a receiver must never expire an ask sooner than three times the cadence of the slowest sender it may meet. So the refresh may only get shorter and the expiry only longer.
- `KeepAlive` goes to the node and the LAN peers only. Own devices over iroh are left out, the device of the round included: they are asked by the lease path, and `KeepAlive` is sent by the shared workers. With nothing but a device served it sends nothing.
- On a LAN or node stream, a subscription tags the stream with every valid Space id it names, loaded here or not, as on develop and in the SDK; at most 4096 per message. An unsubscribe removes every valid id it names, uncapped: removing cannot grow anything, and its size is bounded by the message's. The sender subscribes its loaded Spaces.
- A subscription message over 512 KiB is refused on its raw size, before it is decoded.
- A head update for a Space that is not loaded here is dropped. Returning the error would end the stream, which every Space of that peer shares.
- **A Space pull rotates over the devices.** A Space that is not on this device is pulled with a peer manager made for that attempt, which asks the device of its round. Where the rotation stands is kept per Space in the provider, so the next attempt asks the next device. A unary call to the device of a round has a 30-second deadline of its own: the pull of the Tech Space runs under the context of the whole start, and a device that keeps its connection open and grants no stream, or no answer, would otherwise hold it until the start is cancelled. The deadline is the earlier of the caller's and those 30 seconds, and the call is bound to the caller: the sub-connection handed to the caller ends every request and stream made on it at that deadline, at once when the caller is cancelled (`AccountStop` cancels the start), and at the latest when the call returns, whatever context the request names. So the call returns at the deadline or the cancellation, and nothing of the attempt is still running when the pull moves on.
- LAN peers are untouched. No path uses `CtxResponsiblePeers` for an open.

### 2.5 Backup status on the block read path

- New `rpcstore.ContextWithBackupState(ctx, BackupState)` next to `ContextWithWaitAvailable` (`rpcstore/store.go:44-55`), with `BackupUnknown`, `BackedUp` and `NotBackedUp`. `fileobject.BackupStateOf` maps the status values.
- The read of a file's variants, when the object is initialized or indexed (`editor/files.go`, `fileobject/fileindex.go`), carries the object's status too, and so does the read of its media metadata (audio tags, EXIF) by the indexer: a file that is not backed up and has no indexed variants would otherwise stop at the node's "not found".
- One injection point for the content instead of four call sites: `fileObject.GetFile` / `GetImage` (`core/block/editor/fileobject/fileobject.go:41-55`) pass the object's `fileBackupStatus` into `files.NewFile` / `files.NewImage` (`core/files/file.go:174`, `image.go:40`), and their readers (`file.go:157`) wrap the ctx. FileDownload, the gateway, the API and the HTML converter all go through `GetFileData` / `GetImageData`. Raw-id paths and the cache warmer carry no status, which means unknown.
- Read order in `getLocalThenNode` (`store.go:308-319`). Step 1 is develop's `getFromLocalPeers`, untouched.
  - **Backed up or unknown:** LAN peer → node. Only when the node cannot be reached (`getNodePeer` fails, 221-228) → connected devices. A "not found" from the node is final.
  - **Not backed up:** LAN peer → connected devices → node (see section 3).
- Device read: connected iroh devices, those hinting the Space first, banned ones skipped (the existing ban map). It reuses `fetchBlockFromLocalPeer` (467-490) for the idle-bytes watchdog, then checks `k.Prefix().Sum(data)` against `k`. A mismatch strikes the device. "Not found" moves to the next device without a strike; for that the device-side `BlockGet` handler now answers a missing block with `ErrCIDNotFound` (`core/files/filestorage/rpchandler.go:63-78`). `GetMany` (603-646) gets this through `getLocalThenNode`.
- "The node cannot be reached" means no node connection could be made, or it closed under the call, or the new stream was reset or closed in its protocol handshake (yamux or QUIC). A node that answered, also with an error, is final.
- The local-cache write in `proxystore.go` is not touched.

- A LAN entry whose pooled connection runs over iroh (the LAN connection closed and the device came back as a device) is no LAN peer for a read: the LAN step comes before the node and checks nothing. Its blocks go through the device path.

### 2.6 `fileBackupStatus` and auto-download

- **How it travels:** it is a synced detail of the file object (`pkg/lib/bundle/relations.json`, `"source": "details"`). It starts as `Queued` at creation (`core/files/fileobject/service.go:494`). Only devices of the creating account queue the upload (`core/block/editor/files.go:100-118`) and write later values (`core/syncstatus/service.go:67-76`). `Synced` is sticky. Other devices, and other members, receive it with the object's tree.
- **Read order per value:** `Synced` (4) is backed up. `Queued` (5), `Syncing` (2), `Limited` (3) are not backed up. `Unknown` (0) and `SyncedLegacy` (1) are unknown, so backed up. The value can lag: an upload can finish before the `Synced` change arrives.
- **Auto-download is develop's: backed-up files only** (filter `Synced`, `filedownloader/downloader.go:111-127`). PR A adds no lane for files that are not backed up. Such a file opens and downloads on demand through the read path of 2.5; it is not fetched in the background. The lane built for it (a parked set probed with `BlocksCheck`) was cut after review round 2.
- **Wi-Fi only:** `Run` (`filedownloader/service.go:121-131`) applies the same predicate as `networkStateChanged` (252-270) to `GetNetworkState()`. The predicate no longer overwrites the setting: on develop, leaving Wi-Fi cleared `isEnabled`, so the downloader never came back. A network that was never reported in this process still reads as Wi-Fi, as on develop; an account restarted inside the process keeps the type the client reported before, and the first report to the new app is compared with that type, not with the new app's zero value (`core/device/networkstate.go`). The downloader's hook applies the network the device is on when it runs, not the one it was called for: the hooks of two overlapping reports can run in either order.

### 2.7 Runtime toggle

- Proto: `Rpc.Account.GlobalP2PSet { Request { bool enabled = 1; } Response { Error } }`, with the error codes of `EnableLocalNetworkSync` (`commands.proto:1286`), and `rpc AccountGlobalP2PSet` (`service.proto:59`). `enum GlobalP2PPreference { UseSaved, Enabled, Disabled }` and `globalP2P = 12` on the `AccountCreate` and `AccountSelect` requests are kept from the old PR. `ChangeNetworkConfigAndRestart` gets no field, and `AccountSelect` gets no restart logic.
- Persistence: the opt-out is its own file, `<repo>/globalp2p.off`, written atomically. `config.json` recovery rewrites the whole file (`config.go:395-410`), so a flag stored there would be cleared silently.
- Enabling is refused while the network's block is unusable: it was only tolerated because the device had opted out. A block that does not parse is handled like an invalid one; the node configuration is decoded apart from it.
- Effective state = not `LocalOnly` && the YAML block is enabled and valid && no opt-out && (not mobile || foreground). An invalid block is logged and counts as disabled when the device opted out; otherwise it is a config error as in the old PR.
- **An iroh relay is named by its origin.** A `relayUrls` entry with a path makes the block invalid. go-iroh since v0.5.1 joins its relay path onto the URL's, as the Rust client does (`https://host/relay` is dialed at `/relay/relay`; v0.3.0, before the bump, dialed `/relay`), so such a URL would silently mean another endpoint. It is refused rather than rewritten either way. `pkarrRelayUrls` keep their path.
- `Service.SetEnabled` writes the file first, then sets the desired state (2.8). Disabling closes the endpoint and withdraws the own entry.
- **The withdrawal is owed by the repository, not by the process, and per relay set.** `<repo>/globalp2p.published` lists the relay sets (a hash of the network id, the relay lists and the account key) the device published itself on. A set is added before the device first publishes on it and removed once its tombstone is on that set's relays. A device that is opted out and has the set of its current configuration in the file withdraws, with no endpoint open: after a runtime opt-out, after an `AccountSelect` that starts it opted out, after an opt-out made offline and a restart. A withdrawal that fails is tried again (1 to 10 minutes apart, and at once when the network is back).
  - A withdrawal counts only when the tombstone is on every relay of the set, written or found there, in one pass, and the record of that pass carries it: a pass in which one relay took it and another refused does not count for the retry that follows. When a relay holds a record of a later layout, which this version reads and never overwrites, nothing is written and the withdrawal stays owed.
  - A set this run is not configured with stays in the file until a run is: a withdrawal on one set never settles another.
  - No set is dropped from the file but by its withdrawal. A file in the earlier plain format, or one that cannot be read, counts as published on every set, minus the sets withdrawn since; it is rewritten in the current format, not reset.
- `AccountChangeNetworkConfigAndRestart` validates the `p2p.global` block before it stops the running account (for a device that would use the block). The block is read from where the start will read it: the request's file, the one `ANY_SYNC_NETWORK` names, or the bundled configuration.

### 2.8 Endpoint lifecycle and mobile foreground

- A stock `irohTransport` cannot run again after `Close`: its run context is made in `Init` and cancelled in `Close` (any-sync `net/transport/iroh/iroh.go:136-186`, `660-668`). The wrapper keeps the `*app.App` and the accepter that `peerservice` set once (`peerservice.go:88-90`), and builds a new stock instance per open: `iroh.New()`, set accepter and filters, `Init(app)`, `Run(serviceCtx)`.
- **Relay protocol versions.** go-iroh v0.6.0 added relay protocol v3, which binds the handshake signature to the relay's URL, a minimum-version option (`iroh.WithMinRelayProtocolVersion`) and the 426 answer for a client with no common version. The stock any-sync transport sets no minimum, and go-iroh's zero value is v1, so the client offers v3, v2 and v1 and takes whichever the relay picks: a relay of an earlier release, which speaks v1 or v2 only, still serves it. `TestTransportConnectsThroughRelaysOfEveryProtocolVersion` connects two devices through local relays pinned to v1 and to v2, and through one that speaks v3. The relay URL rules of 2.7 and the ticket check are unchanged: go-iroh v0.6.1 changed neither its relay URL normalisation nor its ticket encoding.
- The bind retry (1 s to 1 min) runs on the service's context. `Dial` with no instance returns `iroh.ErrNotRunning`.
- One lifecycle goroutine owns open and close. It reads a desired state where the latest value wins, so a burst of events costs one transition. No lock is held across `Close` or a callback.
- Mobile (`runtime.GOOS`, as `networkstate.go:411`): the service implements `StateChange` (as `networkstate.go:299`). Background schedules a close after a 3-second grace; a foreground inside the grace cancels it. A foreground after a longer background always closes and reopens, also when the process was suspended before the timer fired. That is at most one close and one open per background interval. The interval counts the time the phone slept (wall clock, not only the monotonic one, which stands still during sleep).
- Closing also stops the record cycle and the connector, so the pkarr client makes no requests in the background.
- The app state is kept for the process (`accountp2p.NoteAppState`, fed by `AppSetDeviceState`): an account restarted while the app is in the background gets a service that starts closed, not one that opens the endpoint until the next report.
- An in-flight read fails with a closed connection. The block read moves to its next source or returns the error at once. Nothing waits for the foreground. The peer manager drops the device through its existing close watcher (`manager.go:635-646`).

### 2.9 P2P status

- `countOpenConnections` (`core/peerstatus/status.go:280-283`) counts LAN peers of the Space plus `DevicePeerIds(spaceId)` that the connector holds an iroh connection to. One connection per device makes the two sets disjoint; a device named by both is counted as a LAN peer.
- `P2PStatus.Update` (`events.proto:1453-1458`) keeps `devicesCounter = 3` as the sum and adds `repeated string localDiscoveryPeerIds = 4` and `repeated string irohPeerIds = 5`, as the old PR did. `Connected` is reported when either list is non-empty, also when LAN discovery is `NotPossible` or `Restricted`.

### 2.10 The account Object is never created for an existing account

With devices as sources, a fresh device can pull the Tech Space from a device through develop's startup path. Develop's `techspace.Run` then created the account Object when it could not be opened within 15 seconds (`space/techspace/techspace.go:160-175,233-243` at `82584925f`), and `initAccount` created a Tech Space after a 15-second timeout. Both were migrations. On a device still fetching the account they write a second Object, a parallel branch that can win over the real one. Both are removed.

- **One decision:** `space.service.mayCreateAccountObject` (`space/service.go`). No timeout, no answer of a device or a LAN peer and no unreachable node leads to a creation. A start may create the account Object:
  - in `AccountCreate`;
  - on the device whose `AccountCreate` was interrupted. The marker `<repo>/account.creating` (`core/anytype/config/accountcreation.go`) is in the repository from its first moment: `AccountCreate` builds the repository aside, with the device key and the marker, and renames it into place (`core.WalletInitNewAccountRepo`). The marker authorizes only as a regular file that names this account;
  - with the Tech Space of an account from before the Tech Space: only when a node responsible for the Tech Space answered that it does not exist (`spacecore.pullTracker` attributes pull results to peers), the personal Space is on disk, and this device has no Tech Space storage;
- **Not created:** the account Object of an account that has a Tech Space and no account Object anywhere (last opened before September 2024). Stock any-sync answers "the tree is missing" (`ErrGetTree`) for a node's failed storage read as well, so no answer says that the Object exists nowhere. Such an account waits (section 4).
- **The wait:** `techSpace.waitAccountObject`. A pass opens the Object the way develop did, then asks every peer by name (LAN peers, connected devices, the Space's nodes), each under a 15-second bound: asking "the responsible peers" reaches only the first of them. After the first pass tree sync is started, so head sync can bring the Object too. "Open" means the real Object: a change beyond the derived root, or its analytics id. The wait ends when the Object is open, the start's ctx is done or the tech space is closed.
- **A bare root on this device** (what an earlier start that got no further leaves behind) is not fetched by asking for the tree: the same root comes back. Every named peer is asked for the changes beyond it (`SyncWithPeer`). The answers are applied through the tree manager, which reaches the Tech Space of a start that still waits (`space.service.StartingTechSpace`, for the account Object only). The Tech Space is announced by its own run, once it holds its Space and its object cache (`AccountObjectStart.OnWaiting`). Without that the tree manager waited for the account to be ready, which is what this wait decides, and `AccountSelect` waited for itself with a healthy node at hand.
- **A resumed `AccountCreate`** is not a new account for the config. The account Object's initializer pushes the first change for it as well (the creation marker is the signal), also over a document an earlier resume left with its id only. The marker is cleared after that change is committed.
- **The Tech Space load** waits the same way (`loadExistingTechSpace`): "the Space is missing" from a peer that is no node is retried, and so is a pull that broke off (a closed stream, a yamux or QUIC reset, a timeout, no connection). Such a failure no longer ends a cold `AccountSelect`, which would also remove the repository of a device being restored. A QUIC reset is quic-go's on a node or LAN connection and go-iroh's own on a device's; the latter is told by `iroh.AsStreamError` (go-iroh v0.6.1).
- **A pull stores only the Space that was asked for.** Stock validation checks the answer against itself, never against the requested id. Heart carries the id in the context of the load and `CreateSpaceStorage` refuses another one before anything is created. This covers the Tech Space, and holds whenever a load named its Space, also with an empty id.
- **Space ids are validated** (`spacedomain.ValidSpaceId`: not empty, at most 128 characters, the alphabets of a cid and a replication key and the dot between them) before they are used as a cache key or a directory name: in the space core's `Get` and `Pick`, in the handlers that take one (`HeadSync`, `SpacePull`, `SpacePush`), in subscription messages, in the v1 LAN exchange (both the request's list and the reply's) and in the storage service. The marketplace's id (`_anytype_marketplace`) is not a Space id in this sense and needs no exception: it is a virtual Space that never reaches the space core's cache, so no Heart sender ever names it in a subscription.
- The marker that authorizes a creation is checked on the handle that is read: a regular file, owned by the user, that nobody else can write. On Windows the markers get an owner-only DACL.
- **No leak:** the factory registers a tech space only after its `Run` succeeded. A failed or cancelled run closes it and the object cache built for it (`spacefactory.runTechSpace`). A sync worker that asks for the Tech Space without a deadline is released when the service of a cancelled start closes, and the P2P status worker starts in `Run`, not in `Init`.
- **Publishing:** a device publishes itself in the account record only once its account is ready (`Service.AccountReady`, called where `techSpaceReady` closes, `space/init.go`).

### 2.11 Proto changes in Phase A

`Rpc.Account.GlobalP2PSet` with its service method; `GlobalP2PPreference` with `globalP2P = 12` on `AccountCreate` and `AccountSelect`; `P2PStatus.Update` fields 4 and 5. `AccountRecovery.PeerKind.GlobalPeer = 2` waits for Phase B.

## 3. Settled decisions that cost more than expected

- **Decision 10, a file that isn't backed up: "a LAN peer, then own devices".** Develop ends every read at the node with `Wait = IsWaitWhenAvailable(ctx)` (`rpcstore/store.go:572-598`), and all user read paths set it (`core/block/files.go:69`, `gateway.go:442,500`, `api/filecontent/content.go:51`, `filedownloader/service.go:273`). The status is written only by the creating account and can lag. Without the node, a member opening a file that another account is still uploading gets "not found" where develop waits and then shows it; so does a device whose `Synced` change has not arrived. The design keeps the node as the last step for these files. This deviates from the letter of the decision: open question 1.
- **Decision 13 and the runtime toggle.** The stock transport is single-use (2.8). It costs a new instance per open, not an any-sync change.
- **Decision 10 anchors.** The read logic at `store.go:204-236` in the brief is now `store.go:308-345`: a 2-second connect budget, a 5-second idle-bytes watchdog and bans growing from 10 s to 5 min. "Keep exactly" is applied to that code.
- **Decision 1, "the connector calls `peerservice` directly".** Not kept, after review. `peerservice.Dial` answers with a connection to the peer id, whichever address it has: a node's configured addresses win over the installed ticket (`net/peerservice/peerservice.go:397-407`), and `CtxWithGlobalDial` also permits yamux, so a LAN list reinstalled between plan and dial is dialed too. Either connection would enter the live set without the account check, and `peer.NewPeer` serves streams before the connector could look. The connector therefore dials the checked transport itself, with the ticket it planned for. Everything else of decision 1 holds: one pool, `pool.AddPeer`, one connection per device, the address book.
- **Decision 1 and LAN arrival.** The SDK lets a LAN entry take over while the pooled connection is still iroh (`p2p/exchange.go:140-147`, `pool.go:332-345`). In Heart that would let a relay connection act as a LAN peer for head sync and file reads. 2.1 adds the make-before-break dial. It uses only stock `peerservice.Dial` and `pool.AddPeer`.

- **Decisions 9 and 13, a reopened endpoint.** Found while implementing, with a probe against two real endpoints and a local relay (eight dials in a row failed the same way; `TestTransportReopens` dials from a third device for this reason). After a device reopens its endpoint, a dial from an endpoint that connected to the old one fails with `0-RTT rejected`, every time, until the dialing endpoint is reopened too. The dialer resumes the session of the old endpoint, and the stock `Dial` (any-sync `net/transport/iroh/iroh.go:446-468`) closes the connection instead of continuing without early data; go-iroh keeps the error and the session cache internal. The device that reopened has an empty cache and dials out fine, so the pair still connects, from that side only. The connector counts the failed direction as an ordinary failure with backoff. An app restart should behave the same way; that was not measured. The clean fix is in any-sync's iroh transport. **Accepted for PR A**; the fix is tracked upstream.
  - Checked again after the bump to any-sync v0.13.11 (go-iroh v0.5.1, quic-go v0.66, whose 0-RTT tickets are bound to the version): unchanged. Against a local relay, eight dials in a row from the endpoint that knew the old one failed with `0-RTT rejected`; the reopened endpoint dials out and accepts a third device fine. Checked once more with go-iroh v0.6.1: the same eight failures.

Nothing else needs an any-sync change.

## 4. Known limits

- **The wait in `AccountSelect` holds the application lock.** A start holds `s.lock` for its whole duration, by design on develop (`core/application/app_start.go:16-52`), and the wait for the Tech Space and the account Object is part of the start. While it lasts, every RPC that needs the app blocks behind it: `AppSetDeviceState` (so a mobile app that goes to the background during the wait does not close the endpoint), `AccountGlobalP2PSet`, and the rest. The wait can be cancelled, without the lock: `AccountStop` cancels the start's context and returns at once, and a newer `AccountSelect` or `AccountCreate` supersedes, that is cancels, the one in flight (`beginStart` / `cancelStart`, `app_start.go:59-110`). Both waits end on that context. A client that wants out of a stalled start calls `AccountStop`. Nothing new was added for this.
- **A reopened endpoint cannot be dialed by the siblings that knew the old one** (section 3). Fix upstream, in any-sync's iroh transport.
- **go-iroh's relay client follows redirects.** Heart checks the relay URL of a ticket against the network's list, but an allowed relay could redirect the WebSocket to an unlisted host. The pkarr client refuses redirects; the relay client is go-iroh's. Upstream.
- **A concurrent pkarr writer can downgrade the record version.** A writer that read version 1 can publish over a sibling's version 2 with a later timestamp: the PUT has no precondition. The no-downgrade rule holds for versions a writer saw. Upstream (conditional publication).
- **An account from before the Tech Space cannot start offline or with slow nodes**, until Phase B: its Tech Space is created only on a node's answer.
- **An account dormant since before September 2024** (a Tech Space, and no account Object anywhere) **waits in `AccountSelect` until it is cancelled.** Nothing creates its account Object: no peer's answer is authoritative (2.10).
- **An inbound iroh connection can replace a LAN connection that was pooled in the moment between the handshake filter's check and the stock accept path's `AddPeer`.** The pool has no "add unless" and the accept path is stock. The device then runs over iroh until the next LAN exchange, whose make-before-break dial puts the LAN connection back (2.1).
- **An opt-out and an opt-in within the same second can leave the device out of the record for one cycle**: the tombstone and the new entry carry the same stamp, and the tombstone wins the tie. Accepted.
- **Files that are not backed up are not downloaded in the background.** They open on demand (2.6).
- **A resumed `AccountCreate` does not create the first Space** if the process died before it existed. Separate ticket.
- **The existing auto-download lane drops the error of a broken DAG walk**, as on develop. Separate ticket.
- **A withdrawn ticket leaves a nil entry in the peer service's address map**: stock `SetPeerAddrs` has no delete.
- **Some valid tiled TIFFs get no preview.** `golang.org/x/image` v0.48, which any-sync v0.13.11 requires, refuses a tile that exceeds the image by more than 16 pixels in one dimension when the tile is over 1024 pixels in either (`tile size exceeds image size`), for example a 2048×128 image stored in one 2048×256 tile; v0.27 decoded it. The decode fails soft, as for any image that does not decode: the mill error is an `ErrProcessing`, and the uploader stores the file as a plain file, without image variants (checked with such a TIFF). `x/image` is not downgraded. Separate ticket.

### Tickets outside PR A

Found while building or reviewing PR A, and not changed by it:

- CID verification of block reads over a LAN connection (develop reads them unverified).
- A resumed `AccountCreate` skipping the first Space.
- Develop's auto-download dropping the error of a broken DAG walk.
- The `TestFlatstoreGarbageCollect` flake (the test never closes its store).
- any-sync: the iroh dial giving up on "0-RTT rejected" instead of retrying without early data.
- `AccountRecoverFromLegacyExport` forcing a new account, which bypasses the rule of 2.10.
- go-iroh: the relay client following redirects.
- pkarr: a concurrent writer downgrading the record version.
- any-sync: the peer service's address map has no delete.
- any-sync: the stock `SpacePull` client dereferences a missing payload (Heart's `SpacePush` handler checks it).
- any-sync: Snappy allocates to the declared decoded length before validating.
- any-sync: a pool `AddPeer` that refuses to replace a connection of another transport (the LAN window above).
- x/image v0.48 refusing some valid tiled TIFFs, which then upload without a preview (section 4).

Deferred in review round 3:

- pkarr tombstone robustness: a sibling's merge shortens the tombstone's stamp; a sibling's cap or packet-size trim can drop a tombstone (its writer's own no longer can); the tombstone is renewed on the healthy relays while one relay is offline.
- The record layout version seen by a lookup is forgotten when the lookup is cancelled before any answer was kept.
- Connector edge cases: a stale adoption can reclassify an outbound connection; an expired inbound reservation delays a dial by about 45 s; a known id can repeat credential checks within 20 s.
- Address-book entries left by LAN peers that share no Space. Tree-sync workers started by `RefreshTrees` for a peer no round ran with.
- Marker authority: a Windows reparse point or a macOS ACL on a restored marker.
- any-sync: the generated decoders of `SpaceExchangeV2` and `BlocksCheck` allocate before a handler can apply its limits; needs a per-RPC size ceiling.
- A node coming online makes both send paths skip a leaseholder for one update; the next diff covers it.
- The `core/files` `TestIndexFile` flake (a whole-second comparison under `-race` load).
- The `core/acl/retryscheduler` load flake.
- A device that opted out while its relays hold a record of a later layout retries its withdrawal for as long as that lasts.

## 5. Phase B hook

The seed step sits in `space/service.go` `initAccount`, before `loadTechSpace`, and runs when `repoWasMissing` (`core/application/account_select.go:139-188`), when there is no Tech Space storage, or when the `_client` document says `seed: pending`. It takes over the legacy Tech Space creation, which Phase A allows only on a node's answer (2.10), and adds the detection of accounts from before the Tech Space. It pulls with stock `spacePullWithPeer` from the devices of 2.3. The `AclRecords` change in `SpacePull` (`rpchandler.go:152-186`), restore progress, the shorter expiry of entries that never served and `PeerKind.GlobalPeer` also belong to Phase B. Never creating the account Object, the creation marker and publish-after-ready moved into Phase A (2.10).

## 6. Decisions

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

   The counters are a debug-stat provider (`net.accountp2p.headsync`) and a summary log line at most every 10 minutes. Those two stay per Space and device, on the device. The fleet-wide answer comes from the P2P statistics event (`net/p2pstats`, group F of `docs/P2PQualityTelemetry.md`): for every round this device runs against an own device it sends whether the round found the Spaces equal, different or failed, and the bytes of the answered requests, as daily aggregates with no Space or device named. A device is picked only while no node is served, so every such round is one without a node, and the share of equal rounds is the number the dedup decision needs.

8. **A reopened endpoint cannot be dialed by the siblings that knew the old one** (section 3): accepted for PR A, fixed upstream.
9. **The account Object is never created for an existing account, in PR A** (2.10), with the creation marker and publish-after-ready.
10. **The Wi-Fi-only fix stays in PR A.** Develop's dropped walk error on the existing auto-download lane stays as it is and gets its own ticket.

11. **Review round 1.** Legacy Tech Space creation is blocked in PR A except on a node's answer. The `AccountSelect` wait stays "wait until cancelled". The go-iroh redirect and the pkarr version downgrade are upstream items. (Its fourth point, the account Object of a dormant account on a node's answer, was withdrawn by decision 12.)

After review round 2:

12. **The dormant-account fallback is dropped.** No answer of a node authorizes creating the account Object (2.10). Creation is allowed in `AccountCreate`, in its resume on the creating device, and for the Tech Space of an account from before it on a node's "Space missing".
13. **The auto-download lane for files that are not backed up is cut from PR A** (2.6). The on-demand device read path stays.
14. **Head updates to own devices over iroh go on leases**, with the existing message and no proto change; 30 s refresh and 90 s expiry are a contract between versions (2.4). They replace the stream-tag subscription for those devices and the two races it had.
15. **`AccountSelect` waits until it is cancelled**, holding the app lock; no mechanism is added (section 4).
16. **Separate tickets**, not code in PR A: see "Tickets outside PR A" in section 4.

After review round 3:

17. **Space ids from a peer are validated in PR A** (2.10).
18. **LAN and node subscription tags follow develop and the SDK**: the receiver tags every valid id, capped, with no "loaded here" filter (2.4).
19. **The items deferred in round 3 are tickets only** (section 4).

After the verification of round 3:

20. **any-sync is bumped to v0.13.11** (go-iroh v0.5.1, quic-go v0.66, drpc v1.1). The reopened-endpoint limit was checked again and stands (section 3).
21. **The fixes of round 3 were corrected where they fell short**: the device call's deadline is inside the call; the tombstone is tracked per relay and per pass; the publication marker forgets no relay set; `KeepAlive` leaves devices to the lease path; a bulk unsubscribe is not cut.

After the verification of the bump:

22. **Final narrow fixes**: a withdrawal keeps its own tombstone in a full record and is settled only by a record that carries it (2.2, 2.7); a device call ends at the earlier of the caller's deadline and its own 30 seconds, and at once when its caller is cancelled (2.4); an iroh relay URL with a path is refused (2.7); a go-iroh stream reset is a transient pull failure, told by `iroh.AsStreamError` after go-iroh was raised to v0.6.1 for it (2.10). The TIFF regression of `x/image` v0.48 is a ticket (section 4).

How the counters of decision 7 are taken:

- Initiated rounds: head sync gets the device behind a wrapper (`peermanager.countedPeer`) that counts the `HeadSync` requests on the sub-connection of one diff. A round of a single answered request found the Space hashes equal; a round with a failed request is counted as failed.
- Trees handed to sync: the tree syncer reports them to the same wrapper (`treesyncer.SyncAll`). The sync queue merges repeats, so it is an upper bound.
- At most 512 Space and device pairs are kept; the oldest goes first.
- Received rounds: counted in the `HeadSync` handler for callers over iroh. The receiving side does not see where a round ends: a round starts with the request for the whole key range, and one that finds a difference sends that request twice in a row, so two of them within 5 seconds are one round. A received round counts as "no difference" once the next one starts and it had one request.
- A round that differs only in the ACL or the key-value store syncs no tree and is not counted as "no difference".
