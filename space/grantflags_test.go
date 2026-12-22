package space

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller/mock_spacecontroller"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

// flagRecord is the record of the account's own participant of a space, in the index of
// the space.
type flagRecord struct {
	// writer tells that the record is there with a role that may be flagged (Writer or
	// Admin); flagged is the flag on it
	writer, flagged bool
	// noIndex tells that the space has no open index (it is not loaded any more)
	noIndex bool
}

// flagFixture is the flag writer over records the test describes, with the mark of the
// account as a store would keep it. After every write, of a record or of the mark, it
// checks what must hold at every moment: a flagged record is a record of the mark.
type flagFixture struct {
	*grantFlags
	t      *testing.T
	grants *syncgrantstest.Fixture

	mu      sync.Mutex
	records map[string]*flagRecord
	// mark is the persisted mark; markReads and markWrites count its reads and writes
	mark                  []string
	markReads, markWrites int
	markErr, saveErr      error
	// read has the spaces whose record was read (every call of apply reads it), writes
	// the values written to a record, per space and in order
	read     []string
	writes   map[string][]bool
	applyErr map[string]error
	// events are the writes of the mark and of the records, in order
	events []string
	// beforeApply runs before a call of apply reaches the record
	beforeApply func(spaceId string, required bool)
	// beforeMarkRead runs before the mark is read from the store
	beforeMarkRead func()
}

// barrierWait bounds every wait of a test for the writer, or of the writer for a test.
const barrierWait = 10 * time.Second

// awaitBarrier waits for a barrier and fails the test when it does not come.
func awaitBarrier(t *testing.T, barrier <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-barrier:
	case <-time.After(barrierWait):
		t.Fatalf("timed out: %s", what)
	}
}

// newFlagFixture makes the writer over the records of the named spaces, each a writer's
// record without a flag.
func newFlagFixture(t *testing.T, spaceIds ...string) *flagFixture {
	fx := &flagFixture{
		t:        t,
		grants:   syncgrantstest.New(t),
		records:  map[string]*flagRecord{},
		writes:   map[string][]bool{},
		applyErr: map[string]error{},
	}
	for _, spaceId := range spaceIds {
		fx.records[spaceId] = &flagRecord{writer: true}
	}
	fx.grantFlags = newGrantFlags(grantFlagDeps{
		refusedAnywhere: func() bool {
			return fx.grants.Refused(authproto.Permission_SyncWrite, "")
		},
		refused: func(spaceId string) bool {
			return fx.grants.Refused(authproto.Permission_SyncWrite, spaceId)
		},
		open: func(spaceId string) (func(required bool) error, bool) {
			fx.mu.Lock()
			record := fx.records[spaceId]
			gone := record == nil || record.noIndex
			fx.mu.Unlock()
			if gone {
				return nil, false
			}
			return func(required bool) error { return fx.write(spaceId, record, required) }, true
		},
		loadMark: func() ([]string, error) {
			fx.mu.Lock()
			before := fx.beforeMarkRead
			fx.mu.Unlock()
			if before != nil {
				before()
			}
			fx.mu.Lock()
			defer fx.mu.Unlock()
			fx.markReads++
			return slices.Clone(fx.mark), fx.markErr
		},
		saveMark: func(spaceIds []string) error {
			fx.mu.Lock()
			defer fx.mu.Unlock()
			if fx.saveErr != nil {
				return fx.saveErr
			}
			fx.markWrites++
			fx.mark = slices.Clone(spaceIds)
			fx.events = append(fx.events, "mark "+markString(spaceIds))
			fx.checkLocked()
			return nil
		},
	})
	return fx
}

// write is the write of the flag of one record, as participants.SetWriteGrantRequired
// makes it.
func (fx *flagFixture) write(spaceId string, record *flagRecord, required bool) error {
	fx.mu.Lock()
	before := fx.beforeApply
	fx.mu.Unlock()
	if before != nil {
		before(spaceId, required)
	}
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.read = append(fx.read, spaceId)
	if err := fx.applyErr[spaceId]; err != nil {
		return err
	}
	// as participants.SetWriteGrantRequired: the role is read with the record,
	// and a record that says what is wanted is not written
	want := required && record.writer
	if want != record.flagged {
		record.flagged = want
		fx.writes[spaceId] = append(fx.writes[spaceId], want)
		fx.events = append(fx.events, "flag "+spaceId+"="+map[bool]string{true: "set", false: "off"}[want])
		fx.checkLocked()
	}
	return nil
}

func markString(spaceIds []string) string {
	sorted := slices.Clone(spaceIds)
	slices.Sort(sorted)
	out := "["
	for i, id := range sorted {
		if i > 0 {
			out += " "
		}
		out += id
	}
	return out + "]"
}

// checkLocked fails the test when a record is flagged whose space the persisted mark does
// not have: such a flag would never be found again. fx.mu is held.
func (fx *flagFixture) checkLocked() {
	for id, record := range fx.records {
		if record.flagged && !slices.Contains(fx.mark, id) {
			fx.t.Errorf("the record of %s is flagged and the mark %v does not have it (%v)", id, fx.mark, fx.events)
		}
	}
}

// members tells the writer, as the processing of their ACLs does, that the account is a
// member of the spaces who may write and does not own them.
func (fx *flagFixture) members(spaceIds ...string) {
	for _, spaceId := range spaceIds {
		fx.aclProcessed(spaceId, true)
	}
}

// refuse makes the coordinator's clear refusal of the account's sync writes to the spaces.
func (fx *flagFixture) refuse(spaceIds ...string) {
	for _, id := range spaceIds {
		fx.grants.SetWritable(authproto.Permission_SyncWrite, id, false)
		fx.grants.SetRefused(authproto.Permission_SyncWrite, id, true)
	}
}

func (fx *flagFixture) allow(spaceIds ...string) {
	for _, id := range spaceIds {
		fx.grants.SetWritable(authproto.Permission_SyncWrite, id, true)
		fx.grants.SetRefused(authproto.Permission_SyncWrite, id, false)
	}
}

func (fx *flagFixture) with(change func()) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	change()
}

func (fx *flagFixture) written() map[string][]bool {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	out := map[string][]bool{}
	for id, values := range fx.writes {
		out[id] = slices.Clone(values)
	}
	return out
}

func (fx *flagFixture) flags() map[string]bool {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	out := map[string]bool{}
	for id, record := range fx.records {
		out[id] = record.flagged
	}
	return out
}

func (fx *flagFixture) persistedMark() []string {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	mark := slices.Clone(fx.mark)
	slices.Sort(mark)
	return mark
}

func (fx *flagFixture) recordsRead() []string {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return slices.Clone(fx.read)
}

func TestGrantFlags_Pass(t *testing.T) {
	ctx := context.Background()

	t.Run("the refusal arrives: every member space gets the flag, the owner's is not even read", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member1", "member2", "owned")
		fx.members("member1", "member2")
		fx.aclProcessed("owned", false)
		fx.refuse("member1", "member2", "owned")

		// when
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member1": true, "member2": true, "owned": false}, fx.flags())
		assert.Equal(t, []string{"member1", "member2"}, fx.persistedMark())
		assert.ElementsMatch(t, []string{"member1", "member2"}, fx.recordsRead())
	})

	t.Run("the mark has a space before its flag is set", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")

		// when
		fx.pass(ctx)

		// then
		assert.Equal(t, []string{"mark [member]", "flag member=set"}, fx.events)
	})

	t.Run("the grant arrives: the flags are taken off, and each space leaves the mark after its flag is off", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member1", "member2")
		fx.members("member1", "member2")
		fx.refuse("member1", "member2")
		fx.pass(ctx)
		fx.events = nil

		// when
		fx.allow("member1", "member2")
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member1": false, "member2": false}, fx.flags())
		assert.Empty(t, fx.persistedMark())
		assert.Equal(t, []string{"flag member1=off", "mark [member2]", "flag member2=off", "mark []"}, fx.events)
	})

	t.Run("refused for pass after pass: one write of the mark and one of the record", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")

		// when
		for range 3 {
			fx.pass(ctx)
		}

		// then
		assert.Equal(t, 1, fx.markWrites)
		assert.Equal(t, map[string][]bool{"member": {true}}, fx.written())
		assert.Equal(t, 1, fx.markReads)
	})

	t.Run("a space whose ACL was not processed in this run is not touched: no flag is set, none is taken off, and it stays in the mark", func(t *testing.T) {
		// given: two spaces nobody has loaded in this run; the earlier run flagged one
		fx := newFlagFixture(t, "flagged", "plain")
		fx.records["flagged"].flagged = true
		fx.mark = []string{"flagged"}

		// when: refused, and then with the grant
		fx.refuse("flagged", "plain")
		fx.pass(ctx)
		fx.allow("flagged", "plain")
		fx.pass(ctx)

		// then: no record was read
		assert.Empty(t, fx.recordsRead())
		assert.Equal(t, map[string]bool{"flagged": true, "plain": false}, fx.flags())
		assert.Equal(t, []string{"flagged"}, fx.persistedMark())
		assert.Zero(t, fx.markWrites)
	})

	t.Run("a space of the mark is seen to when its ACL was processed, however late, and only then leaves the mark", func(t *testing.T) {
		// given: an earlier run flagged a space; the grant arrived while the app was
		// closed, and nothing in this run has shown the space yet
		fx := newFlagFixture(t, "late")
		fx.records["late"].flagged = true
		fx.mark = []string{"late"}
		fx.pass(ctx)
		require.Equal(t, []string{"late"}, fx.persistedMark())

		// when: the space loads and its ACL is processed. Whether the service shows the
		// space as loaded by then is nothing the writer asks
		fx.members("late")
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"late": false}, fx.flags())
		assert.Empty(t, fx.persistedMark())
	})

	t.Run("an ACL that was processed while nothing was refused is not forgotten: the refusal that follows flags its space", func(t *testing.T) {
		// given: the ACL is processed on a dormant account, and passes are made
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.pass(ctx)
		fx.pass(ctx)
		require.Empty(t, fx.recordsRead())

		// when: nothing but the grants wakes the writer
		fx.refuse("member")
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member": true}, fx.flags())
	})

	t.Run("a refusal that came and went between two passes leaves nothing behind", func(t *testing.T) {
		// given: one space refused and flagged, another that a pass has seen without a lock
		fx := newFlagFixture(t, "first", "second")
		fx.members("first", "second")
		fx.refuse("first")
		fx.pass(ctx)
		require.Equal(t, map[string]bool{"first": true, "second": false}, fx.flags())

		// when: the second is refused and flagged, and both get their grant before the
		// next pass
		fx.refuse("second")
		fx.pass(ctx)
		require.Equal(t, map[string]bool{"first": true, "second": true}, fx.flags())
		fx.allow("first", "second")
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"first": false, "second": false}, fx.flags())
		assert.Empty(t, fx.persistedMark())
	})

	t.Run("a record that cannot be read keeps its space in the mark, and is read again", func(t *testing.T) {
		// given: a flagged space whose grant has arrived, and an index that fails
		fx := newFlagFixture(t, "member", "other")
		fx.members("member", "other")
		fx.refuse("member", "other")
		fx.pass(ctx)
		fx.allow("member", "other")
		fx.applyErr["member"] = errors.New("index is closed")

		// when
		fx.pass(ctx)

		// then: the failure does not stop the pass, and is not taken for a record without a flag
		assert.Equal(t, map[string]bool{"member": true, "other": false}, fx.flags())
		assert.Equal(t, []string{"member"}, fx.persistedMark())

		// when: the index can be read again
		delete(fx.applyErr, "member")
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member": false, "other": false}, fx.flags())
		assert.Empty(t, fx.persistedMark())
	})

	t.Run("a space that was offloaded since its ACL was processed keeps its place in the mark, and is seen to when it loads again", func(t *testing.T) {
		// given: a flagged space, then offloaded: the writer still knows its role, and
		// the space has no open index
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")
		fx.pass(ctx)
		fx.with(func() { fx.records["member"].noIndex = true })

		// when: the grant arrives
		fx.allow("member")
		fx.pass(ctx)

		// then
		assert.Equal(t, []string{"member"}, fx.persistedMark())

		// when: the space loads again, and its ACL is processed
		fx.with(func() { fx.records["member"].noIndex = false })
		fx.members("member")
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member": false}, fx.flags())
		assert.Empty(t, fx.persistedMark())
	})

	t.Run("the first refusal of a space that has no open index puts nothing into the mark", func(t *testing.T) {
		// given: the ACL of the space was processed, and the space was offloaded since
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.records["member"].noIndex = true

		// when
		fx.refuse("member")
		fx.pass(ctx)

		// then: the API, which answers for a space that is not loaded by the mark, does
		// not call a space read-only that is not there
		assert.Empty(t, fx.persistedMark())
		assert.Zero(t, fx.markWrites)
		assert.False(t, fx.mayBeFlagged("member"))
	})

	t.Run("a mark that cannot be saved: no flag is set", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")
		fx.saveErr = errors.New("disk is full")

		// when
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member": false}, fx.flags())
		assert.Empty(t, fx.recordsRead())

		// when
		fx.saveErr = nil
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member": true}, fx.flags())
	})

	t.Run("a mark that cannot be taken off stays, and is taken off at the next pass", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")
		fx.pass(ctx)
		fx.allow("member")
		fx.saveErr = errors.New("disk is full")

		// when
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member": false}, fx.flags())
		assert.Equal(t, []string{"member"}, fx.persistedMark())
		assert.True(t, fx.mayBeFlagged("member"))

		// when
		fx.saveErr = nil
		fx.pass(ctx)

		// then
		assert.Empty(t, fx.persistedMark())
		assert.False(t, fx.mayBeFlagged("member"))
	})

	t.Run("the mark cannot be read: nothing is done, and it is asked for again", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")
		fx.markErr = errors.New("store is closed")

		// when
		fx.pass(ctx)

		// then
		assert.Empty(t, fx.recordsRead())
		assert.Equal(t, map[string]bool{"member": false}, fx.flags())

		// when
		fx.markErr = nil
		fx.pass(ctx)

		// then
		assert.Equal(t, 2, fx.markReads)
		assert.Equal(t, map[string]bool{"member": true}, fx.flags())
	})

	t.Run("a space whose record is not a writer's yet gets no flag, and is flagged when its ACL was processed again", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.records["member"].writer = false
		fx.members("member")
		fx.refuse("member")

		// when
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member": false}, fx.flags())
		assert.Equal(t, []string{"member"}, fx.persistedMark())

		// when: the processing of the ACL has written the record, and tells the writer
		fx.with(func() { fx.records["member"].writer = true })
		fx.members("member")
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member": true}, fx.flags())
	})

	t.Run("the account is demoted to a reader: the pass after the ACL takes the space out of the mark", func(t *testing.T) {
		// given: a flagged member
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")
		fx.pass(ctx)

		// when: the write of the ACL has taken the flag off with the role, and the
		// processing tells the writer of the new role
		fx.with(func() {
			record := fx.records["member"]
			record.writer, record.flagged = false, false
		})
		fx.aclProcessed("member", false)
		fx.pass(ctx)

		// then
		assert.Equal(t, map[string]bool{"member": false}, fx.flags())
		assert.Empty(t, fx.persistedMark())
		assert.Equal(t, map[string][]bool{"member": {true}}, fx.written())
	})

	for state, prepare := range map[string]func(fx *flagFixture){
		"not enforced": func(*flagFixture) {},
		"a lapsed receipt": func(fx *flagFixture) {
			fx.grants.SetWritable(authproto.Permission_SyncWrite, "member", false)
			fx.grants.SetWritable(authproto.Permission_SyncWrite, "", false)
		},
	} {
		t.Run("an account that was never refused: one read of the mark, and no record is read or written, whatever ACLs are processed: "+state, func(t *testing.T) {
			// given
			fx := newFlagFixture(t, "member", "owned")
			prepare(fx)

			// when
			for range 3 {
				fx.members("member")
				fx.aclProcessed("owned", false)
				fx.pass(ctx)
			}

			// then
			assert.Equal(t, 1, fx.markReads)
			assert.Zero(t, fx.markWrites)
			assert.Empty(t, fx.recordsRead())
		})
	}

	t.Run("a pass that is stopped reads and writes no more", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")
		stopped, stop := context.WithCancel(ctx)
		stop()

		// when
		fx.pass(stopped)

		// then
		assert.Empty(t, fx.recordsRead())
		assert.Zero(t, fx.markWrites)
	})
}

// For a space that is not loaded the API is answered by the mark alone.
func TestGrantFlags_MayBeFlagged(t *testing.T) {
	t.Run("a space of the mark may be flagged, another may not, and the mark is read once", func(t *testing.T) {
		// given: no pass was made yet
		fx := newFlagFixture(t)
		fx.mark = []string{"marked"}

		// when
		marked, unknown := fx.mayBeFlagged("marked"), fx.mayBeFlagged("unknown")

		// then
		assert.True(t, marked)
		assert.False(t, unknown)
		assert.Equal(t, 1, fx.markReads)
		assert.Empty(t, fx.recordsRead())
	})

	t.Run("a mark that cannot be read locks nothing: only a clear refusal makes a space read-only", func(t *testing.T) {
		// given: a mark that has the space, and cannot be read
		fx := newFlagFixture(t)
		fx.mark = []string{"marked"}
		fx.markErr = errors.New("store is closed")

		// then
		assert.False(t, fx.mayBeFlagged("marked"))

		// when: it can be read again
		fx.markErr = nil

		// then
		assert.True(t, fx.mayBeFlagged("marked"))
	})
}

func TestGrantFlags_Run(t *testing.T) {
	waitFor := func(t *testing.T, cond func() bool, msg string) {
		t.Helper()
		require.Eventually(t, cond, barrierWait, time.Millisecond, msg)
	}
	// start runs the writer; releases are the barriers that hold it, which are let go
	// before the writer is joined when the test ends
	start := func(t *testing.T, fx *flagFixture, releases ...func()) (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		fx.start(ctx)
		var once sync.Once
		stop = func() {
			once.Do(func() {
				for _, release := range releases {
					release()
				}
				cancel()
				fx.wait()
			})
		}
		t.Cleanup(stop)
		return stop
	}
	atRest := func(t *testing.T, fx *flagFixture) {
		t.Helper()
		waitFor(t, func() bool { return fx.served.Load() == fx.grantFlags.asked.Load() }, "the writer does not come to rest")
	}
	// barrier returns a hook that holds whoever runs it first: reached is closed when it
	// is run, and it goes on when release is called. It waits no longer than barrierWait,
	// and fails the test when it has to give up. start lets every barrier go before it
	// joins the writer, so a failed assertion does not leave the writer, and the suite,
	// hanging
	barrier := func(t *testing.T) (hook func(), reached chan struct{}, release func()) {
		reached = make(chan struct{})
		hold := make(chan struct{})
		var once, releaseOnce sync.Once
		release = func() { releaseOnce.Do(func() { close(hold) }) }
		hook = func() {
			once.Do(func() {
				close(reached)
				select {
				case <-hold:
				case <-time.After(barrierWait):
					// nobody let the writer go: what the test saw is not what it means
					t.Errorf("the barrier of the writer expired before the test released it")
				}
			})
		}
		return hook, reached, release
	}
	// held holds the writer's next write of a record
	held := func(t *testing.T, fx *flagFixture) (reached chan struct{}, release func()) {
		hook, reached, release := barrier(t)
		fx.with(func() { fx.beforeApply = func(string, bool) { hook() } })
		return reached, release
	}

	t.Run("the start makes a pass, which reads the mark and nothing else", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.records["member"].flagged = true
		fx.mark = []string{"member"}

		// when
		start(t, fx)

		// then
		atRest(t, fx)
		assert.Equal(t, 1, fx.markReads)
		assert.Empty(t, fx.recordsRead())
	})

	t.Run("the grant arrives while a flag is being set: the flag lands, and is taken off with the mark by the pass that follows", func(t *testing.T) {
		// given: the writer has put the space into the mark and is about to set its flag
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")
		reached, release := held(t, fx)
		start(t, fx, release)
		awaitBarrier(t, reached, "the writer did not come to write the flag")
		require.Equal(t, []string{"member"}, fx.persistedMark())

		// when: the grant arrives, and the grants wake the writer
		fx.allow("member")
		fx.notify()
		release()

		// then: the mark was never without a flagged space (the fixture checks every write)
		atRest(t, fx)
		assert.Equal(t, map[string][]bool{"member": {true, false}}, fx.written())
		assert.Empty(t, fx.persistedMark())
	})

	t.Run("the account is demoted while its flag is being set: nothing is set on the reader's record", func(t *testing.T) {
		// given: the writer has taken its verdict (locked) and is about to write it
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")
		reached, release := held(t, fx)
		start(t, fx, release)
		awaitBarrier(t, reached, "the writer did not come to write the flag")

		// when: the ACL demotes the account, writes the role, and tells the writer
		fx.with(func() { fx.records["member"].writer = false })
		fx.aclProcessed("member", false)
		release()

		// then
		atRest(t, fx)
		assert.Empty(t, fx.written())
		assert.Equal(t, map[string]bool{"member": false}, fx.flags())
		assert.Empty(t, fx.persistedMark())
	})

	t.Run("an ACL that is processed while the mark is read from a slow store does not wait for the store", func(t *testing.T) {
		// given: the first pass of the writer is held in its read of the mark
		fx := newFlagFixture(t, "member")
		hook, reached, release := barrier(t)
		fx.with(func() { fx.beforeMarkRead = hook })
		fx.refuse("member")
		start(t, fx, release)
		awaitBarrier(t, reached, "the writer did not come to read the mark")

		// when: the ACL of a space is processed, under the lock of that ACL
		told := make(chan struct{})
		go func() {
			defer close(told)
			fx.members("member")
		}()

		// then: it is told at once, and the space is flagged when the store has answered
		awaitBarrier(t, told, "the processing of an ACL waits for the read of the mark")
		release()
		atRest(t, fx)
		assert.Equal(t, map[string]bool{"member": true}, fx.flags())
	})

	t.Run("an ACL that is processed in the middle of a pass is not lost to that pass", func(t *testing.T) {
		// given: a pass that has sampled the roles and the receipt, and is held at its
		// write for another space
		fx := newFlagFixture(t, "first", "second")
		fx.members("first")
		fx.refuse("first", "second")
		reached, release := held(t, fx)
		start(t, fx, release)
		awaitBarrier(t, reached, "the writer did not come to write the flag")

		// when: the ACL of the second space is processed meanwhile
		fx.members("second")
		release()

		// then: a pass of its own follows
		atRest(t, fx)
		assert.Equal(t, map[string]bool{"first": true, "second": true}, fx.flags())
	})

	t.Run("every signal is followed by a pass that began after it", func(t *testing.T) {
		// given: a writer whose pass at the start has found nothing refused
		fx := newFlagFixture(t, "member")
		fx.members("member")
		start(t, fx)
		atRest(t, fx)

		// when: the refusal is there before the signal
		fx.refuse("member")
		fx.notify()

		// then
		atRest(t, fx)
		assert.Equal(t, map[string]bool{"member": true}, fx.flags())
	})

	t.Run("a pass that is slow holds nobody who wakes the writer", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.members("member")
		fx.refuse("member")
		reached, release := held(t, fx)
		start(t, fx, release)
		awaitBarrier(t, reached, "the writer did not come to write the flag")
		done := make(chan struct{})

		// when
		go func() {
			defer close(done)
			for range 100 {
				fx.notify()
				fx.aclProcessed("member", true)
			}
		}()

		// then
		awaitBarrier(t, done, "who wakes the writer waits for the pass")
		release()
		atRest(t, fx)
	})

	t.Run("wait joins the writer: no write after it, and nothing of the writer is left running", func(t *testing.T) {
		// given
		fx := newFlagFixture(t, "member")
		fx.members("member")
		stop := start(t, fx)
		atRest(t, fx)
		passes := fx.passes.Load()

		// when
		stop()
		fx.refuse("member")
		fx.notify()
		fx.aclProcessed("member", true)

		// then: the writer is a goroutine and nothing else (no timer): once it has
		// ended, no pass is made, whatever wakes it
		assert.Empty(t, fx.written())
		assert.Equal(t, passes, fx.passes.Load())
	})

	t.Run("wait before start returns", func(t *testing.T) {
		// given
		fx := newFlagFixture(t)
		done := make(chan struct{})

		// when
		go func() {
			fx.wait()
			close(done)
		}()

		// then
		awaitBarrier(t, done, "wait did not return")
	})
}

// asked and served are the barrier of the tests of the writer: they are equal exactly
// while it has nothing to do and nothing under way.
func TestGrantFlags_AskedAndServed(t *testing.T) {
	// given: a refused space, and a writer whose pass at its start is held where it asks
	// whether the space is refused
	hold, held := make(chan struct{}), make(chan struct{}, 8)
	fx := newFlagFixture(t, "space1")
	fx.aclProcessed("space1", true)
	fx.refuse("space1")
	var letGo sync.Once
	release := func() { letGo.Do(func() { close(hold) }) }
	refused := fx.refused
	fx.refused = func(spaceId string) bool {
		held <- struct{}{}
		select {
		case <-hold:
		case <-time.After(barrierWait):
		}
		return refused(spaceId)
	}
	writerCtx, stop := context.WithCancel(context.Background())
	fx.start(writerCtx)
	t.Cleanup(func() {
		release()
		stop()
		fx.wait()
	})
	select {
	case <-held:
	case <-time.After(barrierWait):
		t.Fatal("timed out: the writer did not ask whether the space is refused")
	}

	// when: the writer is asked twice while that pass is under way
	fx.notify()
	fx.notify()

	// then: they are not equal while a pass is under way or owed
	assert.NotEqual(t, fx.grantFlags.asked.Load(), fx.served.Load())
	release()
	require.Eventually(t, func() bool { return fx.served.Load() == fx.grantFlags.asked.Load() }, barrierWait, time.Millisecond)

	// then: one pass covered both calls; the signal the second left makes no pass, so
	// nothing is under way once they are equal
	require.Eventually(t, func() bool { return len(fx.wake) == 0 }, barrierWait, time.Millisecond)
	assert.Equal(t, uint64(2), fx.passes.Load())
	assert.Len(t, held, 1, "the refusal was read by the second pass, and by none after it")
}

// loadedNow is the loader of a space that is loaded.
type loadedNow struct{ sp clientspace.Space }

func (l loadedNow) LoadedNow() (clientspace.Space, bool) { return l.sp, true }

func (l loadedNow) WaitLoad(context.Context) (clientspace.Space, error) { return l.sp, nil }

// loadingWaiter is a process that can only be waited for (a loader that cannot say whether
// it has loaded without its lock): it answers when the caller stops waiting. Nobody who
// asks whether a space is loaded now waits for it.
type loadingWaiter struct{}

func (loadingWaiter) WaitLoad(ctx context.Context) (clientspace.Space, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestService_GrantLocked(t *testing.T) {
	controllerOf := func(t *testing.T, current any) spacecontroller.SpaceController {
		// the process of a controller is read once: a controller that turns from joining to
		// loading between two reads would be taken for a loader that has to be waited for
		ctrl := mock_spacecontroller.NewMockSpaceController(t)
		ctrl.EXPECT().Current().Return(current).Once()
		return ctrl
	}

	t.Run("a loaded space answers for itself", func(t *testing.T) {
		// given
		s := newLazyServiceForStatus(t)
		locked := mock_clientspace.NewMockSpace(t)
		locked.EXPECT().GrantLocked().Return(true)
		open := mock_clientspace.NewMockSpace(t)
		open.EXPECT().GrantLocked().Return(false)
		s.spaceControllers["locked"] = controllerOf(t, loadedNow{locked})
		s.spaceControllers["open"] = controllerOf(t, loadedNow{open})

		// when
		gotLocked, loadedLocked := s.grantLocked("locked")
		gotOpen, loadedOpen := s.grantLocked("open")

		// then
		assert.True(t, gotLocked)
		assert.True(t, loadedLocked)
		assert.False(t, gotOpen)
		assert.True(t, loadedOpen)
	})

	t.Run("a refusal does not start a deferred space", func(t *testing.T) {
		// given: a space the lazy start has put off
		s := newLazyServiceForStatus(t)
		s.lazyMode = true
		s.deferredStatuses["deferred"] = statusFor("deferred", spaceinfo.LocalStatusOk, spaceinfo.AccountStatusActive)
		s.applySpaceStatusHook = func(spaceViewStatus) { t.Error("the space was started") }
		s.startStatusHook = func(spaceinfo.SpacePersistentInfo) { t.Error("the space was started") }

		// when
		locked, loaded := s.grantLocked("deferred")

		// then
		assert.False(t, locked)
		assert.False(t, loaded)
		assert.Contains(t, s.deferredStatuses, "deferred")
	})

	t.Run("a space whose load has not ended is not waited for", func(t *testing.T) {
		// given
		s := newLazyServiceForStatus(t)
		s.spaceControllers["loading"] = controllerOf(t, loadingWaiter{})
		done := make(chan struct{})
		var locked, loaded bool

		// when
		go func() {
			defer close(done)
			locked, loaded = s.grantLocked("loading")
		}()

		// then
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the lookup waits for the load")
		}
		assert.False(t, locked)
		assert.False(t, loaded)
	})

	t.Run("a space that is leaving is not loaded", func(t *testing.T) {
		// given: a controller with no loader, as one that offloads or deletes its space has
		s := newLazyServiceForStatus(t)
		ctrl := mock_spacecontroller.NewMockSpaceController(t)
		ctrl.EXPECT().Current().Return(struct{}{}).Once()
		s.spaceControllers["leaving"] = ctrl

		// when
		_, loaded := s.grantLocked("leaving")

		// then
		assert.False(t, loaded)
	})
}

// GetLoaded is the lookup of the entry checks: where Get starts a space the lazy start has
// put off, or one it knows only by its view, and waits for its load, this starts nothing
// and waits for nothing.
func TestService_GetLoaded(t *testing.T) {
	t.Run("a loaded space is returned", func(t *testing.T) {
		// given
		s := newLazyServiceForStatus(t)
		loaded := mock_clientspace.NewMockSpace(t)
		ctrl := mock_spacecontroller.NewMockSpaceController(t)
		ctrl.EXPECT().Current().Return(loadedNow{loaded})
		s.spaceControllers["loaded"] = ctrl

		// when
		sp, ok := s.GetLoaded("loaded")

		// then
		assert.True(t, ok)
		assert.Same(t, loaded, sp)
	})

	t.Run("a space that is put off, and one that is not known yet, are not started", func(t *testing.T) {
		// given: the lazy start, which Get would end for both of them
		s := newLazyServiceForStatus(t)
		s.lazyMode = true
		s.deferredStatuses["deferred"] = statusFor("deferred", spaceinfo.LocalStatusOk, spaceinfo.AccountStatusActive)
		s.applySpaceStatusHook = func(spaceViewStatus) { t.Error("the space was started") }
		s.startStatusHook = func(spaceinfo.SpacePersistentInfo) { t.Error("the space was started") }

		// when
		_, deferredOk := s.GetLoaded("deferred")
		_, unknownOk := s.GetLoaded("unknown")

		// then
		assert.False(t, deferredOk)
		assert.False(t, unknownOk)
		assert.Contains(t, s.deferredStatuses, "deferred")
	})

	t.Run("a space whose load has not ended is not waited for", func(t *testing.T) {
		// given
		s := newLazyServiceForStatus(t)
		ctrl := mock_spacecontroller.NewMockSpaceController(t)
		ctrl.EXPECT().Current().Return(loadingWaiter{}).Once()
		s.spaceControllers["loading"] = ctrl
		done := make(chan bool)

		// when
		go func() {
			_, ok := s.GetLoaded("loading")
			done <- ok
		}()

		// then
		select {
		case ok := <-done:
			assert.False(t, ok)
		case <-time.After(10 * time.Second):
			t.Fatal("the lookup waits for the load")
		}
	})
}

// heldLoader is a loader whose lock is held (it writes the status of the space it has
// loaded): WaitLoad does not answer, LoadedNow does.
type heldLoader struct {
	sp     clientspace.Space
	loaded bool
}

func (heldLoader) WaitLoad(context.Context) (clientspace.Space, error) {
	select {}
}

func (l heldLoader) LoadedNow() (clientspace.Space, bool) { return l.sp, l.loaded }

func TestService_GetLoaded_TakesNoLockOfTheLoader(t *testing.T) {
	for name, loaded := range map[string]bool{"loaded": true, "not loaded": false} {
		t.Run(name, func(t *testing.T) {
			// given
			s := newLazyServiceForStatus(t)
			sp := mock_clientspace.NewMockSpace(t)
			ctrl := mock_spacecontroller.NewMockSpaceController(t)
			ctrl.EXPECT().Current().Return(heldLoader{sp: sp, loaded: loaded})
			s.spaceControllers["space1"] = ctrl
			type answer struct {
				sp clientspace.Space
				ok bool
			}
			answered := make(chan answer, 1)

			// when
			go func() {
				got, ok := s.GetLoaded("space1")
				answered <- answer{got, ok}
			}()

			// then
			select {
			case got := <-answered:
				assert.Equal(t, loaded, got.ok)
				if loaded {
					assert.Same(t, sp, got.sp)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the lookup waits for the loader")
			}
		})
	}
}
