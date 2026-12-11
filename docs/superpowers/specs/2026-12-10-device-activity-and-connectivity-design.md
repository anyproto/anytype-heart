# Device list: sync state per device

Design, 2026-12-11. Implemented. Claims about existing code were checked in the worktree `anytype-heart_devicelist` (branch `go-0000-device-list-sync-state`, `develop` at `8011cc42a`, any-sync v0.13.11). Code references are `path:line` in that tree; `any-sync/…` means the module cache copy of v0.13.11.

## Goal

A user's devices sync through nodes when hosted sync is on. Without it, they sync with each other directly, over LAN or iroh, and only while both are online. The device panel must make one thing clear: which of my devices may not have my latest changes.

## What the panel shows

| | Hosted sync on | Hosted sync off (P2P) |
| --- | --- | --- |
| Name | The nickname if one was set, otherwise the model, otherwise the hostname | same |
| Icon | From the device kind: phone, tablet, laptop, desktop, server | same |
| **Online** | A live LAN or iroh connection to the device right now | same |
| **Syncing** | not shown | Online, and the last comparison still found differences |
| Otherwise | **Last synced 2 h ago**: the device's own last sync with the cloud, as it reported it | **Last synced 2 h ago**: the last time this device and that one were found equal |
| Warning | none in v1 | **May be missing changes from this device since 14:02** |
| No data | **Unknown** | **Never synced directly** |

Rules:

- **"Last synced" is the latest equal comparison in any content space.** A comparison is equal when it finds no tree differing and none missing on either side. A round that only queued transfers does not count, and the Tech Space does not count. The row carries one time and no per-space detail. Comparisons with a LAN peer run about every 20 seconds; iroh devices take turns, so the value can lag by several rounds.
- "Last synced" is about data, not activity. "Last seen" is phase 2.
- In P2P mode the sync status of a row comes only from what this device observed directly. Nothing is relayed through a third device.
- The warning speaks only for changes made on this device, and says "may": the other device can have them through a third one. Online and the warning can show together while a transfer is outstanding.
- **Active and inactive.** A device is active if it is online, or in the last 90 days wrote a report, was compared directly with this device, or was connected to it. Inactive devices are collapsed under **N inactive devices**.
  - A report that arrived through a third device counts. "Active" decides only which group a row is in and whether its pending changes are tracked. It never changes the displayed sync status.
- **This device** has its own row, always first and always active, even before its first report is stored. It has no sync status and no warning, and it is never shown as hidden on itself, whatever another device set.
- **Hide.** Each device can be hidden from the list, and unhidden from the hidden rows. Every device holds the same account key, so hiding revokes nothing.
- Devices with the same name show a short peer-ID suffix next to the name. The details show the full peer ID.

The client composes the name and the texts. Heart sends the fields.

## The old devices list is retired

The Tech Space has a devices Object: a tree document that maps peer IDs to `DeviceInfo`. Each device adds itself at start under its hostname (`core/device/service.go:84-97`). No client ever used the list, and it is a poor base:

- It only grows: every reinstall adds an entry and nothing removes one. Real accounts accumulate hundreds of stale entries and few or no renames.
- Its local cache only inserts unknown IDs (`core/device/store.go:45-55`), so a rename from another device never shows.

The new panel does not read it, and the device service of a new version stops feeding it.

**Removed:**

- The write at start: `loadDevices` and `getDeviceObject` (`core/device/service.go:75-151`). The device service no longer opens, derives or changes the devices Object.
- The common-db cache: `core/device/store.go` with its test, and the `store` field of the service. At start the service drops the leftover `devices` collection of the common db if it exists.
- The hook: `SaveDeviceInfo` (`core/device/service.go:160-175`), its `AddHook` call (`core/block/editor/devicesobject.go:28`), and the `deviceService` dependency of the editor factory (`core/block/editor/factory.go:75-77`, `:96`, `:123`, `:133`, `:264`).
- The old rename path in `UpdateName` (`core/device/service.go:177-191`) and the old `ListDevices` (`service.go:193-195`).

**Stays:**

- The change types `DeviceAdd` and `DeviceUpdate` (`pb/protos/changes.proto:72-73`, `:180-184`) and `model.DeviceInfo`.
- The state code that applies and produces them: `core/block/editor/state/change.go:323-326`, `:536`, `:968-982`, and `ListDevices`, `AddDevice`, `SetDeviceName` in `core/block/editor/state/state.go:1911-1960`.
- The editor `DevicesObject` and its factory case, without the hook, and its smartblock type.
- The field `devices = 2` of `Rpc.Device.List.Response`, marked deprecated and always empty.

The devices Object itself is not retired. Older clients still change it, and a new version still receives, loads and syncs that tree through ordinary tree sync.

What this costs:

- An older client's list no longer gains devices that run a new version. A rename made on an older client is not seen by a new one.
- A client that reads only field 2 of `DeviceList` shows no devices on a new heart.
- After a downgrade, the old version's cache starts empty, and edits made while downgraded are not tracked by the new tracker.

## Design

Four pieces of data, one composer:

| Data | Where | Written by | Synced |
| --- | --- | --- | --- |
| Device report | Tech Space KV, key `devices/report/v1` | each device, its own row | yes |
| Nickname, hidden | account object, collection `account`, one document per device | any device | yes |
| Direct sync state | common db, collection `device_sync` | this device | no |
| Online | memory | this device | no |

### 1. Device report

One KV row per device under the shared key `devices/report/v1`. **A row is what puts a device on the list, and what makes a peer ID an own device** (see section 4). The set of valid rows is called the roster below.

any-sync keeps one row per key and writer. The row ID is `key-peerId` and is checked against the signed payload (`any-sync/commonspace/object/keyvalue/keyvaluestorage/innerstorage/element.go:76`). The payload is signed by both the device key and the account key (`any-sync/…/keyvaluestorage/storage.go:216-223`), and both signatures are verified on receipt (`element.go:85-90`). No further proof is added. The signatures prove who reported; the model, the clock and the sync time remain the device's own claim.

The value is JSON, so older readers ignore fields they do not know:

```json
{
  "model": "MacBook Air (M2, 2022)",
  "chip": "Apple M2",
  "kind": "laptop",
  "hostname": "my-laptop.local",
  "platform": "Mac",
  "osVersion": "26.7.1",
  "appVersion": "0.52.3",
  "lastCloudSyncAt": 1796915000
}
```

- `kind` is `phone`, `tablet`, `laptop`, `desktop`, `server` or `unknown`.
- `platform` and `appVersion` are what the client passed to `InitialSetParameters` (`pkg/lib/initialparams/initialparams.go:36-43`).
- `hostname` is the fallback name when no model is found: Windows, Linux, and mobile clients that do not send a model yet.
- `lastCloudSyncAt` is Unix seconds, under the rule of section 5: the latest equal comparison with a responsible node in any content space. Absent until the first one. A sibling sees the value of the last report that reached it.

**Writing.** A worker of the device service waits for the Tech Space (`spaceService.GetTechSpace(ctx)`, which blocks until it is loaded, as `core/device/service.go:109` does today). Then it checks every minute and writes when one of these holds:

- this device's stored row is missing, or differs in any field other than `lastCloudSyncAt`;
- `lastCloudSyncAt` moved and the stored row is at least 15 minutes old; the first value, after none, is written at once;
- the stored row is older than 24 hours. This makes the row's timestamp evidence of activity in both modes.

Rules for the writer:

- Before the first write, `lastCloudSyncAt` is seeded from this device's own stored row and from the value kept in `device_sync`. A restart offline must not publish an empty value over a good one.
- A failed write is retried at the next check. So is a write that fails because the read keys are not available yet.
- The row is written in both modes. KV writes do not call `HeadsChange`, so a report never raises the warning.

**Reading.** The service subscribes to the key (`SubscribeForKey`), then reads all rows (`Get`), and reads them again on every one-minute tick. A subscription has no replay (`space/clientspace/keyvalueservice/service.go:248`); the tick also heals rows that could not be decrypted or parsed at first. Rows are merged by writer, keeping the higher raw `TimestampMicro`. A reader:

- drops a row whose identity is not this account. any-sync does not check write permission for plain rows on receipt (`any-sync/…/keyvaluestorage/storage.go:302-322`), so the reader does;
- drops a row whose value is not a JSON object;
- cuts every text of a report to 128 characters and treats a negative time as none;
- decodes and logs outside the state mutex, and only rows newer than the one it knows: a periodic read decodes almost nothing;
- orders rows by the raw timestamp, and uses an effective time for display and for the 90-day rule: the earlier of the raw timestamp and the local time when this row version was first seen. The effective time is stored in `device_sync` with the raw timestamp, so a row dated in the future does not look fresh again at every start. `lastCloudSyncAt` is clamped to the same effective time.

**Wrapper changes** (`space/clientspace/keyvalueservice`):

- `Value` carries no writer (`service.go:45-49`). Add `PeerId` and `Identity`, filled in `decodeKeyValue` from `innerstorage.KeyValue` (`service.go:167-182`).
- `Get` fails as a whole on the first row it cannot decrypt or decode (`service.go:190-197`). It must skip that row, log it, and return the rest.
- Both `Get` and the observer check that the row's storage key is the derived key of the client key inside the value (`service.go:155`, `:222-246`).
- The salt lookup dereferences the read key without a nil check (`service.go:117-123`). A missing key must return an error, not panic.

### 2. Detection

Best effort. It runs once, in the report worker, never blocks the start, and leaves a field empty when nothing is found. A value from the client always wins.

| Platform | Model | Chip | OS version | Kind |
| --- | --- | --- | --- | --- |
| macOS | IORegistry `product-name` of the `product` node, read with `/usr/sbin/ioreg` under a 2-second timeout; the `hw.model` sysctl if that fails | `cpu.Info` | `host.PlatformInformation` | laptop if the model contains "MacBook", else desktop |
| Windows | registry `HARDWARE\DESCRIPTION\System\BIOS\SystemProductName` | `cpu.Info` | `host.PlatformInformation` | server if the platform family starts with "Server"; laptop if `GetSystemPowerStatus` reports a battery; else desktop |
| Linux | `/sys/class/dmi/id/product_name` | `cpu.Info` | `host.PlatformInformation` | laptop if `/sys/class/power_supply/BAT*` exists, else desktop |
| iOS, Android | from the client | none | none | from the client; `phone` when the client sent none |

- Placeholder DMI strings ("To Be Filled By O.E.M.", "System Product Name", "Default string") count as empty.
- `host.PlatformInformation` is used instead of `host.Info`, which also computes boot time, host ID and virtualization.
- gopsutil has no battery API, so the battery checks above are direct OS reads.
- gopsutil reports two Windows server families, "Server" and "Server (Domain Controller)" (`gopsutil/v4/host/host_windows.go:219`); the prefix test covers both.
- **Build tags.** The constraints must be complementary, so every target selects exactly one file:
  - the stub, which returns nothing: `gomobile || ios || android`. Bare `GOOS=ios` and `GOOS=android` builds carry no `gomobile` tag; the Android makefile adds it itself (`makefiles/android.mk:5`);
  - macOS: `darwin && !ios && !gomobile`; Linux: `linux && !android && !gomobile`; Windows: `windows && !gomobile`;
  - any other target: a second stub.
- A headless or CLI client declares itself by passing `deviceKind = Server`.
- A client that sends a model and no kind gets the kind its model tells, where it tells one (a MacBook is a laptop). The kind detected belonged to the model detected.

### 3. Nickname and hidden flag

Documents in the existing `account` collection of the account object (`core/block/editor/accountobject`), one per device:

```json
{ "id": "device/<peer ID>", "name": "Travel phone", "hidden": true }
```

- The ID prefix `device/` cannot collide with the one document that exists today, `accountObject` (`accountobject.go:39`).
- No device document exists by default. One appears on the first rename or hide. An empty name means no nickname.
- A setting belongs to a peer ID. A reinstall has a new peer ID and starts without settings.
- **No new handler and no migration.** `accountHandler` upserts on modify for any document ID (`accounthandler.go:30`, `storestate/state.go:357-362`). So older clients already store these documents when they receive them, and have them after an upgrade. Older code reads only `accountObject`, by ID (`accountobject.go:157`, `:329`, `:407`).
- New methods on the account object, and on `techspace.AccountObject`:
  - `SetDeviceName` and `SetDeviceHidden`, each one `Modify` op on the device's document, pushed on the caller's context;
  - `DeviceSettings`, which returns the documents whose ID starts with `device/`;
  - `SetDevicesObserver`.
- Nicknames are cut to 128 characters, when written and when read.
- **Encoding.** `Builder.Modify` takes the value as encoded JSON (`storestate/builder.go:87`), and the existing setter builds it by string interpolation (`accountobject.go:311`), which breaks on a quote. The new setters pass `string(b)` of `b, _ := json.Marshal(nickname)`. Raw text is never spliced into the value, and the bytes are not passed as `[]byte`, which `Modify` would encode again.
- **Writes go only through `techSpace.DoAccountObject`** (`space/techspace/techspace.go:604`). It opens the object and never creates it, which is the rule `techspace.go:292-320` sets.
- **Readiness.** Both setters refuse an account object that is not ready, using the predicate `openAccountObject` already has (`techspace.go:424-432`): heads beyond the derived root, or an analytics ID. That predicate is extracted into one function and called under the object lock. A test on the analytics ID alone would reject valid objects.

**Reading and the observer.** The observer runs synchronously inside a push or an update (`core/block/source/sourceimpl/store.go:365`, `:403`), with the object lock held. The first replay at open does not call it (`store.go:275`). So:

- The service makes one `DoAccountObject` visit that reads `DeviceSettings` and registers the observer, both under the one lock. Nothing can change between the two.
- The observer only signals the service's loop. It never calls `DoAccountObject` and takes no service lock. The loop reads the settings again later, in its own visit.
- The registration lives on the object and is cleared in its close hook, which runs with the object's lock held, as every call of the observer does (`core/block/editor/smartblock/smartblock.go:1353-1354`). The service registers again when a new account run starts.
- A read that fails stays due and is retried on every tick until one succeeds. Only a difference in the settings is announced: the observer fires for every change of the account object, the inbox offset included.
- The settings last read are saved with the device in `device_sync`, so a row shows its nickname and hidden flag from the start of the next run.

Concurrent renames of one device merge as every store field does today: see problem 3 under "Possible problems".

### 4. Own devices

`SyncAll` runs for every peer, including other members' devices on the LAN (`core/block/object/treesyncer/treesyncer.go:219`). A peer ID counts as an own device only if it is in the roster and is not this device's own peer ID. Reasons:

- Pending changes must be kept for devices that are **offline**, across restarts. The connection proofs are all in memory and need a live peer: the iroh handshake (`net/accountp2p/connector.go:480-495`, remembered 24 hours, `connector.go:70`) and the LAN token exchange (`space/spacecore/accountpeers.go:147-151`).
- The LAN handshake between clients does not verify the account at all (`any-sync/net/secureservice/secureservice.go:204-212`).
- A report row is signed by the account key, is persistent, and is the same set the panel lists.

A member's device in a shared space never has a row in this account's Tech Space, so its rounds are ignored. This device's own row is in the roster but is never tracked: no round with itself exists to clear anything.

### 5. Direct sync state

A new collection `device_sync` in the common db. The name `devices` belonged to the old cache and is not reused. It is not `p2p_stats` (`net/p2pstats/writer.go:31`), which exists only with analytics on.

**What is stored.** Every document carries this device's own peer ID. Heart can regenerate a lost device key in the same repository (`core/wallet/wallet.go:119-135`); documents of another local peer ID are dropped at start.

- One document per own device (`d/<peer ID>`): `lastSyncedAt`, `lastConnectedAt`, the raw and effective time of its report, and its nickname and hidden flag as last read.
- One document per own device and content space (`p/<peer ID>/<space ID>`): the pending trees, each with the time of its first unconfirmed change, or the flag "everything since T".
- One document for this device (`self`): `lastCloudSyncAt`.

The documents also are the own-device set of the last session. They are loaded in `Init`, so an edit that arrives before the roster is read is still recorded for the devices known then.

**What a row shows**, per own device:

- `lastSyncedAt`: the latest equal comparison with it in any content space.
- `syncing`: in P2P mode, the device is online and, on this connection, the latest comparison of some content space was not equal. This is kept in memory only, is not recorded at all in hosted mode, and is forgotten when the device's last connection closes.
- `pendingSince`: the earliest first-change time over its pending sets.

**Inputs.** Two, mirroring the object sync status:

| Event | Object sync status today | Direct sync state |
| --- | --- | --- |
| This device changes a tree: `HeadsChange` (`any-sync/commonspace/object/tree/synctree/synctree.go:210`, local changes only) | The object becomes Syncing (`objectsyncstatus/syncstatus.go:99`) | Add the tree to the pending set of every tracked device, keeping the first time |
| A comparison completes: `SyncAll(peer, existing, missing)` (`treesyncer.go:219`) | For a responsible node, trees outside `existing` become Synced (`syncstatus.go:158-175`) | For an own device: drop its pending trees of that space outside `existing`; if `existing` and `missing` are both empty and the space is a content space, set `lastSyncedAt`. For a responsible node: the same test sets `lastCloudSyncAt` |

`SyncAll` is reached after every successful comparison, an empty one included (`any-sync/commonspace/headsync/diffsyncer.go:145-149`, `:190`). `existing` holds the trees that differ and the ones the peer lacks; `missing` the ones this device lacks. `SyncAll` only queues the transfers (`treesyncer.go:266-283`), which is why a comparison with a non-empty result does not move the time. File bytes have their own queue and are not covered.

**Hooks.**

```go
// core/syncstatus/objectsyncstatus
type LocalChangeObserver interface {
    TreeChanged(spaceId, treeId string)
}

// core/block/object/treesyncer
type RoundObserver interface {
    RoundDone(spaceId, peerId string, responsible bool, existing, missing []string)
}
```

Each package declares the one call it makes and looks it up as an optional component; the device service implements both.

- `TreeChanged` is called from `objectsyncstatus.HeadsChange`. That service is created per space (`space/spacecore/service.go:438`).
- `RoundDone` is called from `treeSyncer.SyncAll`, next to the existing optional observer and before the tree syncer takes its lock (`treesyncer.go:235-240`). `RemoveAllExcept` cannot serve: it does not carry `missing`.

**One mutex, no queue.** Every input updates in-memory maps under one leaf mutex: the two hooks, report reads, settings reads, connection events. Inside it there is no I/O, no callback and no event send; it is never held while another lock is taken.

- `TreeChanged` is a map lookup and insert per tracked device. The tracked devices are kept as a set of their own: an account can have hundreds of rows of installs that are long gone.
- `RoundDone` returns after one lookup for a peer that is neither an own device nor a node. The set of `existing` is built only for an own device that has pending trees in that space, and before the lock is taken.
- The maps exist from construction; the persisted state is loaded in `Init`. Spaces run only after every component's `Init`.

**Which pending sets are kept:**

- Only while hosted sync is off. With it on, no pending tree is added and stored sets are dropped at start. `lastSyncedAt` and `lastCloudSyncAt` are recorded in both modes.
- Only for active devices other than this one. When a device turns inactive, its sets are dropped. That check is also made before any fresh evidence of a device is recorded, and when the state is loaded: a warning that expired while heart was not running must not come back with the device's next report.
- Not for the Tech Space. Heart writes there on its own: the inbox offset (`core/inbox/inboxclient/inboxclient.go:118`), space views, and the nickname itself.
- At most 2000 trees per device and space, and 20,000 over all. Past either, the set is replaced by a flag "everything since T", cleared by a comparison whose `existing` is empty.
- A space's sets are dropped only when the space is confirmed left or deleted: its space view has the deleted or removing status. It is never dropped because the space is not loaded. `AllSpaceIds` lists only the controllers built so far, and spaces load lazily (`space/service.go:1047`). The check runs on the one-minute tick, for spaces that have sets or a comparison that differed; both are dropped.

**Persistence.**

- A flusher goroutine of its own saves every 10 seconds, so a slow read of the account object or the Tech Space never delays a save.
- **One flush at a time**, from the copy of the state to the commit. Two that overlap could commit an older copy over a newer one. A caller waits for the flush under way within its own deadline.
- A flush: take the flush slot, lock, copy the dirty documents and clear their marks, unlock, write. The documents of one flush are written in **one store transaction**, so a flush is saved whole or not at all. When it fails or runs out of time, every document of it is marked again. The deadline is checked between documents.
- `lastSyncedAt`, `lastConnectedAt` and `lastCloudSyncAt` mark a document dirty only when they are a minute or more past the value last marked. When the account stops or the app goes to the background, the exact values are saved.
- **Background.** On `AppSetDeviceState(BACKGROUND)` the service flushes synchronously, bounded to 2 seconds from the entry of the call, including the wait for a flush under way. A commit is not started past a flush's deadline; one that has started is not interrupted (problem 22). This runs before the durability pass that makes committed writes power-safe (`core/durability/durability.go:74-86`). State changes are delivered in registration order, and the device service is registered before durability (`bootstrap.go:386`, `:409`).
- `Close` flushes once more.
- **Loading.** A saved document that cannot be decoded is skipped and logged. A pending set whose device has no document keeps its device. When the saved state cannot be opened or read at all, the run starts empty, keeps its state in memory and saves nothing, so that what is on disk is not overwritten. The account start does not fail on it. A scan that breaks off midway counts as unreadable: `util/keyvaluestore` returns the any-store iterator's error after its loop.

**Which rounds happen** (`space/spacecore/peermanager`):

- LAN peers are always served, with or without a node (`manager.go:787-807`).
- Own devices over iroh are served only while no node connection is up for the space, one per round in turn (`devices.go:166-175`, `manager.go:442`). The turn moves at most once per 20 seconds (`devices.go:183-192`). It is best effort per space: only devices that are connected and hinted for the space take part, several devices take separate turns, and a slow peer delays the next. There is no upper bound per device.
- `ShouldSync` gates nothing per peer (`treesyncer.go:207-211`).
- **Only the initiator of a comparison gets `SyncAll`.** The responder only answers range requests (`space/spacecore/rpchandler.go:230-245`). See "The responder side" below.

**The responder side.** The product decision was to ask for a comparison back to the device after an inbound round, if a cheap one exists for a single peer. It does not:

- `HeadSync` exposes only `DiffSync(ctx)`, a whole round with every served peer (`any-sync/commonspace/headsync/headsync.go:37-42`, `:115-119`). The per-peer step `syncWithPeer` is private (`diffsyncer.go:132`).
- A whole round is what the 20-second timer runs anyway. For a LAN peer it would only shorten the wait. For an iroh device it compares nothing while a node is served, or when the turn belongs to another device.

So the gap is accepted: a device that only answered comparisons records nothing for that peer until its own next round with it. Both sides initiate while connected, so the gap is a disconnect before this device's own turn came, or the case of problem 2. A per-peer `DiffSync` in any-sync would close it and is listed in phase 2.

**Accepted limits of tracking:**

- Edits made before a device is tracked are not tracked for it: before its report first arrived, while it was inactive, or while hosted sync was on. The row then shows no warning although the device may lack them. The first comparison still shows **Syncing**.
- A comparison can clear an edit it did not cover. Local heads reach the comparison index through a queue (`any-sync/commonspace/headsync/headupdater.go:23-31`), and a failed broadcast is only logged (`synctree.go:215-218`). It needs both the lag and a failed broadcast. The node status has the same behaviour. No head-generation tracking is added.
- In a busy shared space the warning can stay up: a collaborator's newer change keeps the same tree different although the device has this device's edit. With the "everything since T" flag, any differing tree does.
- **Differences only in the key-value store or the ACL count as equal.** any-sync takes those two IDs out of the lists before it calls `SyncAll` (`diffsyncer.go:158-187`), so heart sees empty lists. Deleted trees are filtered the same way.
- **No per-space detail.** One equal content space moves "Last synced", even if another space is behind. The warning and **Syncing** cover every content space.
- A hard kill can lose up to 10 seconds of new pending entries.

### 6. Online

**Online** means the peer ID is an own device and the pool holds a live connection to it, LAN or iroh. The TLS handshake proves the peer ID on both transports.

It is computed when `DeviceList` is called, with `pool.Pick`, which never dials (`any-sync/net/pool/pool.go:754`). `accountp2p.ConnectedDevice` is not used: it knows only iroh connections (`net/accountp2p/service.go:753`), and a LAN connection must count. Each lookup is bounded to 50 milliseconds, the bound the connector uses (`net/accountp2p/connector.go:50-52`). Every listed device is looked up, and a device that is online is active, whatever its evidence.

The service registers with the peer observer fan-out (`net/peerobservermux/mux.go`). An observer must not call the pool for the named peer (`mux.go:5-7`), so for an own device an event only:

- stamps `lastConnectedAt`;
- sends `ListChanged`. After `Connected` it sends one more about 12 seconds later, because the event comes before the pool has the connection (`connector.go:53-56`);
- after `Closed`, starts a lookup off the callback: the **Syncing** state is forgotten only if the pool holds no connection to the device any more. The connection that closed may be one that another replaced.

A device can be connected before its report is read; its connection event was then a stranger's. So a device that joins the roster is looked up in the pool once, and a live connection is recorded as evidence.

A completed round with an own device also stamps `lastConnectedAt`, so the 90-day rule does not depend on these events.

`space/spacecore/accountpeers.go:279` tracks the LAN connections of own devices only while analytics record, so it is not used.

### 7. Hosted sync on or off

One function, `hostedSync()`:

- false in local-only network mode (`core/anytype/config/config.go:109`);
- false when the debug variable `ANYTYPE_HOSTED_SYNC=0` is set;
- true otherwise.

It is the one place that decides the mode.

The debug variable changes what the panel shows and whether pending changes are tracked. It does not change how heart syncs: see problem 2. To test real P2P behaviour, make the nodes unreachable, as `tests/accountp2p` does.

### 8. Lifecycle

**Start.**

- `Init` loads `device_sync` and registers the peer observer and the session hook. The maps exist from construction. A `device_sync` that cannot be opened is logged and the service runs in memory.
- `Run` returns at once. If the start's context is cancelled already it starts nothing. Otherwise it starts three goroutines:
  - **the loop** detects the device, waits for the Tech Space, subscribes and reads the reports, visits the account object, and then serves the one-minute tick and the signals from the KV subscription and the account object observer;
  - **the flusher** saves the state every 10 seconds;
  - **the announcer** sends `ListChanged`.
- **The one-minute tick** reads the reports again, writes this device's report when due, retries a settings read that is due, re-checks the 90-day window, drops the state of deleted spaces, and announces a device whose active state changed.
- `DeviceList` never waits. Before the reports are read it returns this device's row and what `device_sync` knows of.
- `DeviceSetName` and `DeviceSetHidden` return `BAD_INPUT` for an ID that is neither this device nor in the roster. Before the reports have been read once they return a not-ready error instead, mapped to `UNKNOWN_ERROR`. One 5-second deadline covers the wait for the Tech Space, the open of the account object and the push of the change, so a caller without a deadline, such as the mobile bridge, cannot hang on those. The wait for the object's lock is not covered: that lock cannot be waited for with a deadline.

**Stop.** `Close` must work on a service whose `Init` or `Run` failed or never ran: any-sync closes every component when a later one fails `Init` (`any-sync/app/app.go:276-302`). So it checks what was started:

1. Mark the service closed under the mutex. Every callback checks the mark first: the hooks, the KV subscription, the peer observer, the account object observer, the timers. The peer mux has no removal (`mux.go:33`), so a late call must be expected and ignored.
2. If the goroutines were started, cancel their context and wait for the loop, the flusher and any lookup after a closed connection.
3. If the subscription was made, unsubscribe. The account object clears its observer in its own close hook.
4. If the store was opened, flush once, bounded.

**`Close` never waits for the announcer.** On mobile an event is delivered inline (`core/event/event.go:65`), the client may call `DeviceList` from its handler, and that call waits for the application lock (`core/application/application.go:95`), which the account stop holds while it closes this service (`core/application/account_stop.go:43`). Joining a goroutine that is delivering an event would deadlock the stop. The event is an invalidation without content, so nothing is lost when one is late or, at the end of an account run, never sent. For the same reason events are never sent while the state mutex is held.

## API

Protos are in `pb/protos/commands.proto`, `pb/protos/events.proto` and `pkg/lib/pb/model/protos/models.proto`. Regenerate with `make protos`.

```proto
// models.proto
message DeviceStatus {
    string id = 1;              // peer id
    string nickname = 2;
    string model = 3;
    string chip = 4;
    Kind kind = 5;
    string hostname = 6;
    string platform = 7;
    string osVersion = 8;
    string appVersion = 9;
    bool isCurrent = 10;
    bool online = 11;
    bool active = 12;
    bool hidden = 13;
    int64 lastCloudSyncAt = 14; // unix seconds, 0 = unknown
    int64 lastSyncedAt = 15;    // direct, 0 = never equal
    bool syncing = 16;          // online and the last comparison differed
    int64 pendingSince = 17;    // 0 = none; set only in P2P mode

    enum Kind { Unknown = 0; Phone = 1; Tablet = 2; Laptop = 3; Desktop = 4; Server = 5; }
}
```

`DeviceStatus` also holds `enum SyncMode { ModeUnknown = 0; Hosted = 1; P2P = 2; }`, nested so that its value names do not collide with others of the package.

**Times before the release are unknown.** Every time of a row (`lastCloudSyncAt`, `lastSyncedAt`, `pendingSince`) that is earlier than the release of this feature, 2026-12-11 00:00 UTC (`releaseCutoff` in `core/device/status.go`), is returned as 0. Such a time comes from a wrong clock or a broken row, and the panel must not say "synced 20000 days ago". `pendingSince` is also 0 on a row that is not active.

The row of this device has `isCurrent`, `online` and `active` true, `lastCloudSyncAt` from its own value, and `lastSyncedAt`, `syncing` and `pendingSince` empty.

- **`Rpc.Device.List.Response`**: `devices = 2` is marked `[deprecated = true]` and is always empty. Add `repeated model.DeviceStatus statuses = 3` and `model.DeviceStatus.SyncMode syncMode = 4`. A client that sees `ModeUnknown` is talking to an older heart.
- **`Rpc.Device.SetName`**: the request is unchanged. It writes the nickname to the device's document in the account object, and nothing else. The handler maps "no report for this ID" to `BAD_INPUT`; today it maps every error to `UNKNOWN_ERROR` (`core/devices.go:19-22`).
- **`Rpc.Device.SetHidden`**: new.
  - Request: `deviceId`, `hidden`.
  - Errors: `NULL`, `UNKNOWN_ERROR`, `BAD_INPUT` (no report for the ID).
  - Add `DeviceSetHidden` to `pb/protos/service/service.proto`. Device calls are full-scope only, so `core/auth.go` needs no entry.
- `syncing` is sent only in P2P mode.
- **`Event.Device.ListChanged`**: new, `deviceListChanged = 149` in `Event.Message`. Tag 149 is free; 201 to 207 are also in use. The message is empty.
  - It means "call `DeviceList` again". It carries no device data, because events are broadcast to every session, limited ones included (`core/event/event_grpc.go:73`, `core/grpc_events.go:30`), while `DeviceList` is full-scope.
  - Sent on: a connect or disconnect of an own device (and once more about 12 seconds after a connect), a report change, a nickname or hidden change, `pendingSince` or `syncing` changing between set and unset, a device turning active or inactive.
  - Coalesced into at most one event per second. `lastSyncedAt` moving does not send one.
  - Sent to a session when it registers its event stream, from the session hook (`core/grpc_events.go:46-49`, as `core/peerstatus/status.go:141` does), so a client that listed before its stream was up lists again.
  - Clients call `DeviceList` when the panel opens, on resume, on this event, and about once a minute while the panel stays open.
- **`Rpc.Initial.SetParameters.Request`**: add `string deviceModel = 8` and `model.DeviceStatus.Kind deviceKind = 9`, both optional. They go into `initialparams.Params`.

## Possible problems

Ranked by how much each can hurt.

1. **A round with another member's device clears this account's pending changes.**
   - Evidence: `SyncAll` runs for every peer (`treesyncer.go:219`); LAN peers of other members are served in shared spaces (`manager.go:787-807`).
   - Likelihood: certain without a filter, and it would silently hide the warning.
   - Mitigation: the own-device set is the roster (section 4). A test runs a foreign peer's round and asserts that nothing changes.
2. **Own devices get sync turns only while the space has no node connection.** Dependency on the peer manager.
   - Evidence: `devices.go:166-168`. The rule looks at the live node connection of the space, not at the hosted flag.
   - Likelihood: certain for an account with hosted sync off whose spaces still keep a node connection. Devices not on the LAN would never be compared, so their warnings would never clear and they would stay "Never synced directly".
   - Mitigation: none here. Whether own devices get turns is the peer manager's rule, outside this feature.
3. **Renames can diverge between devices until the store field order is fixed.** Dependency on its own ticket.
   - Evidence: `getFieldOrder(val, …)` in `core/block/editor/storestate/modifier.go:41` reads the order from the incoming value, not from the stored document. So every store field is last-arrival-wins. A probe test confirmed it.
   - Likelihood: rare. It needs two devices renaming the same device concurrently, but the difference then stays until the next rename.
   - Mitigation: none here, and no order check of this feature's own.
4. **The KV observer can race a read-key update.** Dependency on its own ticket.
   - Evidence: heart queues the decrypt function and calls it on another goroutine (`space/spacecore/keyvalueobserver/observer.go:85`, `:109`); it reads the storage's read-key map, which a later receipt can extend (`any-sync/…/keyvaluestorage/storage.go:398`, `:459`). The wrapper also reads the salt from the ACL without its lock (`keyvalueservice/service.go:105-128`).
   - Likelihood: low, but a concurrent map access can crash the process. It exists today for the chat read state; this feature adds one more subscriber and a write every 15 minutes.
   - Mitigation: none here. The feature adds no key handling of its own.
5. **The responder records nothing.**
   - Evidence: section 5, "The responder side".
   - Likelihood: a device that disconnects within one round interval after pulling; and always under problem 2.
   - Mitigation: accepted. A per-peer comparison in any-sync is phase 2.
6. **Accepted limits of what a row can claim.** Edits before a device is tracked raise no warning; a stale comparison can clear one; a busy shared space can keep one up; KV-only and ACL-only differences count as equal; a row has no per-space detail.
   - Evidence: section 5, "Accepted limits of tracking".
   - Likelihood: the first is certain for a newly added or returning device; the second is rare; the third is likely in an active shared chat.
   - Mitigation: accepted for v1.
7. **Heart-written changes raise the warning without a user edit.**
   - Evidence: `HeadsChange` fires for every local `AddContent` (`synctree.go:210`): object-init and layout migrations on open, the inbox offset, space views.
   - Likelihood: not measured. Expect a few per session and more on the first run after an update, bounded by the objects opened.
   - Mitigation: the Tech Space is excluded and the wording is soft. A filter for user changes is phase 2.
8. **Cost on the edit path.**
   - Evidence: `HeadsChange` runs per change under the tree lock; `SyncAll` runs in the head-sync round.
   - Likelihood: certain to slow typing and head sync if work happened there.
   - Mitigation: both calls only touch maps under a leaf mutex (section 5). The caps bound memory and document size.
9. **Pending state is lost or wrongly kept.**
   - Evidence: iOS can freeze the process right after the background call returns (`durability.go:74-86`); a write can fail.
   - Likelihood: likely on mobile without the rules of section 5.
   - Mitigation: marks cleared when copied and set again on failure, and the bounded background flush. What remains: a hard kill can lose up to 10 seconds of new entries.
10. **Report rows of dead installs accumulate.**
    - Evidence: one row per install, never removed. A developer account would reach hundreds.
    - Likelihood: certain, slow. Small in bytes, but every device reads all rows.
    - Mitigation in v1: the inactive group and hide.
    - Later: any-sync's `DeletePrefix` (`any-sync/…/keyvaluestorage/storage.go:147-160`) matches the row key, not the writer (`innerstorage/keyvaluestorage.go:391`), and heart hashes keys, so it can only clear every row at once. Removing one device's row needs a new primitive.
11. **Writer clocks.**
    - Evidence: `lastCloudSyncAt` and the row timestamp are the writer's clock. A row once written far in the future also blocks that device's later rows until real time passes it (`storage.go:245-247`).
    - Likelihood: rare.
    - Mitigation: the effective time of section 1. A clock that is behind cannot be corrected.
12. **The Tech Space or the account object is not ready.**
    - Evidence: a cold device has no Tech Space yet, and KV `Set` needs the ACL read key. A write on an empty account root creates a parallel branch (`techspace.go:292-300`).
    - Likelihood: certain on every cold start.
    - Mitigation: the loop waits and retries; setters use the readiness predicate (section 3); the wrapper returns an error for a missing read key.
13. **Platform builds.**
    - Evidence: `cpu.Info` uses IOKit on Apple silicon, which the iOS sandbox restricts (`core/debug/debugsnapshot/debugsnapshot.go:257-262`). `host.Info` runs `sw_vers` (`gopsutil/v4/host/host_darwin.go:101`).
    - Likelihood: certain to fail or slow the start on mobile if called there.
    - Mitigation: the build constraints of section 2, one call in a worker, `ioreg` under a timeout.
14. **Report writes in hosted mode.**
    - Evidence: a device that is always on rewrites its row every 15 minutes, 96 times a day. Each write changes the Tech Space KV hash, so sibling devices fetch it.
    - Likelihood: certain, small.
    - Mitigation: the interval is one constant.
15. **Mixed versions during the rollout.**
    - Evidence: a device on an older version writes no report, so it is not listed and gets no warning until it updates. The costs of retiring the old list are in that section.
    - Likelihood: certain during the rollout.
    - Mitigation: accepted. No client showed the old list.

16. **A report row that is gone stays in the roster.** Accepted, deferred to phase 2.
    - Evidence: the periodic read only merges (`core/device/report.go`, `readReports`). After an owner's `DeletePrefix`, a device already known stays listed, keeps its warnings and passes the rename check; and this device, which remembers its own row as stored, can wait up to 24 hours to write it again. A row that cannot be decrypted is skipped by the wrapper as if it were absent, so the first write can replace an unreadable own row, and with it a cloud time that was only there.
    - Likelihood: nothing deletes report rows today, so the first two need a client that does not exist yet. The third needs an own row that this device cannot decrypt and a lost `self` document at once.
    - Mitigation: none now. Telling absent from unreadable, and reconciling a complete read against the roster, belong with the deletion of a device's row on logout.
17. **Device calls wait while an account start holds the application lock.** Accepted.
    - Evidence: `AccountSelect` holds the lock while it starts the account, which on a device restoring offline can take long (`core/application/account_select.go:72`); every RPC looks its service up under that lock (`core/core.go:90`). The 5-second bound of the setters starts after it.
    - Likelihood: certain during such a start, for every RPC of heart, not for these three in particular.
    - Mitigation: none here. It is the application layer's to give RPCs a "starting" answer.
18. **The setters' deadline does not cover the wait for the account object's lock.**
    - Evidence: `DoAccountObject` takes the lock with no way to give up (`space/techspace/techspace.go:618`).
    - Likelihood: low; the lock is held briefly.
    - Mitigation: none without changing the tech space. After the lock is taken the deadline is checked again, so a change is not written for a caller that gave up.
19. **Two devices that restore the account at the same time can leave one of them without a space's content.** Found by the three-device scenario; not a fault of the device list, which reports it truthfully. Filed as GO-7644 (a deadlock between the two loads; the fix needs heart and any-sync).
    - Evidence: with the phone and the tablet restoring together on the test LAN, in about half of the runs one of them compared the content space with the laptop every 20 seconds and was told of the same 143 missing trees each time, for 80 seconds and until the step timed out. Its log has the head sync lines (`"newIds":143`) and not one tree request or tree error. Its first comparison of that space was with the other restoring device, which had none of the content either. With the two restoring one after the other, six runs of six passed.
    - Likelihood: unknown outside the test. It needs two devices of the account restoring at once with no node.
    - Effect here: the row of the laptop on that device stays **Syncing** with no "Last synced", which is correct.
    - Mitigation: none here. The scenario restores one device at a time.

20. **The device service closes before the tree layer.** Accepted.
    - Evidence: it is registered after the space, block and space-core services (`core/anytype/bootstrap.go:386`; `:309`, `:341`, `:359`), and any-sync closes in reverse order. A local change committed between its `Close` and theirs is dropped by the closed hook, so the restart has the change without its warning.
    - Likelihood: low; it needs a local change during the seconds of an account stop.
    - Mitigation: none now. Moving the registration is not a one-line change: the Tech Space ID is known only after the space service's `Init`, and the loop would run while the Tech Space closes.
21. **Further accepted limits.** One line each; none is fixed in v1.
    - After a restart, a report older than the saved version can fill the empty payload and then block the saved version itself; the row shows old metadata or cloud time until the device's next report.
    - A device whose connection event came before its old report was admitted, and whose connection reached the pool after the admission lookup, is listed online but gets no pending changes until its next comparison.
    - A dirty batch that takes longer than 10 seconds to write is rolled back and retried whole by every periodic flush, and by the last one.
    - The deleted-space check queries the index on the index's own context, so a query waiting for a reader slot can hold `Close` until it returns.
    - A close event handled late can clear **Syncing** that a replacement connection has just recorded; the next comparison sets it again.
    - A hide or rename followed at once by an account stop can miss the saved copy, so the first list of the next run shows the old setting until the account object is read.
    - A capped pending set still makes a differing comparison copy its tree IDs.
    - On Linux, detection can run `lsb_release` through gopsutil, with its own 3-second timeout, while `Close` waits for the loop.
22. **A flush or a setter can outlast its deadline once it commits.** Accepted, the same class as problem 18.
    - Evidence: an any-store commit takes no context, so the 2-second background flush can overrun by one commit. `PushStoreChange` calls the account object's `onUpdate` synchronously, which reads the profile under the object's own context, so a setter can be held past 5 seconds after its change is committed when the database's reader slots are exhausted.
    - Likelihood: low.
    - Mitigation: none here.

## Phase 2

- "Last seen" from the relay account record (`net/accountp2p/accountlayer.go`).
- The warning in hosted mode.
- Leaving heart-written changes out of the warning.
- A per-peer comparison in any-sync, for the responder side.
- Removing a device's own report on logout, and clearing dead rows. Both need a new primitive in any-sync: a single-writer delete or a signed tombstone. With it: reconciling the roster against a complete read (problem 16).

## Dropped

- From the first draft: the pub/sub probe with signed challenges, the report revision counter, `lastActiveAt`, the relay contact time, "Nearby now" versus "Connected over LAN", the relay KV, the "I have changes" announcement.
- From the later drafts: the **Older version** row; the battery check through gopsutil; `host.Info`; the claim that store fields merge in tree order; the separate `devices` collection with its replay on upgrade; a devices-only order check; writing renames to the old devices Object; the per-row `DeviceStatusUpdate` event; "last synced" as the time of any completed round; pruning by `AllSpaceIds` at start; the oldest-across-spaces rule with per-space times; the input queue with its single worker; save generations; online kept by a reconciling worker; waiting for the roster in `DeviceList`.

## Acceptance cases

1. A fresh account with two new devices lists both, by model, with no device document in the account object.
2. A one-device account in P2P mode edits an object. Its own row shows no warning and no sync status.
3. A laptop renames an offline phone to `Sam's "work" phone`. A third device shows the name. When the phone comes back, its peer ID and model are unchanged.
4. A device upgrades from an older version. It shows the nicknames set while it ran the old version. It no longer writes to the devices Object, and that Object still loads.
5. P2P mode, laptop and phone on one LAN. An edit on the laptop sets `pendingSince` on the phone's row. While the two differ the row is `syncing`. A comparison that finds them equal clears both and sets `lastSyncedAt`.
6. A restoring phone compares only its Tech Space with the laptop, equal, and disconnects. The laptop's row for it has no `lastSyncedAt`. A comparison of a content space that differs does not set one either.
7. P2P mode. The laptop edits while the phone is offline. The phone syncs with a tablet that has the edit. The laptop still reports `pendingSince` for the phone, and the tablet's relayed report of the phone does not change the phone's sync status on the laptop.
8. The laptop restarts with changes pending for the phone, into a different space than the one edited. `pendingSince` is the same after the restart. The same holds after: edit, background, process kill, start.
9. Shared space, P2P mode. A round with another member's device on the LAN changes nothing in any row.
10. Hosted mode. The phone's report arrives through the node and the laptop shows its `lastCloudSyncAt`. The phone restarts offline and rewrites its report; the value stays.
11. A device with no evidence for 90 days turns inactive: within a minute an event arrives, and `DeviceList` reports it inactive. Hiding it is seen on every device, except on the hidden device itself.
12. A session with a limited token listens to events while devices change. It receives only the empty event.
13. With analytics off, all cases still pass.

## Implementation

Each step compiles and is covered by `go test` for the packages it names.

1. **KV wrapper: writer, bad rows, key check, nil key.**
   - Packages: `space/clientspace/keyvalueservice`.
   - Tests: `Get` and an observer receive `PeerId` and `Identity`; a row that fails to decrypt is skipped and the others returned; a row whose inner key is not the requested one is dropped. The nil-key guard has no test: it needs a real ACL.
2. **Protos and client parameters.** All proto changes land here, so later steps only use them.
   - Packages: `pb/protos` (commands, events, service), `pkg/lib/pb/model/protos`, generated code and docs (`make protos`), `pkg/lib/initialparams`, `core/metrics.go`, `core/devices.go`.
   - Tests: `initialparams` keeps the new fields.
3. **Detection.**
   - Packages: new `core/device/deviceinfo`.
   - Tests: table tests for the pure parts (parsing `ioreg` output, kind from model, placeholder strings, Windows server families, client values win). Builds for `GOOS=ios`, `GOOS=android`, `-tags gomobile`, Windows and Linux are checked with `go vet` or `go build` of the package.
4. **Device documents in the account object.**
   - Packages: `core/block/editor/accountobject`, `space/techspace` (interface, the extracted readiness predicate, mock via the repo's mockery config).
   - Tests: no device document on a new account; names with quotes and backslashes round-trip; an empty name clears the nickname; hidden set and cleared; device documents leave the account document alone; a setter calls the observer, and not after `Close`. The refusal of a bare root is tested in the device service, which makes the check; the predicate itself is covered by the existing tests of `openAccountObject`.
5. **Hooks.**
   - Packages: `core/syncstatus/objectsyncstatus` (`TreeChanged`), `core/block/object/treesyncer` (`RoundDone`).
   - Tests: each call is forwarded with its arguments; no tracker registered still works.
6. **The device service: report, sync state, composer, API, retiring the old list.** The old methods are removed together with their callers.
   - Packages: `core/device` (rewritten `service.go`; new `report.go`, `syncstate.go`, `status.go`; `store.go` removed), `core/devices.go`, `core/block/editor` (`devicesobject.go`, `factory.go`), mocks, `core/anytype/bootstrap.go` only if the registration order must change.
   - Tests, with fakes for the KV service, the account object access, the pool and the event sender:
     - report: first write; no write when nothing changed; the 15-minute and 24-hour rules; the first cloud time is written at once; a missing own row is rewritten; rows of another identity and broken JSON are dropped; the higher raw timestamp wins; a future-dated row keeps its first effective time across a restart; the stored cloud time survives a restart;
     - sync state: a foreign peer's round changes nothing; this device is never tracked; an own device's round clears all but `existing` and keeps the first-change time; `lastSyncedAt` moves only on an equal round of a content space; the Tech Space adds no pending tree; no pending tree in hosted mode; inactive devices are not tracked; both caps turn into the flag and an empty round clears it; state survives a restart, including an edit made before the reports are read; documents of another local peer ID are dropped; a failed write is retried; a deleted space loses its sets;
     - composer, as table tests with a `want` value: this device's row before any report, never hidden; field sources; the 90-day rule; a relayed report makes a device active and gives it no sync status; no `pendingSince` in hosted mode; online from the pool; `syncing`;
     - events: empty, coalesced, sent on the listed triggers and to a new session; none sent with the mutex held (a sender that calls `DeviceList` inline);
     - API: the service returns its unknown-device error for an unknown ID and its not-ready error before the first read. The RPC handlers that map them, and that leave `devices` empty, have no test of their own;
     - lifecycle: `Close` on a service that was never initialised or never run; late callbacks after `Close` change nothing; the background state flushes before the call returns.
   - The package's tests run with `-race`.
   - `core/block/editor` and `core/block/editor/state` tests still pass, which covers that `DeviceAdd` and `DeviceUpdate` still apply.
7. **Real account, one device.** `tests/integration/devicelist_test.go` starts a real local-only account: this device is listed, its report is written to the real Tech Space, a change is pending for nobody, a nickname with quotes goes through the real account Object, the device stays unhidden for itself, an unknown ID is refused.
8. **Scenario test with three devices.** `TestAccountP2PDeviceList` in `tests/accountp2p/devicelist_test.go` (tag `integration`): a laptop, a phone and a tablet as three heart processes on the test LAN, no node reachable, `ANYTYPE_HOSTED_SYNC=0`, every assertion through `DeviceList`.
   - Each lists the others from their reports, with a direct sync time.
   - The phone stops; the laptop edits: `pendingSince` is set for the phone, and cleared for the tablet by an equal comparison.
   - The laptop names the phone; the tablet and, later, the phone show the name.
   - The laptop stops; the phone starts and gets the edit from the tablet. The laptop starts alone: its `pendingSince` for the phone and its sync times with both are what they were. Nothing reached it through a third device, and the state survived the restart.
   - The phone starts: an equal comparison clears the warning and moves the sync time.
   - Not covered: a process kill, the background flush on a real mobile OS, iroh as the only transport (the devices are on the test LAN; iroh is up beside it), hosted mode against a real node.

## Decisions taken

1. Nicknames and the hidden flag are documents in the existing `account` collection. No new collection, no replay.
2. No "Older version" row. A device is listed once it writes a report.
3. Tech Space changes are left out of the warning.
4. The old devices list is retired, not written alongside.
5. The report carries the hostname as the fallback name.
6. The 90-day window, the 15-minute report interval and the 2000-tree cap are accepted.
7. The debug variable is `ANYTYPE_HOSTED_SYNC=0`.
8. "Last synced" comes only from comparisons that found nothing differing and nothing missing; "Syncing" while connected and different. It is the latest equal comparison in any content space, for devices and for the cloud. The Tech Space is excluded. No per-space times.
9. A stale comparison clearing an edit is accepted, as for the node status.
10. A comparison back after an inbound round only if a cheap per-peer one exists. It does not, so the gap is accepted.
11. A content-free "device list changed" event replaces the per-row update.
12. A relayed report can make a device active; "active" never changes the displayed sync status.
13. Untracked early edits and warnings held up by a busy shared space are accepted for v1.
14. The mode field has an explicit unknown value; clients show a peer-ID suffix for devices with the same name.
15. The three-device scenario is part of this work; no fallback for a missing client version; a report row that is gone staying in the roster, and device calls waiting behind an account start, are accepted and recorded as problems 16 and 17.
16. No input queue: maps under one leaf mutex, the persisted device set for early edits, snapshot-and-write flushes.
17. The list is pulled: `DeviceList` computes Online when called and never waits; changes only send the empty event.
18. A one-minute tick re-reads the reports and re-checks the active window.
19. KV-only and ACL-only differences counting as equal, and no per-space detail, are accepted limits.
20. Fixed: the partial scan, the background flush's budget, the store that cannot be opened, `differing` in hosted mode, the warning on inactive rows, and times before the release. The remaining edge cases are accepted as problems 20 to 22.

Open dependencies outside this feature: problems 2, 3 and 4.

## Open points

- **The signal for "space left or deleted"** is the space view's account status (deleted or removing) or remote status (deleted), read from the Tech Space index on the tick.
- **The overall budget of 20,000 pending trees** and the 2-second background flush bound are this design's numbers.
