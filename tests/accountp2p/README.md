# Account-device P2P acceptance tests

Each device is a separate Heart process with its own repository: the test binary runs itself again with a role. The relay and the pkarr store run in the parent process, on loopback, with a test certificate. The devices use the public middleware API for everything a client does, and read the layer's state (connected devices, peer store, head-sync counters) from the app's components.

These scenarios cover PR A: transport, discovery, warm sync and file reads over iroh. Cold restore of an account from a device is PR B and has no scenario here yet.

| Test | Needs the node fixture | What it checks |
| --- | --- | --- |
| `TestAccountP2PWarmSync` | no | No node is reachable at any time. The second device gets the account over the LAN, as on develop. Both then leave the LAN, and the rest goes over iroh: head sync in both directions, the read of a file that is not backed up, the P2P status (`irohPeerIds`), the head-sync counters and the runtime toggle off and on. |
| `TestAccountP2PForeignAccount` | no | Two accounts on one network dial each other's ticket. Both dials are refused and no device is recorded. |
| `TestAccountP2PNodeFirst` | yes | The routing priority through the real routing code. While the node is up, the devices are connected over iroh and take no part: no head-sync round with a device is counted on either side, and a backed-up file is not read from a device. After the node stops, head sync and the read of a file that is not backed up go through the device. |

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
- Auto-download of files that are not backed up: unit tests in `core/files/filedownloader`.
- Forced relay traffic. The devices are on one host, so iroh may find a direct path.
