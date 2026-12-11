# Account-device P2P acceptance tests

Each device is a separate Heart process with its own repository: the test binary runs itself again with a role. The relay and the pkarr store run in the parent process, on loopback, with a test certificate. The devices use the public middleware API for everything a client does, and read the layer's state (connected devices, peer store, head-sync counters) from the app's components.

These scenarios cover PR A: transport, discovery, warm sync and file reads over iroh. Cold restore of an account from a device is PR B and has no scenario here yet.

| Test | Needs the node fixture | What it checks |
| --- | --- | --- |
| `TestAccountP2PWarmSync` | no | No node is reachable at any time. The second device gets the account from the first, and ends up with it as a LAN peer and no iroh connection next to the LAN one (which transport delivered the account is logged, not asserted: the device also dials out over iroh). Both then leave the LAN, and the rest goes over iroh: head sync in both directions, the read of a file that is not backed up, the P2P status (`irohPeerIds`), the head-sync counters and the runtime toggle off and on. |
| `TestAccountP2PForeignAccount` | no | Two accounts on one network dial each other's ticket. Both dials are refused and no device is recorded. |
| `TestAccountP2PNodeFirst` | yes | The routing priority through the real routing code. While the node is up, the devices are connected over iroh and take no part: no head-sync round with a device is counted on either side, and a backed-up file is not read from a device. After the node stops, head sync and the read of a file that is not backed up go through the device. |

The scenarios also read the P2P statistics of the devices (`net/p2pstats`), as they are counted and before anything is rounded: `TestAccountP2PWarmSync` stages the handover in both directions on the second device (iroh, then the LAN replaces it: one takeover; then that LAN connection closes and iroh comes back: one timed handover), `TestAccountP2PForeignAccount` checks the verdict of the handshake filter on the device that was dialed, and `TestAccountP2PNodeFirst` checks the session outcome of a start without a LAN, and the routes and block reads with the node up and gone, with the statistics clock in the test's hand. The devices count without analytics consent and send nothing (`p2pstats.CollectForIntegration`).

## Running

Use the Go version of the repository and the native libraries under `deps/libs`, as for a desktop build. From the Heart checkout:

```sh
go vet -tags integration ./tests/accountp2p
go test -tags integration -count=1 -timeout 25m -v ./tests/accountp2p
```

`TestAccountP2PNodeFirst` is skipped unless these are set:

| Environment variable | Fixture |
| --- | --- |
| `ACCOUNT_P2P_NODE_BINARY` | An any-sync-standalone binary whose TCP and UDP listeners bind to loopback. Build `./cmd/anysync` in its own checkout. |
| `ACCOUNT_P2P_MONGO_BIN` | Directory containing MongoDB 5 `mongod` and `mongo`. The test initializes a disposable single-member replica set. |
| `ACCOUNT_P2P_REDIS_ROOT` | Redis Stack installation containing `bin/redis-server` and `lib/redisbloom.so`. |

A failing device reports the stage it was in and the telling lines of its log; the full logs are `<role>.log` in the test's temporary directory.

## Not covered here

- The mobile foreground rule and the endpoint lifecycle: unit tests in `net/accountp2p`.
- The tie-break, the dial backoff and the admission budget: unit tests in `net/accountp2p`.
- The LAN and iroh handover in the other direction (a device over iroh that shows up on the LAN): unit tests in `space/spacecore`.
- Head updates on leases (the ask, its expiry, the push): unit tests in `space/spacecore/peermanager` and `space/spacecore`.
- Files that are not backed up are read on demand only; PR A has no background download for them.
- Forced relay traffic. The devices are on one host, so iroh may find a direct path.
