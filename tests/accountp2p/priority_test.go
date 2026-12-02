//go:build integration

package accountp2p_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonfile/fileblockstore"
	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/commonfile/fileservice"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/anytype-heart/core"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files"
	"github.com/anyproto/anytype-heart/core/files/fileobject"
	"github.com/anyproto/anytype-heart/core/files/filestorage"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"
	"storj.io/drpc"
)

// measureSources uses the actual three connections and re-reads the same
// remote payload each time. This bypasses Heart's local Object and file
// caches so a successful trial cannot prime the next route.
func measureSources(t *testing.T, ctx context.Context, mw *core.Middleware, seed seed, dir string, relayOnly bool) {
	t.Helper()
	a := mw.GetApp()
	nodes := app.MustComponent[peerstore.PeerStore](a)
	global := app.MustComponent[*peerstore.AccountRoutes](a)
	peers := app.MustComponent[pool.Pool](a)
	sources := map[string]peer.Peer{}
	require.Eventually(t, func() bool {
		call, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		if g, _ := global.Peers(seed.Space, false); len(g) > 0 {
			sources["iroh"] = g[0]
		}
		if locals := nodes.LocalPeerIds(seed.Space); len(locals) > 0 {
			if p, e := peers.GetOneOf(call, locals); e == nil {
				sources["lan"] = p
			}
		}
		if p, e := peers.GetOneOf(call, nodes.ResponsibleNodeIds(seed.Space)); e == nil {
			sources["node"] = p
		}
		return len(sources) == 3
	}, 30*time.Second, 100*time.Millisecond)
	require.Equal(t, sources["lan"].Id(), sources["iroh"].Id())
	require.NotSame(t, sources["lan"], sources["iroh"])
	full, err := app.MustComponent[fileobject.Service](a).GetFileIdFromObject(seed.File)
	require.NoError(t, err, "resolve file Object root")
	root, err := cid.Parse(string(full.FileId))
	require.NoError(t, err, "parse file Object root")
	dag := fileservice.NewFileHandler(app.MustComponent[filestorage.FileStorage](a)).DAGService()
	queue := []cid.Cid{root}
	seen := make(map[cid.Cid]bool)
	var cids []cid.Cid
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		if seen[k] {
			continue
		}
		seen[k] = true
		cids = append(cids, k)
		n, e := dag.Get(fileblockstore.CtxWithSpaceId(ctx, seed.Space), k)
		require.NoError(t, e, "enumerate file DAG: %v", e)
		for _, l := range n.Links() {
			queue = append(queue, l.Cid)
		}
	}
	objects := app.MustComponent[objectstore.ObjectStore](a)
	keys, err := objects.GetFileKeys(full.FileId)
	require.NoError(t, err)
	sp, err := app.MustComponent[space.Service](a).Get(ctx, seed.Space)
	require.NoError(t, err)
	missing, _ := cid.Prefix{Version: 1, Codec: cid.Raw, MhType: 0x12, MhLength: -1}.Sum([]byte("absent from every route"))
	read := func(call context.Context, route, work, condition string) (int, error) {
		p := sources[route]
		size := 0
		err := p.DoDrpc(call, func(c drpc.Conn) error {
			if condition == "stall" {
				resume := pauseFixtureNode(t, dir)
				defer resume()
			}
			space, id := seed.Space, seed.File
			if condition == "missing" {
				if work == "space" {
					space = missing.String()
				}
				id = missing.String()
			}
			switch work {
			case "space":
				r, e := spacesyncproto.NewDRPCSpaceSyncClient(c).SpacePull(call, &spacesyncproto.SpacePullRequest{Id: space})
				if e != nil {
					return e
				}
				if r.GetPayload().GetSpaceHeader().GetId() != seed.Space {
					return fmt.Errorf("incorrect Space")
				}
				size = r.SizeVT()
			case "object":
				req, e := synctree.NewRequest(p.Id(), space, id, nil, nil, nil).Proto()
				if e != nil {
					return e
				}
				stream, e := spacesyncproto.NewDRPCSpaceSyncClient(c).ObjectSyncRequestStream(call, req.(*spacesyncproto.ObjectSyncMessage))
				if e != nil {
					return e
				}
				defer stream.Close()
				payload := treestorage.TreeStorageCreatePayload{}
				for {
					msg, e := stream.Recv()
					if e == io.EOF {
						break
					}
					if e != nil {
						return e
					}
					var frame response.Response
					if e = frame.SetProtoMessage(msg); e != nil {
						return e
					}
					if frame.SpaceId != space || frame.ObjectId != id {
						return fmt.Errorf("incorrect Object response")
					}
					if payload.RootRawChange == nil {
						payload.RootRawChange = frame.Root
					}
					payload.Changes = append(payload.Changes, frame.Changes...)
					payload.Heads = frame.Heads
					size += len(msg.Payload)
				}
				if payload.RootRawChange.GetId() != id || len(payload.Heads) == 0 {
					return fmt.Errorf("missing Object")
				}
				// Install each trial in a new store with this account's real ACL.
				dir, e := os.MkdirTemp(dir, "object-read-")
				if e != nil {
					return e
				}
				defer os.RemoveAll(dir)
				db, e := anystore.Open(call, filepath.Join(dir, "tree.db"), nil)
				if e != nil {
					return e
				}
				defer db.Close()
				_, e = objecttree.ValidateRawTreeDefault(payload, objecttree.NewTemporaryTreeStorage(db), sp.CommonSpace().Acl())
				return e
			case "file":
				client := fileproto.NewDRPCFileClient(c)
				local := filestorage.NewInMemory()
				for i, k := range cids {
					if condition == "missing" || condition == "partial" && i == len(cids)-1 {
						k = missing
					}
					r, e := client.BlockGet(call, &fileproto.BlockGetRequest{SpaceId: space, Cid: k.Bytes()})
					if e != nil {
						return e
					}
					hash, e := k.Prefix().Sum(r.Data)
					if e != nil || !hash.Equals(k) {
						return fmt.Errorf("incorrect block")
					}
					b, e := blocks.NewBlockWithCid(r.Data, k)
					if e != nil {
						return e
					}
					if e = local.Add(call, []blocks.Block{b}); e != nil {
						return e
					}
					size += len(r.Data)
				}
				return checkFileFromSource(call, local, objects, full, keys)
			}
			return nil
		})
		return size, err
	}
	// The file backup arrives asynchronously; all healthy route comparisons
	// start only after the actual configured node can return every file CID.
	require.Eventually(t, func() bool {
		call, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := read(call, "node", "file", "")
		return err == nil
	}, 45*time.Second, 250*time.Millisecond)
	var out strings.Builder
	fmt.Fprintln(&out, "route_mode workload scenario order successes/reps serving median_ms p95_ms bytes attempts samples_us")
	for _, work := range []string{"space", "object", "file"} {
		for _, scenario := range []string{"ready", "node-only", "lan-only", "iroh-only", "node-missing", "node-stall", "partial-device"} {
			for _, order := range [][]string{{"node", "lan", "iroh"}, {"node", "iroh", "lan"}, {"lan", "iroh", "node"}, {"lan", "node", "iroh"}, {"iroh", "node", "lan"}, {"iroh", "lan", "node"}} {
				var times []time.Duration
				var bytes, total int
				var served string
				for range 3 {
					start := time.Now()
					ok := false
					for _, route := range order {
						cond := ""
						switch {
						case strings.HasSuffix(scenario, "-only") && route != strings.TrimSuffix(scenario, "-only"):
							cond = "missing"
						case scenario == "node-missing" && route == "node":
							cond = "missing"
						case scenario == "node-stall" && route == "node":
							cond = "stall"
						case scenario == "partial-device" && route == "iroh":
							if work == "file" {
								cond = "partial"
							} else {
								cond = "missing"
							}
						}
						budget := 2 * time.Second
						if cond == "stall" {
							budget = 100 * time.Millisecond
						}
						call, cancel := context.WithTimeout(ctx, budget)
						n, e := read(call, route, work, cond)
						cancel()
						total++
						if e == nil {
							bytes = n
							served = route
							ok = true
							break
						}
					}
					require.True(t, ok, "%s/%s/%v", work, scenario, order)
					times = append(times, time.Since(start))
				}
				slices.Sort(times)
				fmt.Fprintf(&out, "%v %s %s %s %d/3 %s %.2f %.2f %d %d %d,%d,%d\n", relayOnly, work, scenario, strings.Join(order, "/"), len(times), served, float64(times[1])/1e6, float64(times[2])/1e6, bytes, total, times[0].Microseconds(), times[1].Microseconds(), times[2].Microseconds())
			}
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "routing.tsv"), []byte(out.String()), 0600))
}

// Feed only the bytes obtained on this route through Heart's normal file
// metadata, key and decryption path. Every trial starts with an empty store.
func checkFileFromSource(ctx context.Context, local filestorage.FileStorage, objects objectstore.ObjectStore, id domain.FullFileId, keys map[string]string) error {
	common := fileservice.New()
	f := files.New()
	a := new(app.App).Register(local).Register(common).Register(objects)
	if err := common.Init(a); err != nil {
		return err
	}
	if err := f.Init(a); err != nil {
		return err
	}
	variants, err := f.GetFileVariants(ctx, id, keys)
	if err != nil {
		return err
	}
	file, err := files.NewFile(f, id, variants)
	if err != nil {
		return err
	}
	reader, err := file.Reader(ctx)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, attachment) {
		return fmt.Errorf("decrypted attachment differs")
	}
	return nil
}
