package filesync

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/consensus/consensusproto/consensuserr"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/filestorage/rpcstore"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/pb"
)

const (
	callCheckAvailability = "CheckAvailability"
	callBindCids          = "BindCids"
	callAddToFileMany     = "AddToFileMany"
	callAddToFile         = "AddToFile"
	callDeleteFiles       = "DeleteFiles"

	gateWait = 10 * time.Second
	// gateQuiet is how long a test watches for something that must not happen
	gateQuiet = 300 * time.Millisecond
	// loops is the number of loops that wait at the gate: ten uploaders and the
	// retrier of files with missing blocks
	loops = 11
)

// recordingStore counts the calls to the file node, per call and per space, and can
// answer one itself. It is the in-memory store otherwise.
type recordingStore struct {
	rpcstore.RpcStore

	mu      sync.Mutex
	calls   map[string]int
	inSpace map[string]int
	// onCall runs before a counted call reaches the store. When it reports answered,
	// its error (or nil) is the answer and the store is not called.
	onCall func(call, spaceId string) (answered bool, err error)
}

func (r *recordingStore) record(call, spaceId string) (answered bool, err error) {
	r.mu.Lock()
	r.calls[call]++
	r.inSpace[spaceId]++
	onCall := r.onCall
	r.mu.Unlock()
	if onCall == nil {
		return false, nil
	}
	return onCall(call, spaceId)
}

func (r *recordingStore) answer(onCall func(call, spaceId string) (answered bool, err error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onCall = onCall
}

func (r *recordingStore) count(call string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[call]
}

func (r *recordingStore) countInSpace(spaceId string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inSpace[spaceId]
}

// writes is the number of calls that need a write grant.
func (r *recordingStore) writes() int {
	return r.count(callBindCids) + r.count(callAddToFile) + r.count(callAddToFileMany)
}

func (r *recordingStore) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var total int
	for _, n := range r.calls {
		total += n
	}
	return total
}

func (r *recordingStore) CheckAvailability(ctx context.Context, spaceId string, cids []cid.Cid) ([]*fileproto.BlockAvailability, error) {
	if answered, err := r.record(callCheckAvailability, spaceId); answered {
		return nil, err
	}
	return r.RpcStore.CheckAvailability(ctx, spaceId, cids)
}

func (r *recordingStore) BindCids(ctx context.Context, spaceId string, fileId domain.FileId, cids []cid.Cid) error {
	if answered, err := r.record(callBindCids, spaceId); answered {
		return err
	}
	return r.RpcStore.BindCids(ctx, spaceId, fileId, cids)
}

func (r *recordingStore) AddToFileMany(ctx context.Context, req *fileproto.BlockPushManyRequest) error {
	var spaceId string
	if len(req.FileBlocks) > 0 {
		spaceId = req.FileBlocks[0].SpaceId
	}
	if answered, err := r.record(callAddToFileMany, spaceId); answered {
		return err
	}
	return r.RpcStore.AddToFileMany(ctx, req)
}

func (r *recordingStore) AddToFile(ctx context.Context, spaceId string, fileId domain.FileId, bs []blocks.Block) error {
	if answered, err := r.record(callAddToFile, spaceId); answered {
		return err
	}
	return r.RpcStore.AddToFile(ctx, spaceId, fileId, bs)
}

func (r *recordingStore) DeleteFiles(ctx context.Context, spaceId string, fileIds ...domain.FileId) error {
	if answered, err := r.record(callDeleteFiles, spaceId); answered {
		return err
	}
	return r.RpcStore.DeleteFiles(ctx, spaceId, fileIds...)
}

// gateFixture is the service over a recording store and the real syncgrants service,
// with the spaces space1 and space2. It is not started.
type gateFixture struct {
	*fixture
	grants   *syncgrantstest.Fixture
	store    *recordingStore
	statuses *statusRecorder
}

func newGateFixture(t *testing.T, opts ...fixtureOption) *gateFixture {
	fx := &gateFixture{
		grants: syncgrantstest.New(t),
		store:  &recordingStore{calls: map[string]int{}, inSpace: map[string]int{}},
	}
	opts = append(opts, func(f *fixture) {
		f.moreSpaces = []string{"space2"}
		fx.store.RpcStore = f.rpcStore
		f.nodeStore = fx.store
		f.registerMore = fx.grants.Register
	})
	fx.fixture = newFixtureNotStarted(t, 1024*1024*1024, opts...)
	fx.statuses = newStatusRecorder(fx.fixture)
	return fx
}

func (fx *gateFixture) start(t *testing.T) {
	require.NoError(t, fx.a.Start(ctx))
	t.Cleanup(func() { fx.Finish(t) })
	fx.grants.WaitIdle(t)
}

// refuse makes the client know that the file writes of the account are refused, in
// every space.
func (fx *gateFixture) refuse() {
	for _, spaceId := range []string{"", "space1", "space2"} {
		fx.grants.SetWritable(authproto.Permission_FileWrite, spaceId, false)
	}
}

// allow is the grant: the file writes are accepted again, and the service is told.
func (fx *gateFixture) allow(t *testing.T) {
	for _, spaceId := range []string{"", "space1", "space2"} {
		fx.grants.SetWritable(authproto.Permission_FileWrite, spaceId, true)
	}
	fx.grants.Fire(t)
}

func (fx *gateFixture) add(t *testing.T, objectId, spaceId string, fileId domain.FileId) {
	require.NoError(t, fx.AddFile(AddFileRequest{
		FileObjectId:   objectId,
		FileId:         domain.FullFileId{SpaceId: spaceId, FileId: fileId},
		UploadedByUser: true,
	}))
}

// put stores the item as it is.
func (fx *gateFixture) put(t *testing.T, it FileInfo) {
	require.NoError(t, fx.queue.Upsert(it.ObjectId, func(bool, FileInfo) FileInfo { return it }))
}

// allocated tells whether the space reserves room for the item.
func (fx *gateFixture) allocated(t *testing.T, spaceId, objectId string) bool {
	space, err := fx.limitManager.getSpace(spaceId)
	require.NoError(t, err)
	space.lock.Lock()
	defer space.lock.Unlock()
	_, ok := space.files[objectId]
	return ok
}

// peek reads the queue item without taking it.
func (fx *gateFixture) peek(objectId string) (FileInfo, bool) {
	items, err := fx.queue.List()
	if err != nil {
		return FileInfo{}, false
	}
	for _, it := range items {
		if it.ObjectId == objectId {
			return it, true
		}
	}
	return FileInfo{}, false
}

func (fx *gateFixture) mustItem(t *testing.T, objectId string) FileInfo {
	it, ok := fx.peek(objectId)
	require.True(t, ok, "no item of %s", objectId)
	return it
}

func (fx *gateFixture) waitState(t *testing.T, objectId string, want FileState) FileInfo {
	require.Eventually(t, func() bool {
		it, ok := fx.peek(objectId)
		return ok && it.State == want
	}, gateWait, time.Millisecond, "the item of %s does not reach state %d", objectId, want)
	return fx.mustItem(t, objectId)
}

// waitAtGate waits until every upload loop waits at the gate.
func (fx *gateFixture) waitAtGate(t *testing.T) {
	require.Eventually(t, func() bool { return fx.gate.waiters.Load() == loops }, gateWait, time.Millisecond, "the upload loops do not wait at the gate")
}

// localFile is a file whose blocks are on this device only: it is uploaded.
func (fx *gateFixture) localFile(t *testing.T) domain.FileId {
	fileId, _ := fx.givenFileAddedToDAG(t, 64*1024)
	return fileId
}

// fileOnNode is a file the node holds for another space: in the space of the test it
// is bound, not uploaded. Its blocks are on this device too.
func (fx *gateFixture) fileOnNode(t *testing.T) domain.FileId {
	fileId, fileNode := fx.givenFileAddedToDAG(t, 64*1024)
	bs := fx.collectDAGBlocks(t, fileNode)
	require.NoError(t, fx.rpcStore.AddToFile(ctx, "spaceOld", fileId, bs))
	return fileId
}

func (fx *gateFixture) synced(objectId string) bool {
	fx.statuses.mu.Lock()
	defer fx.statuses.mu.Unlock()
	for _, status := range fx.statuses.statuses[objectId] {
		if status == filesyncstatus.Synced {
			return true
		}
	}
	return false
}

func assertDueIn(t *testing.T, it FileInfo, delay time.Duration) {
	assert.InDelta(t, float64(delay), float64(time.Until(it.ScheduledAt)), float64(5*time.Second))
}

const testGateFileId = domain.FileId("bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi")

func TestGrantGate_SpaceMissingOnNode(t *testing.T) {
	dueIn := func(t *testing.T, it FileInfo, delay time.Duration) {
		assert.InDelta(t, float64(delay), float64(time.Until(it.ScheduledAt)), float64(2*time.Second))
	}
	waitMisses := func(t *testing.T, fx *gateFixture, misses int) FileInfo {
		require.Eventually(t, func() bool {
			it, ok := fx.peek("obj1")
			return ok && it.SpaceMissingRetries == misses
		}, gateWait, time.Millisecond, "the item does not count %d misses of its space", misses)
		return fx.mustItem(t, "obj1")
	}

	t.Run("the grant comes before the space reaches the node: 5 s, then 10 s, and a check that passes starts over", func(t *testing.T) {
		// given: the node does not know the space yet
		fx := newGateFixture(t)
		fx.refuse()
		fx.start(t)
		fx.waitAtGate(t)
		fx.store.answer(func(call, spaceId string) (bool, error) {
			if call == callCheckAvailability {
				return true, fmt.Errorf("blocks check: %w", consensuserr.ErrLogNotFound)
			}
			return false, nil
		})
		fx.add(t, "obj1", "space1", fx.localFile(t))

		// when
		fx.allow(t)

		// then
		it := waitMisses(t, fx, 1)
		assert.Equal(t, FileStatePendingUpload, it.State)
		dueIn(t, it, 5*time.Second)

		// when: it is due again, and the space is still missing
		it.ScheduledAt = time.Now()
		fx.put(t, it)

		// then
		dueIn(t, waitMisses(t, fx, 2), 10*time.Second)

		// when: the space has reached the node
		fx.store.answer(nil)
		it = fx.mustItem(t, "obj1")
		it.ScheduledAt = time.Now()
		fx.put(t, it)

		// then
		assert.Zero(t, fx.waitState(t, "obj1", FileStateDone).SpaceMissingRetries)
	})
	t.Run("a reopened parked file keeps the count of misses of its space", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse()
		fx.start(t)
		fx.waitAtGate(t)
		fileId := fx.localFile(t)
		fx.put(t, FileInfo{
			ObjectId: "obj1", SpaceId: "space1", FileId: fileId, State: FileStateMissingBlocks,
			ScheduledAt: time.Now().Add(time.Hour), MissingBlocksRetries: 2, SpaceMissingRetries: 3,
		})

		// when
		fx.add(t, "obj1", "space1", fileId)

		// then
		it := fx.mustItem(t, "obj1")
		assert.Equal(t, FileStatePendingUpload, it.State)
		assert.Equal(t, 2, it.MissingBlocksRetries)
		assert.Equal(t, 3, it.SpaceMissingRetries)
	})
}

func TestGrantGate_NotEnforced(t *testing.T) {
	t.Run("a file is uploaded as before, and no loop ever waits at the gate", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.start(t)

		// when
		fx.add(t, "obj1", "space1", fx.localFile(t))

		// then
		fx.waitState(t, "obj1", FileStateDone)
		assert.True(t, fx.synced("obj1"))
		assert.Zero(t, fx.gate.waits.Load())
	})
	t.Run("without the grants component the service runs as ever", func(t *testing.T) {
		// given
		fx := newFixture(t, 1024*1024*1024)
		defer fx.Finish(t)
		fileId, _ := fx.givenFileAddedToDAG(t, 64*1024)

		// when, then
		fx.givenFileUploaded(t, "space1", fileId)
		assert.Zero(t, fx.gate.waits.Load())
	})
	t.Run("local-only: no subscription is made", func(t *testing.T) {
		// given
		fx := newGateFixture(t, func(f *fixture) { f.networkMode = pb.RpcAccount_LocalOnly })

		// when
		fx.start(t)

		// then
		assert.Nil(t, fx.cancelGrants)
	})
}

func TestGrantGate_Refused(t *testing.T) {
	t.Run("the loops wait at the gate, an added file stays as it was stored and the node gets no call", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse()
		fx.start(t)
		fx.waitAtGate(t)

		// when
		fx.add(t, "obj1", "space1", fx.localFile(t))
		stored := fx.mustItem(t, "obj1")
		time.Sleep(gateQuiet)

		// then
		assert.Equal(t, stored, fx.mustItem(t, "obj1"))
		assert.Equal(t, FileStatePendingUpload, stored.State)
		assert.Zero(t, fx.store.total())
		assert.False(t, fx.synced("obj1"))
		assert.EqualValues(t, loops, fx.gate.waiters.Load())
	})
	t.Run("the grant arrives: the waiting files are uploaded after one pass", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse()
		fx.start(t)
		fx.waitAtGate(t)
		fx.add(t, "obj1", "space1", fx.localFile(t))
		fx.add(t, "obj2", "space2", fx.fileOnNode(t))

		// when
		fx.allow(t)

		// then
		fx.waitState(t, "obj1", FileStateDone)
		fx.waitState(t, "obj2", FileStateDone)
		assert.True(t, fx.synced("obj1"))
		assert.True(t, fx.synced("obj2"))
		assert.Positive(t, fx.store.count(callAddToFileMany), "the local file is uploaded")
		assert.Positive(t, fx.store.count(callBindCids), "the file of the node is bound")
	})
	t.Run("a file with missing blocks whose time has come stays as it is, and is tried after one pass of the grants", func(t *testing.T) {
		// given: the blocks are here again, and the item is due
		fx := newGateFixture(t)
		fx.refuse()
		fx.start(t)
		fx.waitAtGate(t)
		fx.put(t, FileInfo{
			ObjectId: "obj1", SpaceId: "space1", FileId: fx.localFile(t), State: FileStateMissingBlocks,
			ScheduledAt: time.Now().Add(-time.Minute), MissingBlocksRetries: 3,
		})
		stored := fx.mustItem(t, "obj1")
		require.Equal(t, 3, stored.MissingBlocksRetries)

		// when
		time.Sleep(gateQuiet)

		// then
		assert.Equal(t, stored, fx.mustItem(t, "obj1"))
		assert.Zero(t, fx.store.total())

		// when
		fx.allow(t)

		// then
		it := fx.waitState(t, "obj1", FileStateDone)
		assert.Zero(t, it.MissingBlocksRetries)
		assert.Positive(t, fx.store.writes())
	})
	t.Run("a pass that brings no grant leaves the loops waiting", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse()
		fx.start(t)
		fx.waitAtGate(t)
		fx.add(t, "obj1", "space1", fx.localFile(t))

		// when
		fx.grants.Fire(t)
		time.Sleep(gateQuiet)

		// then
		assert.Zero(t, fx.store.total())
		assert.EqualValues(t, loops, fx.gate.waiters.Load())
	})
	t.Run("the refusal arrives while the uploaders wait for an item: the item that comes is released as it was stored and the node gets no call", func(t *testing.T) {
		// given: the uploaders wait in the queue, and only the account is refused, so
		// that nothing but the look after the take can stop the upload
		fx := newGateFixture(t)
		fx.start(t)
		// every loop has passed the gate: none can stop there for the refusal
		require.Eventually(t, func() bool { return fx.gate.passed.Load() == loops }, gateWait, time.Millisecond)
		fx.grants.SetWritable(authproto.Permission_FileWrite, "", false)
		due := time.Now().Add(-time.Minute).Truncate(time.Second)

		// when: an item whose time has come
		fx.put(t, FileInfo{ObjectId: "obj1", SpaceId: "space1", FileId: fx.localFile(t), State: FileStatePendingUpload, ScheduledAt: due})

		// then: each of the ten uploaders took the item, gave it back and went to the
		// gate; the retrier of missing blocks waits in the queue for an item of its own
		require.Eventually(t, func() bool { return fx.gate.waiters.Load() == loops-1 }, gateWait, time.Millisecond)
		assert.EqualValues(t, loops+loops-1, fx.gate.passed.Load()+fx.gate.waits.Load(), "each uploader passed the gate once and came back to it once")
		it := fx.mustItem(t, "obj1")
		assert.Equal(t, FileStatePendingUpload, it.State)
		assert.True(t, it.ScheduledAt.Equal(due), "the time of the item is %s, want %s", it.ScheduledAt, due)
		assert.Zero(t, fx.store.total())

		// when: the grant
		fx.allow(t)

		// then
		fx.waitState(t, "obj1", FileStateDone)
		assert.Positive(t, fx.store.count(callAddToFileMany))
	})
	t.Run("one space is refused while the account is writable: its file is tried again later without a call, a file of another space is uploaded", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.grants.SetWritable(authproto.Permission_FileWrite, "space1", false)
		fx.start(t)

		// when
		fx.add(t, "refused", "space1", fx.localFile(t))
		fx.add(t, "writable", "space2", fx.localFile(t))

		// then
		fx.waitState(t, "writable", FileStateDone)
		require.Eventually(t, func() bool {
			it, ok := fx.peek("refused")
			return ok && time.Until(it.ScheduledAt) > 30*time.Second
		}, gateWait, time.Millisecond)
		it := fx.mustItem(t, "refused")
		assert.Equal(t, FileStatePendingUpload, it.State)
		assertDueIn(t, it, time.Minute)
		assert.Zero(t, fx.store.countInSpace("space1"))
		assert.False(t, fx.synced("refused"))
		assert.Zero(t, fx.gate.waits.Load())
	})
	t.Run("a limited file is not tried on a report of the usage; after the grant the next report uploads it", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse()
		fx.start(t)
		fx.waitAtGate(t)
		fx.put(t, FileInfo{ObjectId: "obj1", SpaceId: "space1", FileId: fx.localFile(t), State: FileStateLimited, ScheduledAt: time.Now().Add(-time.Second)})
		time.Sleep(gateQuiet)
		before := fx.store.total()

		// when
		fx.limitManager.updateCh <- updateMessage{spaceId: "space1", limit: 1024 * 1024 * 1024, usage: 0}
		time.Sleep(gateQuiet)

		// then
		assert.Equal(t, FileStateLimited, fx.mustItem(t, "obj1").State)
		assert.Equal(t, before, fx.store.total())

		// when: the grant, and the next report
		fx.allow(t)
		fx.limitManager.updateCh <- updateMessage{spaceId: "space1", limit: 1024 * 1024 * 1024, usage: 0}

		// then
		fx.waitState(t, "obj1", FileStateDone)
		assert.Positive(t, fx.store.count(callAddToFileMany))
	})
	t.Run("a refused space does not keep the limited uploader waiting for its files: the report of another space is served", func(t *testing.T) {
		// given: two limited files of a space the node refuses on its own, and one of
		// a writable space
		fx := newGateFixture(t)
		fx.grants.SetWritable(authproto.Permission_FileWrite, "space1", false)
		fx.start(t)
		due := time.Now().Add(-time.Minute).Truncate(time.Second)
		fx.put(t, FileInfo{ObjectId: "first", SpaceId: "space1", FileId: fx.localFile(t), State: FileStateLimited, ScheduledAt: due.Add(-time.Minute), BytesToUploadOrBind: 100})
		fx.put(t, FileInfo{ObjectId: "second", SpaceId: "space1", FileId: fx.localFile(t), State: FileStateLimited, ScheduledAt: due, BytesToUploadOrBind: 100})
		fx.put(t, FileInfo{ObjectId: "elsewhere", SpaceId: "space2", FileId: fx.localFile(t), State: FileStateLimited, ScheduledAt: due})

		// when: a report for each space
		fx.limitManager.updateCh <- updateMessage{spaceId: "space1", limit: 1024 * 1024 * 1024, usage: 0}
		fx.limitManager.updateCh <- updateMessage{spaceId: "space2", limit: 1024 * 1024 * 1024, usage: 0}

		// then: the other space is served at once
		fx.waitState(t, "elsewhere", FileStateDone)
		first := fx.mustItem(t, "first")
		assert.Equal(t, FileStateLimited, first.State)
		assertDueIn(t, first, time.Minute)
		assert.Equal(t, FileStateLimited, fx.mustItem(t, "second").State)
		assert.Zero(t, fx.store.countInSpace("space1"))
	})
	for _, tc := range []struct {
		name   string
		onNode bool
	}{
		{name: "a file to bind", onNode: true},
		{name: "a file to upload"},
	} {
		t.Run("the refusal arrives while the node is asked what it has, "+tc.name+": nothing is written, the file is tried again later", func(t *testing.T) {
			// given
			fx := newGateFixture(t)
			fx.store.answer(func(call, spaceId string) (bool, error) {
				if call == callCheckAvailability && spaceId == "space1" {
					fx.grants.SetWritable(authproto.Permission_FileWrite, "space1", false)
				}
				return false, nil
			})
			fx.start(t)
			fileId := fx.localFile(t)
			if tc.onNode {
				fileId = fx.fileOnNode(t)
			}

			// when
			fx.add(t, "obj1", "space1", fileId)

			// then
			require.Eventually(t, func() bool {
				it, ok := fx.peek("obj1")
				return ok && fx.store.count(callCheckAvailability) > 0 && time.Until(it.ScheduledAt) > 30*time.Second
			}, gateWait, time.Millisecond)
			it := fx.mustItem(t, "obj1")
			assert.Equal(t, FileStatePendingUpload, it.State)
			assertDueIn(t, it, time.Minute)
			assert.Empty(t, it.CidsToBind)
			assert.Empty(t, it.CidsToUpload)
			assert.Zero(t, it.BytesToUploadOrBind)
			assert.Zero(t, fx.store.writes())
			assert.False(t, fx.synced("obj1"))
			assert.False(t, fx.allocated(t, "space1", "obj1"), "no room is taken for the file")
		})
	}
	t.Run("the refusal arrives while the node is asked what it has, and the file would not fit its space: pending, never limited, nothing deleted on the node", func(t *testing.T) {
		// given: a space with no room for the file
		fx := newGateFixture(t)
		fx.rpcStore.SetLimit(1024)
		fx.store.answer(func(call, spaceId string) (bool, error) {
			if call == callCheckAvailability && spaceId == "space1" {
				fx.grants.SetWritable(authproto.Permission_FileWrite, "space1", false)
			}
			return false, nil
		})
		fx.start(t)

		// when
		fx.add(t, "obj1", "space1", fx.localFile(t))

		// then
		require.Eventually(t, func() bool {
			it, ok := fx.peek("obj1")
			return ok && fx.store.count(callCheckAvailability) > 0 && time.Until(it.ScheduledAt) > 30*time.Second
		}, gateWait, time.Millisecond)
		it := fx.mustItem(t, "obj1")
		assert.Equal(t, FileStatePendingUpload, it.State)
		assertDueIn(t, it, time.Minute)
		assert.Zero(t, it.BytesToUploadOrBind)
		assert.Zero(t, fx.store.writes())
		assert.Zero(t, fx.store.count(callDeleteFiles))
		fx.eventsLock.Lock()
		defer fx.eventsLock.Unlock()
		for _, e := range fx.events {
			for _, msg := range e.Messages {
				assert.Nil(t, msg.GetFileLimitReached())
			}
		}
	})
	t.Run("the refusal arrives while the node is asked what it has, for a file whose missing blocks are here again: it leaves that state and is tried again in a minute", func(t *testing.T) {
		// given: an item with the long wait of its history
		fx := newGateFixture(t)
		fx.store.answer(func(call, spaceId string) (bool, error) {
			if call == callCheckAvailability && spaceId == "space1" {
				fx.grants.SetWritable(authproto.Permission_FileWrite, "space1", false)
			}
			return false, nil
		})
		fx.start(t)
		it := FileInfo{
			ObjectId: "obj1", SpaceId: "space1", FileId: fx.localFile(t), State: FileStateMissingBlocks,
			MissingBlocksRetries: 5, ScheduledAt: time.Now(),
		}

		// when
		got, err := fx.processFilePendingUpload(ctx, it)

		// then
		require.ErrorIs(t, err, errFileWritesRefused)
		assert.Equal(t, FileStatePendingUpload, got.State)
		assert.Zero(t, got.MissingBlocksRetries)
		assertDueIn(t, got, time.Minute)
		assert.Empty(t, got.CidsToBind)
		assert.Empty(t, got.CidsToUpload)
		assert.Zero(t, got.BytesToUploadOrBind)
		assert.Zero(t, fx.store.writes())
	})
	t.Run("a refusal does not stop the binds of a step between two of them", func(t *testing.T) {
		// given: more cids than three calls bind, in a space that is refused
		fx := newGateFixture(t)
		fx.store.answer(func(call, _ string) (bool, error) { return call == callBindCids, nil })
		fx.start(t)
		fx.grants.SetWritable(authproto.Permission_FileWrite, "space1", false)
		cids := make([]cid.Cid, 0, 2*bindBatchSize+1)
		for i := range 2*bindBatchSize + 1 {
			cids = append(cids, blocks.NewBlock([]byte{byte(i), byte(i >> 8), 'c'}).Cid())
		}

		// when
		err := fx.bindCids(ctx, FileInfo{ObjectId: "obj1", SpaceId: "space1", FileId: testGateFileId}, cids)

		// then
		require.NoError(t, err)
		assert.Equal(t, 3, fx.store.count(callBindCids))
	})
	t.Run("the refusal arrives after the first write of a step: the step runs to its end, and what the node denies makes the file pending, not limited", func(t *testing.T) {
		// given: a limited file, part of it on the node already, so that its step binds
		// and then hands blocks over; the refusal comes with the bind, and the node
		// denies the blocks
		fx := newGateFixture(t)
		var denied atomic.Int32
		fx.store.answer(func(call, spaceId string) (bool, error) {
			if spaceId != "space1" {
				return false, nil
			}
			switch call {
			case callBindCids:
				fx.grants.SetWritable(authproto.Permission_FileWrite, "space1", false)
			case callAddToFileMany:
				denied.Add(1)
				return true, auth.ErrGrantRequired
			}
			return false, nil
		})
		fx.start(t)
		fileId, fileNode := fx.givenFileAddedToDAG(t, 3*1024*1024)
		bs := fx.collectDAGBlocks(t, fileNode)
		require.Greater(t, len(bs), 2)
		require.NoError(t, fx.rpcStore.AddToFile(ctx, "spaceOld", fileId, bs[len(bs)/2:]))
		fx.put(t, FileInfo{ObjectId: "obj1", SpaceId: "space1", FileId: fileId, State: FileStateLimited, ScheduledAt: time.Now().Add(-time.Second)})

		// when
		fx.limitManager.updateCh <- updateMessage{spaceId: "space1", limit: 1024 * 1024 * 1024, usage: 0}

		// then: the blocks were handed over after the refusal, the node denied them, and
		// the file waits as after any failed write
		require.Eventually(t, func() bool {
			it, ok := fx.peek("obj1")
			return ok && denied.Load() > 0 && it.State == FileStatePendingUpload
		}, gateWait, time.Millisecond)
		it := fx.mustItem(t, "obj1")
		assertDueIn(t, it, time.Minute)
		assert.Equal(t, 1, fx.store.count(callBindCids))
		assert.False(t, fx.synced("obj1"))
		assert.Zero(t, fx.store.count(callDeleteFiles))
	})
	t.Run("a deletion still reaches the node", func(t *testing.T) {
		// given: an uploaded file, then the refusal
		fx := newGateFixture(t)
		fx.start(t)
		fileId := fx.localFile(t)
		fx.add(t, "obj1", "space1", fileId)
		fx.waitState(t, "obj1", FileStateDone)
		fx.refuse()
		fx.grants.Fire(t)

		// when
		require.NoError(t, fx.DeleteFile("obj1", domain.FullFileId{SpaceId: "space1", FileId: fileId}))

		// then
		require.Eventually(t, func() bool { return fx.store.count(callDeleteFiles) == 1 }, gateWait, time.Millisecond)
		fx.waitState(t, "obj1", FileStateDeleted)
	})
	t.Run("a restart while refused: the stored item is pending and the node gets no call, and the grant uploads it", func(t *testing.T) {
		// given: a file the node has for another space, added while refused
		dir := t.TempDir()
		node := rpcstore.NewInMemoryStore(1024 * 1024 * 1024)
		sameStorage := func(f *fixture) { f.dbDir, f.rpcStore = dir, node }
		first := newGateFixture(t, sameStorage)
		first.refuse()
		require.NoError(t, first.a.Start(ctx))
		first.waitAtGate(t)
		first.add(t, "obj1", "space1", first.fileOnNode(t))
		first.Finish(t)

		// when
		fx := newGateFixture(t, sameStorage)
		fx.refuse()
		fx.start(t)
		fx.waitAtGate(t)
		time.Sleep(gateQuiet)

		// then
		assert.Equal(t, FileStatePendingUpload, fx.mustItem(t, "obj1").State)
		assert.Zero(t, fx.store.total())

		// when
		fx.allow(t)

		// then
		fx.waitState(t, "obj1", FileStateDone)
		assert.True(t, fx.synced("obj1"))
		assert.Positive(t, fx.store.count(callBindCids))
	})
	t.Run("the service closes while its loops wait at the gate", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse()
		require.NoError(t, fx.a.Start(ctx))
		fx.waitAtGate(t)

		// when
		closed := make(chan error, 1)
		go func() { closed <- fx.a.Close(ctx) }()

		// then
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(gateWait):
			t.Fatal("the service does not close")
		}
		require.Eventually(t, func() bool { return fx.gate.waiters.Load() == 0 }, gateWait, time.Millisecond)
	})
}

func TestGrantGate_DeniedWrite(t *testing.T) {
	// the node denies a write while the client still takes the account for writable
	for _, tc := range []struct {
		name   string
		call   string
		onNode bool
	}{
		{name: "a denied batch", call: callAddToFileMany},
		{name: "a denied bind", call: callBindCids, onNode: true},
	} {
		t.Run(tc.name+": the file is pending again, never uploaded, and nothing is deleted on the node", func(t *testing.T) {
			// given
			fx := newGateFixture(t)
			var denied atomic.Int32
			fx.store.answer(func(call, _ string) (bool, error) {
				if call == tc.call {
					denied.Add(1)
					return true, auth.ErrGrantRequired
				}
				return false, nil
			})
			fx.start(t)
			fileId := fx.localFile(t)
			if tc.onNode {
				fileId = fx.fileOnNode(t)
			}

			// when
			fx.add(t, "obj1", "space1", fileId)

			// then: tried again in a minute, as after any failed write
			require.Eventually(t, func() bool {
				it, ok := fx.peek("obj1")
				return ok && denied.Load() > 0 && it.State == FileStatePendingUpload && time.Until(it.ScheduledAt) > 30*time.Second
			}, gateWait, time.Millisecond)
			time.Sleep(gateQuiet)
			it := fx.mustItem(t, "obj1")
			assert.Equal(t, FileStatePendingUpload, it.State)
			assertDueIn(t, it, time.Minute)
			assert.False(t, fx.synced("obj1"))
			assert.Zero(t, fx.store.count(callDeleteFiles))
		})
	}
}

func TestGrantGate_Wait(t *testing.T) {
	for _, at := range []int32{1, 2} {
		t.Run("a wake during a look is not lost", func(t *testing.T) {
			// given: the grant comes, with its wake, while look number at is made: the
			// first is the one before the wait, the second the one after the waiter
			// has taken what it will wait on
			gate := &uploadGate{after: func(time.Duration) <-chan time.Time { return nil }}
			var writable atomic.Bool
			var looks atomic.Int32
			look := func() bool {
				if looks.Add(1) == at {
					was := writable.Load()
					writable.Store(true)
					gate.wake()
					return was
				}
				return writable.Load()
			}

			// when
			done := make(chan struct{})
			go func() {
				gate.wait(ctx, look)
				close(done)
			}()

			// then
			select {
			case <-done:
			case <-time.After(gateWait):
				t.Fatal("the wake was lost")
			}
			assert.EqualValues(t, at+1, looks.Load())
		})
	}
	t.Run("a wake while still refused keeps waiting, the next one with the grant ends the wait", func(t *testing.T) {
		// given: a waiter that has looked twice and waits
		gate := &uploadGate{after: func(time.Duration) <-chan time.Time { return nil }}
		var writable atomic.Bool
		var looks atomic.Int32
		done := make(chan struct{})
		go func() {
			gate.wait(ctx, func() bool {
				looks.Add(1)
				return writable.Load()
			})
			close(done)
		}()
		require.Eventually(t, func() bool { return looks.Load() == 2 }, gateWait, time.Millisecond)

		// when: a wake with no grant; the waiter looks once more
		require.Eventually(t, func() bool {
			gate.wake()
			return looks.Load() >= 3
		}, gateWait, time.Millisecond)

		// then
		select {
		case <-done:
			t.Fatal("the wait ended without a grant")
		default:
		}
		assert.EqualValues(t, 1, gate.waiters.Load())

		// when
		writable.Store(true)
		require.Eventually(t, func() bool {
			gate.wake()
			return gate.waiters.Load() == 0
		}, gateWait, time.Millisecond)

		// then
		select {
		case <-done:
		case <-time.After(gateWait):
			t.Fatal("the wait goes on after the grant")
		}
		assert.EqualValues(t, 1, gate.waits.Load())
	})
	t.Run("the grant comes with no wake: the waiter looks again when its time is up", func(t *testing.T) {
		// given: a clock the test moves
		ticks := make(chan time.Time)
		asked := make(chan time.Duration, 8)
		gate := &uploadGate{after: func(d time.Duration) <-chan time.Time {
			asked <- d
			return ticks
		}}
		var writable atomic.Bool
		done := make(chan struct{})
		go func() {
			gate.wait(ctx, writable.Load)
			close(done)
		}()
		require.Equal(t, gateRecheckEvery, <-asked)

		// when: time passes with no grant
		ticks <- time.Now()

		// then: it waits on, for the same time again
		require.Equal(t, gateRecheckEvery, <-asked)
		select {
		case <-done:
			t.Fatal("the wait ended without a grant")
		default:
		}

		// when: the receipt client says writable and tells nobody
		writable.Store(true)
		ticks <- time.Now()

		// then
		select {
		case <-done:
		case <-time.After(gateWait):
			t.Fatal("the waiter did not look again")
		}
	})
	t.Run("the end of the context ends the wait", func(t *testing.T) {
		// given
		gate := &uploadGate{}
		waitCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			gate.wait(waitCtx, func() bool { return false })
			close(done)
		}()
		require.Eventually(t, func() bool { return gate.waiters.Load() == 1 }, gateWait, time.Millisecond)

		// when
		cancel()

		// then
		select {
		case <-done:
		case <-time.After(gateWait):
			t.Fatal("the wait goes on after the context ended")
		}
	})
	t.Run("writable: no wait", func(t *testing.T) {
		gate := &uploadGate{}
		gate.wait(ctx, func() bool { return true })
		assert.Zero(t, gate.waits.Load())
	})
}
