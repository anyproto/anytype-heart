# Account-device P2P acceptance tests

The integration package starts a separate Heart process and repository for each device. Discovery and relay traffic stays on loopback. The cold receiver uses the public wallet and account APIs. The tests check the recovered SpaceView, open a replicated Object, decrypt the attachment and verify the bytes in both directions. The file test also cancels a public download after the donor has accepted the block request. The empty-device test connects two recovering clients before their full sibling comes online. The restart test terminates a receiver when its public account-fetch event fires, starts it again with the same repository and verifies the recovered Object and attachment. The LAN recovery test joins a Space owned by a different account and decrypts the attachment while the donor has global P2P disabled.

## Running the tests

Use the Go version from the repository and populate the native libraries under `deps/libs` for the host, as in the normal desktop build.

Heart uses the released `github.com/anyproto/any-sync v0.13.9`. Its standard Object reader handles sync from the selected peer. Recovery from an interrupted or incomplete Object stream by switching sources is a separate issue.

The go-iroh revision `43aa82919d10` restricts WebSocket redirects to the configured relay origin. It is an independent change on top of `v0.3.0`. Until it is available from the upstream module path, obtain that revision from the review bundle or module proxy. In the review worktree the prepared module proxy is under `deps/account-device-dependencies/proxy`. Run from the Heart checkout:

```sh
export GOPROXY="file://$PWD/deps/account-device-dependencies/proxy,$(go env GOPROXY)"
go test -tags integration -count=1 -timeout 25m -v ./tests/accountp2p
go test -tags integration -count=5 -timeout 45m -v -run '^TestAccountP2PSourcePriority$' ./tests/accountp2p
```

The joined-Space, live-node convergence and source-order tests need the following executables. The other scenarios use unreachable node addresses. Missing fixture executables are reported as skipped cases.

| Environment variable | Fixture |
| --- | --- |
| `ACCOUNT_P2P_NODE_BINARY` | An any-sync-standalone binary whose TCP and UDP listeners bind to loopback. The validation run used standalone commit `ba52b3cc65ab4a46cd940cf3cc240da590ee6872` with its two listen-address helpers in `internal/settings/settings.go` bound to `127.0.0.1`. Build `./cmd/anysync` in its own checkout. |
| `ACCOUNT_P2P_MONGO_BIN` | Directory containing MongoDB 5 `mongod` and `mongo`. The test initializes a disposable single-member replica set. |
| `ACCOUNT_P2P_REDIS_ROOT` | Redis Stack installation containing `bin/redis-server` and `lib/redisbloom.so`. The validation run used Redis Stack 7.4.0-v7. |

## Comparing routes

The comparison tests all six permutations of a configured node, a LAN connection and an authenticated iroh connection. The LAN and iroh routes reach the same donor. On macOS, one run allows iroh to choose a path and a second run blocks outbound UDP in the child processes to force relay traffic. The automatic-path run executes on every platform. Hosts without outbound UDP isolation skip the forced-relay subtest. Each test invocation records three samples for each order, workload and condition. Five invocations give 15 samples per cell.

The cold Space workload times the SpacePull response and checks the requested header. The Object workload replays the remote change stream into an empty store and validates its heads against the receiver’s Space ACL. The file workload verifies each distinct CID, reconstructs the file in an empty block store and compares the decrypted payload with the source bytes. The separately timed public recovery flows also exercise Space initialization and the ObjectOpen and FileDownload APIs.

The missing-source scenarios ask the real selected server for an absent ID or CID. The partial-file case requests an absent final CID after transferring the preceding payload. The stalled-node case suspends the local standalone process after its DRPC connection is established and resumes it after the attempt times out. Test-only candidate orders are independent of the client routing policy.

The test output records path mode, workload, condition, candidate order, successes, serving route, median and tail milliseconds, bytes in the completed response, total source attempts and the three individual microsecond samples. These are localhost measurements. WAN latency, relay geography, mobile radio transitions and device power use require separate measurements.

The initial review candidate at Heart `5b2e7ff98` completed all 3,780 trials across five independent invocations. The table shows median / 95th-percentile milliseconds with all sources available. The first candidate served all fifteen requests in each cell. The three orders shown are node/LAN/iroh, LAN/iroh/node and iroh/node/LAN. With fifteen samples, the nearest-rank 95th percentile equals the slowest sample. [Full results for all 252 comparisons](source-order-results.csv)

| iroh path | Read | Node first | LAN first | iroh first |
| --- | --- | ---: | ---: | ---: |
| Direct | Space | 1.65 / 9.87 | 1.43 / 31.09 | 0.97 / 10.77 |
| Direct | Object | 13.49 / 129.20 | 13.05 / 53.42 | 12.37 / 68.35 |
| Direct | File | 17.33 / 118.65 | 10.92 / 31.41 | 19.67 / 41.33 |
| Relay only | Space | 1.06 / 3.38 | 1.07 / 20.52 | 1.14 / 16.80 |
| Relay only | Object | 18.39 / 214.71 | 13.38 / 171.24 | 12.16 / 209.68 |
| Relay only | File | 13.90 / 53.81 | 9.09 / 21.35 | 20.37 / 91.70 |
