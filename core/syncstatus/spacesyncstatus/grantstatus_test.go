package spacesyncstatus

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/filespaceusage"
	"github.com/anyproto/anytype-heart/core/files/filesync"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/core/syncstatus/nodestatus"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
)

const (
	grantSpace = "space1"
	grantTech  = "tech"
	// toEveryone marks a recorded event that was broadcast
	toEveryone = ""
)

var errStillLoading = errors.New("the space is not loaded")

// role is what the space service answers about the account's role in a space.
type role struct {
	readOnly, removed bool
	err               error
}

type sentStatus struct {
	// session is the token of the session the event was sent to; toEveryone for a broadcast
	session string
	status  pb.EventSpaceSyncStatusUpdate
	// usageLookups is the number of node usage lookups begun when the event was sent
	usageLookups int
}

// grantFixture is the status component with the real grants service over a mock receipt
// client. Every source answers "all is well" unless the test says otherwise, and every
// event is recorded in the order it was sent.
type grantFixture struct {
	*fixture
	grants *syncgrantstest.Fixture

	mu        sync.Mutex
	sent      []sentStatus
	roles     map[string]role
	roleCalls map[string]int
	loaded    []string
	// duringRoleLookup runs once, in the next lookup of a role: the status that is being
	// computed has read the grants by then
	duringRoleLookup func()
	// beforeSessionSend runs in every send to a session, before the event is recorded,
	// with the number of that send (from 1)
	beforeSessionSend func(n int)
	sessionSends      int
	// duringNodeUsage runs once, in the next lookup of the node usage; nodeUsageCalls
	// counts the lookups
	duringNodeUsage func()
	nodeUsageCalls  int
	// accountEvents are the account events about write grants that were broadcast
	accountEvents []pb.EventAccountSyncGrantsUpdate
	// offline are the spaces whose node cannot be reached; the others are online
	offline map[string]bool
}

// newGrantFixture starts the component on the Anytype network, or in the mode given.
func newGrantFixture(t *testing.T, loaded []string, before func(fx *grantFixture), mode ...pb.RpcAccountNetworkMode) *grantFixture {
	networkMode := pb.RpcAccount_DefaultConfig
	if len(mode) > 0 {
		networkMode = mode[0]
	}
	gfx := &grantFixture{
		grants:    syncgrantstest.New(t),
		roles:     map[string]role{},
		roleCalls: map[string]int{},
		loaded:    loaded,
		offline:   map[string]bool{},
	}
	gfx.fixture = newFixture(t, func(fx *fixture) {
		gfx.fixture = fx
		fx.spaceSyncStatus.loopInterval = 5 * time.Millisecond
		gfx.grants.Register(fx.a)
		fx.networkConfig.EXPECT().GetNetworkMode().Return(networkMode).Maybe()
		fx.spaceIdGetter.EXPECT().TechSpaceId().Return(grantTech).Maybe()
		fx.spaceIdGetter.EXPECT().AllLoadedSpaceIds().RunAndReturn(func() []string {
			gfx.mu.Lock()
			defer gfx.mu.Unlock()
			return slices.Clone(gfx.loaded)
		}).Maybe()
		fx.spaceIdGetter.EXPECT().IsSpaceReadOnly(mock.Anything).RunAndReturn(func(spaceId string) (bool, bool, error) {
			gfx.mu.Lock()
			hook := gfx.duringRoleLookup
			gfx.duringRoleLookup = nil
			gfx.mu.Unlock()
			if hook != nil {
				hook()
			}
			gfx.mu.Lock()
			defer gfx.mu.Unlock()
			gfx.roleCalls[spaceId]++
			answer := gfx.roles[spaceId]
			return answer.readOnly, answer.removed, answer.err
		}).Maybe()
		nodeStatus := func(spaceId string) nodestatus.ConnectionStatus {
			gfx.mu.Lock()
			defer gfx.mu.Unlock()
			if gfx.offline[spaceId] {
				return nodestatus.ConnectionError
			}
			return nodestatus.Online
		}
		fx.nodeStatus.EXPECT().GetNodeStatus(mock.Anything).RunAndReturn(nodeStatus).Maybe()
		fx.nodeStatus.EXPECT().TryGetNodeStatus(mock.Anything).RunAndReturn(func(spaceId string) (nodestatus.ConnectionStatus, bool) {
			return nodeStatus(spaceId), true
		}).Maybe()
		fx.nodeUsage.EXPECT().GetNodeUsage(mock.Anything).RunAndReturn(func(context.Context) (*filespaceusage.NodeUsageResponse, error) {
			gfx.mu.Lock()
			gfx.nodeUsageCalls++
			hook := gfx.duringNodeUsage
			gfx.duringNodeUsage = nil
			gfx.mu.Unlock()
			if hook != nil {
				hook()
			}
			return &filespaceusage.NodeUsageResponse{Usage: filesync.NodeUsage{BytesLeft: 1000, AccountBytesLimit: 1000}}, nil
		}).Maybe()
		fx.nodeConf.EXPECT().NetworkCompatibilityStatus().Return(nodeconf.NetworkCompatibilityStatusOk).AnyTimes()
		record := func(session string, event *pb.Event) {
			gfx.mu.Lock()
			defer gfx.mu.Unlock()
			if account := event.Messages[0].GetAccountSyncGrantsUpdate(); account != nil && session == toEveryone {
				gfx.accountEvents = append(gfx.accountEvents, *account)
			}
			value, ok := event.Messages[0].Value.(*pb.EventMessageValueOfSpaceSyncStatusUpdate)
			if !ok {
				return
			}
			gfx.sent = append(gfx.sent, sentStatus{session: session, status: *value.SpaceSyncStatusUpdate, usageLookups: gfx.nodeUsageCalls})
		}
		fx.eventSender.EXPECT().Broadcast(mock.Anything).Run(func(event *pb.Event) { record(toEveryone, event) }).Maybe()
		fx.eventSender.EXPECT().SendToSession(mock.Anything, mock.Anything).Run(func(session string, event *pb.Event) {
			if event.Messages[0].GetSpaceSyncStatusUpdate() != nil {
				gfx.mu.Lock()
				gfx.sessionSends++
				n, hook := gfx.sessionSends, gfx.beforeSessionSend
				gfx.mu.Unlock()
				if hook != nil {
					hook(n)
				}
			}
			record(session, event)
		}).Maybe()
		if before != nil {
			before(gfx)
		}
	})
	gfx.grants.WaitIdle(t)
	return gfx
}

// setWrites sets what the receipt says of both kinds of writes, for the account and for
// the spaces: the mock client answers each question on its own.
func (fx *grantFixture) setWrites(sync, file bool, spaceIds ...string) {
	for _, spaceId := range append([]string{""}, spaceIds...) {
		fx.grants.SetWritable(authproto.Permission_SyncWrite, spaceId, sync)
		fx.grants.SetWritable(authproto.Permission_FileWrite, spaceId, file)
	}
}

func (fx *grantFixture) setRole(spaceId string, answer role) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.roles[spaceId] = answer
}

func (fx *grantFixture) roleLookups(spaceId string) int {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return fx.roleCalls[spaceId]
}

// events returns what was sent about the space: to everyone, and to the session if one
// is named. That is the sequence a client of that session has seen.
func (fx *grantFixture) events(spaceId, session string) []pb.EventSpaceSyncStatusUpdate {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	var res []pb.EventSpaceSyncStatusUpdate
	for _, sent := range fx.sent {
		if sent.status.Id == spaceId && (sent.session == toEveryone || sent.session == session) {
			res = append(res, sent.status)
		}
	}
	return res
}

func (fx *grantFixture) broadcasts(spaceId string) []pb.EventSpaceStatus {
	var res []pb.EventSpaceStatus
	for _, status := range fx.events(spaceId, toEveryone) {
		res = append(res, status.Status)
	}
	return res
}

// waitBroadcasts waits until exactly these statuses were broadcast for the space, in order.
func (fx *grantFixture) waitBroadcasts(t *testing.T, spaceId string, want ...pb.EventSpaceStatus) {
	t.Helper()
	require.Eventually(t, func() bool {
		return slices.Equal(fx.broadcasts(spaceId), want)
	}, 10*time.Second, time.Millisecond, "broadcasts of %s: got %v, want %v", spaceId, fx.broadcasts(spaceId), want)
}

// settle waits for the periodic call to take what was refreshed and a little longer, for
// an event nobody should send.
func (fx *grantFixture) settle(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		fx.spaceSyncStatus.mx.Lock()
		defer fx.spaceSyncStatus.mx.Unlock()
		return len(fx.curStatuses) == 0
	}, 10*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
}

func (fx *grantFixture) refreshed(spaceId string) bool {
	fx.spaceSyncStatus.mx.Lock()
	defer fx.spaceSyncStatus.mx.Unlock()
	_, ok := fx.curStatuses[spaceId]
	return ok
}

func TestSpaceStatus_GrantRequired(t *testing.T) {
	const (
		synced        = pb.EventSpace_Synced
		grantRequired = pb.EventSpace_GrantRequired
	)
	refusedFromStart := func(spaceIds ...string) func(fx *grantFixture) {
		return func(fx *grantFixture) { fx.setWrites(false, false, spaceIds...) }
	}

	t.Run("not enforced: status is as before, and no role is looked up", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, nil)
		want := &pb.EventSpaceSyncStatusUpdate{Id: grantSpace, Status: synced, Network: pb.EventSpace_Anytype}

		// when
		fx.grants.Fire(t)
		fx.settle(t)
		got, _, err := fx.SpaceStatus(grantSpace)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, []pb.EventSpaceStatus{synced}, fx.broadcasts(grantSpace))
		assert.Empty(t, fx.broadcasts(grantTech), "a pass of the grants refreshes nothing while nothing is refused")
		assert.Zero(t, fx.roleLookups(grantSpace))
	})

	t.Run("refused, writer space: GrantRequired with error Null", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, refusedFromStart(grantSpace))
		want := pb.EventSpaceSyncStatusUpdate{
			Id:      grantSpace,
			Status:  grantRequired,
			Network: pb.EventSpace_Anytype,
			Error:   pb.EventSpace_Null,
		}

		// when
		fx.waitBroadcasts(t, grantSpace, grantRequired)

		// then
		assert.Equal(t, []pb.EventSpaceSyncStatusUpdate{want}, fx.events(grantSpace, toEveryone))
	})

	t.Run("refused, a grant-locked member space: GrantRequired, not hidden", func(t *testing.T) {
		// given: the coordinator has refused, and the role of the account can write. The
		// role lookup answers by the ACL alone, so the lock does not hide the status
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			fx.setWrites(false, false, grantSpace)
			fx.grants.SetRefused(authproto.Permission_SyncWrite, grantSpace, true)
		})

		// then
		fx.waitBroadcasts(t, grantSpace, grantRequired)
	})

	t.Run("a lapsed receipt: GrantRequired", func(t *testing.T) {
		// given: the receipt ended without a renewal, which is no refusal
		fx := newGrantFixture(t, []string{grantSpace}, refusedFromStart(grantSpace))

		// then
		fx.waitBroadcasts(t, grantSpace, grantRequired)
		assert.False(t, fx.grants.Refused(authproto.Permission_SyncWrite, grantSpace))
	})

	t.Run("only file writes refused: GrantRequired", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			fx.setWrites(true, false, grantSpace)
		})

		// then
		fx.waitBroadcasts(t, grantSpace, grantRequired)
	})

	t.Run("only sync writes refused: GrantRequired", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			fx.setWrites(false, true, grantSpace)
		})

		// then
		fx.waitBroadcasts(t, grantSpace, grantRequired)
	})

	t.Run("refused, read-only space: the status is hidden", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			fx.setWrites(false, false, grantSpace)
			fx.setRole(grantSpace, role{readOnly: true})
		})

		// when
		fx.waitBroadcasts(t, grantSpace, synced)
		got, _, err := fx.SpaceStatus(grantSpace)

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, got.Status)
	})

	t.Run("refused, the role lookup fails: the last known answer is used", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			known role
			want  pb.EventSpaceStatus
		}{
			{"a writer", role{}, grantRequired},
			{"a reader", role{readOnly: true}, synced},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given: the role was read once
				fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
					fx.setWrites(false, false, grantSpace)
					fx.setRole(grantSpace, tc.known)
				})
				fx.waitBroadcasts(t, grantSpace, tc.want)
				fx.setRole(grantSpace, role{err: errStillLoading})
				lookups := fx.roleLookups(grantSpace)

				// when
				got, _, err := fx.SpaceStatus(grantSpace)

				// then
				require.NoError(t, err)
				assert.Equal(t, tc.want, got.Status)
				assert.Greater(t, fx.roleLookups(grantSpace), lookups)
			})
		}
	})

	t.Run("refused, a loading space with no known answer: hidden, and asked again at its next refresh", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			fx.setWrites(false, false, grantSpace)
			fx.setRole(grantSpace, role{err: errStillLoading})
		})
		fx.waitBroadcasts(t, grantSpace, synced)
		fx.settle(t)
		lookups := fx.roleLookups(grantSpace)
		require.False(t, fx.refreshed(grantSpace), "the component does not put a space back by itself")
		time.Sleep(50 * time.Millisecond)
		require.Equal(t, lookups, fx.roleLookups(grantSpace), "a space that cannot answer is not asked in a loop")

		// when: the load ends, and the next node round refreshes the space
		fx.setRole(grantSpace, role{})
		fx.Refresh(grantSpace)

		// then
		fx.waitBroadcasts(t, grantSpace, synced, grantRequired)
	})

	t.Run("a space removed between refresh and lookup is not refreshed again and its kept answer is dropped", func(t *testing.T) {
		// given: a writer space whose role is known
		fx := newGrantFixture(t, []string{grantSpace}, refusedFromStart(grantSpace))
		fx.waitBroadcasts(t, grantSpace, grantRequired)

		// when
		fx.setRole(grantSpace, role{removed: true, err: errStillLoading})
		fx.Refresh(grantSpace)

		// then: without the kept answer the status is hidden
		fx.waitBroadcasts(t, grantSpace, grantRequired, synced)
		fx.settle(t)
		lookups := fx.roleLookups(grantSpace)
		fx.spaceSyncStatus.mx.Lock()
		_, kept := fx.readOnly[grantSpace]
		fx.spaceSyncStatus.mx.Unlock()
		assert.False(t, kept)
		assert.False(t, fx.refreshed(grantSpace))
		time.Sleep(50 * time.Millisecond)
		assert.Equal(t, lookups, fx.roleLookups(grantSpace))
	})

	t.Run("refused: the tech space shows GrantRequired", func(t *testing.T) {
		// given: the tech space is not among the loaded spaces
		fx := newGrantFixture(t, []string{grantSpace}, refusedFromStart(grantSpace, grantTech))

		// then: the pass of the grants refreshed it
		fx.waitBroadcasts(t, grantTech, grantRequired)
	})

	t.Run("a grants change refreshes every loaded space, both ways", func(t *testing.T) {
		// given
		spaces := []string{grantSpace, "space2"}
		fx := newGrantFixture(t, spaces, refusedFromStart(grantSpace, "space2", grantTech))
		for _, spaceId := range append(spaces, grantTech) {
			fx.waitBroadcasts(t, spaceId, grantRequired)
		}

		// when: a grant arrives
		fx.setWrites(true, true, grantSpace, "space2", grantTech)
		fx.grants.Fire(t)

		// then
		for _, spaceId := range append(spaces, grantTech) {
			fx.waitBroadcasts(t, spaceId, grantRequired, synced)
		}

		// when: it ends
		fx.setWrites(false, false, grantSpace, "space2", grantTech)
		fx.grants.Fire(t)

		// then
		for _, spaceId := range append(spaces, grantTech) {
			fx.waitBroadcasts(t, spaceId, grantRequired, synced, grantRequired)
		}
	})

	t.Run("local only: a pass of the grants refreshes nothing", func(t *testing.T) {
		// given: no receipt client runs in this mode; whatever the grants say is not asked
		fx := newGrantFixture(t, []string{grantSpace}, refusedFromStart(grantSpace, grantTech), pb.RpcAccount_LocalOnly)

		// when
		fx.grants.Fire(t)
		fx.settle(t)

		// then
		assert.Equal(t, []pb.EventSpaceStatus{pb.EventSpace_Offline}, fx.broadcasts(grantSpace))
		assert.Empty(t, fx.broadcasts(grantTech))
		assert.False(t, fx.refreshed(grantTech))
	})

	t.Run("the grant returns while a refused status is being computed: the status does not stay GrantRequired", func(t *testing.T) {
		// given: everyone was told the space is in sync
		fx := newGrantFixture(t, []string{grantSpace}, nil)
		fx.waitBroadcasts(t, grantSpace, synced)
		fx.mu.Lock()
		fx.duringRoleLookup = func() {
			// the worker has read the refusal and asks for the role: the grant returns,
			// and its pass finds a space that is writable and was last told in sync. An
			// object is reported missing too, so that the status that follows differs
			// from the last one: a status that is only dropped would send nothing
			fx.setWrites(true, true, grantSpace)
			fx.UpdateMissingIds(grantSpace, []string{"missing"})
			assert.True(t, fx.grants.FireWithin(10*time.Second), "no pass of the grants")
		}
		fx.mu.Unlock()
		want := pb.EventSpaceSyncStatusUpdate{
			Id: grantSpace, Status: pb.EventSpace_Syncing, Network: pb.EventSpace_Anytype, SyncingObjectsCounter: 1,
		}

		// when: a refusal queues the refresh in which that happens
		fx.setWrites(false, false, grantSpace)
		fx.grants.Notify()

		// then: the status is computed again from what is true now, and what was
		// computed from the refusal is never sent
		fx.waitBroadcasts(t, grantSpace, synced, pb.EventSpace_Syncing)
		fx.settle(t)
		got := fx.events(grantSpace, toEveryone)
		require.Len(t, got, 2)
		assert.Equal(t, want, got[1])
	})

	t.Run("a pass of the grants during the node usage lookup discards nothing", func(t *testing.T) {
		// given: a refused space, where the receipt client tells of every answer of the
		// coordinator, and a node usage lookup that waits for the file node
		fx := newGrantFixture(t, []string{grantSpace}, refusedFromStart(grantSpace))
		fx.waitBroadcasts(t, grantSpace, grantRequired)
		fx.settle(t)
		fx.mu.Lock()
		lookups := fx.nodeUsageCalls
		fx.duringNodeUsage = func() {
			// the changed input comes with this lookup: no compute that began earlier
			// can make the event this test waits for
			fx.UpdateMissingIds(grantSpace, []string{"missing"})
			assert.True(t, fx.grants.FireWithin(10*time.Second), "no pass of the grants")
		}
		fx.mu.Unlock()

		// when: that pass queues the space again, as every pass does for a refused space
		fx.Refresh(grantSpace)

		// then: the status whose slow part straddled the pass is sent, by the compute
		// that made it
		require.Eventually(t, func() bool { return len(fx.events(grantSpace, toEveryone)) == 2 }, 10*time.Second, time.Millisecond)
		fx.mu.Lock()
		atBroadcast := fx.sent[len(fx.sent)-1].usageLookups
		fx.mu.Unlock()
		assert.Equal(t, lookups+1, atBroadcast, "the status was computed more than once before it was sent")
		assert.Equal(t, int64(1), fx.events(grantSpace, toEveryone)[1].SyncingObjectsCounter)
	})

	t.Run("only one space is refused: that space alone is told, and the account is not", func(t *testing.T) {
		// given: the account and the other space stay writable throughout
		const other = "space2"
		fx := newGrantFixture(t, []string{grantSpace, other}, nil)
		fx.waitBroadcasts(t, grantSpace, synced)
		fx.waitBroadcasts(t, other, synced)
		status := func(spaceId string) pb.EventSpaceStatus {
			got, _, err := fx.SpaceStatus(spaceId)
			require.NoError(t, err)
			return got.Status
		}

		// when: a node refuses the writes to one space
		fx.grants.SetWritable(authproto.Permission_SyncWrite, grantSpace, false)
		fx.grants.Fire(t)

		// then
		fx.waitBroadcasts(t, grantSpace, synced, grantRequired)
		assert.Equal(t, grantRequired, status(grantSpace))
		assert.Equal(t, synced, status(other))

		// when: it takes them again
		fx.grants.SetWritable(authproto.Permission_SyncWrite, grantSpace, true)
		fx.grants.Fire(t)

		// then
		fx.waitBroadcasts(t, grantSpace, synced, grantRequired, synced)
		fx.settle(t)
		assert.Equal(t, synced, status(grantSpace))
		assert.Equal(t, []pb.EventSpaceStatus{synced}, fx.broadcasts(other))
		assert.Empty(t, fx.broadcasts(grantTech))
		fx.mu.Lock()
		defer fx.mu.Unlock()
		assert.Equal(t, []pb.EventAccountSyncGrantsUpdate{{SyncWrite: true, FileWrite: true}}, fx.accountEvents)
	})

	t.Run("SpaceStatus reports the same value", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, refusedFromStart(grantSpace))
		fx.waitBroadcasts(t, grantSpace, grantRequired)
		broadcast := fx.events(grantSpace, toEveryone)[0]

		// when
		got, _, err := fx.SpaceStatus(grantSpace)

		// then
		require.NoError(t, err)
		assert.Equal(t, broadcast, *got)
	})
}

func TestSpaceStatus_WithheldObjects(t *testing.T) {
	const (
		synced        = pb.EventSpace_Synced
		syncing       = pb.EventSpace_Syncing
		grantRequired = pb.EventSpace_GrantRequired
	)
	const withheldId = "withheld1"
	withStatus := func(status domain.ObjectSyncStatus, syncError domain.SyncError) objectstore.TestObject {
		object := genObject(status, grantSpace)
		object[bundle.RelationKeyId] = domain.String(withheldId)
		object[bundle.RelationKeySyncError] = domain.Int64(int64(syncError))
		return object
	}
	// withWithheld starts refused, with one withheld object
	withWithheld := func(t *testing.T, readOnly bool) func(fx *grantFixture) {
		return func(fx *grantFixture) {
			fx.setWrites(false, false, grantSpace)
			fx.setRole(grantSpace, role{readOnly: readOnly})
			fx.objectStore.AddObjects(t, grantSpace, []objectstore.TestObject{
				withStatus(domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired),
			})
		}
	}
	spaceStatus := func(t *testing.T, fx *grantFixture) *pb.EventSpaceSyncStatusUpdate {
		got, _, err := fx.SpaceStatus(grantSpace)
		require.NoError(t, err)
		return got
	}

	t.Run("a grant: the withheld object counts as syncing, so no Synced comes before the round", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, withWithheld(t, false))
		fx.waitBroadcasts(t, grantSpace, grantRequired)

		// when: the grant comes, and no round has turned the object Syncing yet
		fx.setWrites(true, true, grantSpace)
		fx.grants.Fire(t)

		// then
		fx.waitBroadcasts(t, grantSpace, grantRequired, syncing)
		fx.settle(t)
		assert.Equal(t, []pb.EventSpaceStatus{grantRequired, syncing}, fx.broadcasts(grantSpace))
		assert.Equal(t, int64(1), fx.events(grantSpace, toEveryone)[1].SyncingObjectsCounter)
		got, _, err := fx.SpaceStatus(grantSpace)
		require.NoError(t, err)
		assert.Equal(t, syncing, got.Status)
		assert.Equal(t, int64(1), got.SyncingObjectsCounter)
	})

	t.Run("refused, read-only space: the withheld object is not counted", func(t *testing.T) {
		// given: the status is hidden, and shows what it showed before
		fx := newGrantFixture(t, []string{grantSpace}, withWithheld(t, true))

		// then
		fx.waitBroadcasts(t, grantSpace, synced)
		got := spaceStatus(t, fx)
		assert.Equal(t, synced, got.Status)
		assert.Zero(t, got.SyncingObjectsCounter)
	})

	t.Run("an object that turns from withheld to syncing while SpaceStatus reads is counted", func(t *testing.T) {
		// given: the grant is in, and no round has turned the object Syncing yet
		fx := newGrantFixture(t, []string{grantSpace}, withWithheld(t, false))
		fx.waitBroadcasts(t, grantSpace, grantRequired)
		fx.setWrites(true, true, grantSpace)
		fx.grants.Fire(t)
		fx.waitBroadcasts(t, grantSpace, grantRequired, syncing)
		fx.settle(t)

		// when: the round turns it Syncing once the status has looked at the grants
		fx.grants.AfterNextCanWrite(func() {
			fx.objectStore.AddObjects(t, grantSpace, []objectstore.TestObject{withStatus(domain.ObjectSyncStatusSyncing, domain.SyncErrorNull)})
		})
		got := spaceStatus(t, fx)

		// then
		assert.Equal(t, syncing, got.Status)
		assert.Equal(t, int64(1), got.SyncingObjectsCounter)
	})

	t.Run("a grant while SpaceStatus reads: the status and the count are of one moment", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, withWithheld(t, false))
		fx.waitBroadcasts(t, grantSpace, grantRequired)
		fx.settle(t)

		// when: the grant comes once the status has looked at the grants
		fx.grants.AfterNextCanWrite(func() { fx.setWrites(true, true, grantSpace) })
		got := spaceStatus(t, fx)

		// then: refused as it was looked at, never Synced with the withheld object left out
		assert.Equal(t, grantRequired, got.Status)
		assert.Zero(t, got.SyncingObjectsCounter)
	})

	t.Run("a withheld object that is also missing counts once", func(t *testing.T) {
		// given: the last round reported the object missing; it came from another device since
		fx := newGrantFixture(t, []string{grantSpace}, withWithheld(t, false))
		fx.waitBroadcasts(t, grantSpace, grantRequired)
		fx.UpdateMissingIds(grantSpace, []string{withheldId})

		// when
		fx.setWrites(true, true, grantSpace)
		fx.grants.Fire(t)

		// then
		fx.waitBroadcasts(t, grantSpace, grantRequired, syncing)
		fx.settle(t)
		assert.Equal(t, int64(1), fx.events(grantSpace, toEveryone)[1].SyncingObjectsCounter)
		assert.Equal(t, int64(1), spaceStatus(t, fx).SyncingObjectsCounter)
	})

	t.Run("a grant while the node cannot be reached: the count is refreshed under Offline", func(t *testing.T) {
		// given: Offline hides the refusal
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			withWithheld(t, false)(fx)
			fx.offline[grantSpace] = true
		})
		fx.waitBroadcasts(t, grantSpace, pb.EventSpace_Offline)
		fx.settle(t)

		// when
		fx.setWrites(true, true, grantSpace)
		fx.grants.Fire(t)

		// then
		fx.waitBroadcasts(t, grantSpace, pb.EventSpace_Offline, pb.EventSpace_Offline)
		assert.Equal(t, int64(1), fx.events(grantSpace, toEveryone)[1].SyncingObjectsCounter)
	})
}

func TestSpaceStatus_GrantRequiredSessions(t *testing.T) {
	const (
		synced        = pb.EventSpace_Synced
		grantRequired = pb.EventSpace_GrantRequired
		session       = "token1"
	)
	statuses := func(events []pb.EventSpaceSyncStatusUpdate) []pb.EventSpaceStatus {
		var res []pb.EventSpaceStatus
		for _, event := range events {
			res = append(res, event.Status)
		}
		return res
	}

	t.Run("a session joins while nothing changed: no broadcast", func(t *testing.T) {
		for _, refused := range []bool{false, true} {
			// given
			fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
				fx.setWrites(!refused, !refused, grantSpace)
			})
			want := synced
			if refused {
				want = grantRequired
			}
			fx.waitBroadcasts(t, grantSpace, want)

			// when
			fx.session.RunHooks(mockSessionContext{session})
			fx.settle(t)

			// then
			assert.Equal(t, []pb.EventSpaceStatus{want}, fx.broadcasts(grantSpace))
			assert.Equal(t, []pb.EventSpaceStatus{want, want}, statuses(fx.events(grantSpace, session)))
		}
	})

	t.Run("not enforced: a session joins during a counter change, and the other sessions get no broadcast from it", func(t *testing.T) {
		// given: an object the node holds was reported missing, and no refresh came yet
		fx := newGrantFixture(t, []string{grantSpace}, nil)
		fx.waitBroadcasts(t, grantSpace, synced)
		fx.UpdateMissingIds(grantSpace, []string{"missing"})

		// when
		fx.session.RunHooks(mockSessionContext{session})
		fx.settle(t)

		// then: the session has the newer value, nobody else got anything
		assert.Equal(t, []pb.EventSpaceStatus{synced}, fx.broadcasts(grantSpace))
		got := fx.events(grantSpace, session)
		require.Len(t, got, 2)
		assert.Equal(t, int64(1), got[1].SyncingObjectsCounter)
		assert.False(t, fx.refreshed(grantSpace))
	})

	t.Run("writable broadcast → receipt end → a session joins → renewal: the session ends writable", func(t *testing.T) {
		// given: everyone was told the space is in sync; then the receipt ends, and its
		// renewal is being fetched: the answer has changed, and no pass has run
		fx := newGrantFixture(t, []string{grantSpace}, nil)
		fx.waitBroadcasts(t, grantSpace, synced)
		fx.setWrites(false, false, grantSpace)

		// when: a session joins in that window, and then the renewal arrives
		fx.session.RunHooks(mockSessionContext{session})
		fx.settle(t)
		fx.setWrites(true, true, grantSpace)
		fx.grants.Fire(t)
		fx.settle(t)

		// then
		got := statuses(fx.events(grantSpace, session))
		require.NotEmpty(t, got)
		assert.Contains(t, got, grantRequired)
		assert.Equal(t, synced, got[len(got)-1], "what the session saw: %v", got)
	})

	t.Run("refused broadcast → the grant is in before its pass → a session joins: everybody is told", func(t *testing.T) {
		// given
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			fx.setWrites(false, false, grantSpace)
		})
		fx.waitBroadcasts(t, grantSpace, grantRequired)
		// the refresh the first pass of the grants has queued is over
		fx.settle(t)
		fx.setWrites(true, true, grantSpace)

		// when
		fx.session.RunHooks(mockSessionContext{session})

		// then: with no pass of the grants
		fx.waitBroadcasts(t, grantSpace, grantRequired, synced)
	})

	t.Run("refused, five spaces still loading: a new session's statuses arrive without waiting", func(t *testing.T) {
		// given
		spaces := []string{"s1", "s2", "s3", "s4", "s5"}
		fx := newGrantFixture(t, spaces, func(fx *grantFixture) {
			fx.setWrites(false, false, spaces...)
			for _, spaceId := range spaces {
				fx.setRole(spaceId, role{err: errStillLoading})
			}
		})
		done := make(chan struct{})

		// when
		go func() {
			defer close(done)
			fx.session.RunHooks(mockSessionContext{session})
		}()

		// then
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("the hook of a new session waits for the spaces")
		}
		for _, spaceId := range spaces {
			got := fx.events(spaceId, session)
			require.NotEmpty(t, got)
			assert.Equal(t, synced, got[len(got)-1].Status)
		}
	})

	t.Run("a grant broadcast between a session's compute and its send: the session still ends on the current value", func(t *testing.T) {
		// given: a refused space, and a session whose status is being computed
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			fx.setWrites(false, false, grantSpace)
		})
		fx.waitBroadcasts(t, grantSpace, grantRequired)
		fx.settle(t)
		fx.mu.Lock()
		fx.duringRoleLookup = func() {
			// the session's compute has read the grants: now the grant arrives and is
			// broadcast, before the session is sent what was computed
			fx.setWrites(true, true, grantSpace)
			fx.updateSpaceSyncStatus(grantSpace)
		}
		fx.mu.Unlock()

		// when
		fx.session.RunHooks(mockSessionContext{session})

		// then: the older value was computed and sent, and does not stay the session's last
		got := statuses(fx.events(grantSpace, session))
		assert.Equal(t, []pb.EventSpaceStatus{grantRequired, synced, grantRequired, synced}, got)
		fx.spaceSyncStatus.mx.Lock()
		last := fx.lastSentEvents[grantSpace]
		fx.spaceSyncStatus.mx.Unlock()
		assert.Equal(t, synced, last.Status)
	})

	t.Run("two broadcasts overtake a session's status: the session ends on what everybody has", func(t *testing.T) {
		// given: a refused space, and a session whose status is being computed
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			fx.setWrites(false, false, grantSpace)
		})
		fx.waitBroadcasts(t, grantSpace, grantRequired)
		fx.settle(t)
		second := make(chan struct{})
		fx.mu.Lock()
		// the first broadcast overtakes the compute of the session's status
		fx.duringRoleLookup = func() {
			fx.setWrites(true, true, grantSpace)
			fx.updateSpaceSyncStatus(grantSpace)
		}
		// the second one comes when the session is about to be sent the first. While the
		// hook holds the send mutex the broadcast has to wait for it, so it runs beside;
		// if the mutex is free the broadcast goes out here and now, before the send
		fx.beforeSessionSend = func(n int) {
			if n != 2 {
				return
			}
			fx.setWrites(false, false, grantSpace)
			if fx.sendMx.TryLock() {
				fx.sendMx.Unlock()
				fx.updateSpaceSyncStatus(grantSpace)
				close(second)
				return
			}
			go func() {
				defer close(second)
				fx.updateSpaceSyncStatus(grantSpace)
			}()
		}
		fx.mu.Unlock()

		// when
		fx.session.RunHooks(mockSessionContext{session})
		select {
		case <-second:
		case <-time.After(10 * time.Second):
			t.Fatal("the second broadcast did not end")
		}

		// then
		fx.spaceSyncStatus.mx.Lock()
		last := fx.lastSentEvents[grantSpace]
		fx.spaceSyncStatus.mx.Unlock()
		got := fx.events(grantSpace, session)
		assert.Equal(t, last, got[len(got)-1], "what the session saw: %v", statuses(got))
		assert.Equal(t, grantRequired, last.Status)
	})

	t.Run("a new session, the periodic update and SpaceStatus at once", func(t *testing.T) {
		// given: run with -race
		fx := newGrantFixture(t, []string{grantSpace}, func(fx *grantFixture) {
			fx.setWrites(false, false, grantSpace)
		})
		var wg sync.WaitGroup
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		run := func(fn func()) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					fn()
				}
			}()
		}

		// when
		run(func() { fx.session.RunHooks(mockSessionContext{session}) })
		run(func() { fx.Refresh(grantSpace); time.Sleep(time.Millisecond) })
		run(func() {
			_, _, err := fx.SpaceStatus(grantSpace)
			assert.NoError(t, err)
		})
		run(func() {
			writable := time.Now().UnixMilli()%2 == 0
			fx.setWrites(writable, writable, grantSpace)
			fx.setRole(grantSpace, role{err: errStillLoading, removed: writable})
			fx.grants.Notify()
		})
		wg.Wait()

		// then: the last word is the current one
		fx.setWrites(false, false, grantSpace)
		fx.setRole(grantSpace, role{})
		fx.grants.Fire(t)
		require.Eventually(t, func() bool {
			got := fx.broadcasts(grantSpace)
			return len(got) > 0 && got[len(got)-1] == grantRequired
		}, 10*time.Second, time.Millisecond)
	})
}

func TestMakeSyncEvent_GrantRequiredPriority(t *testing.T) {
	base := func() syncParams {
		return syncParams{
			bytesLeftPercentage: 1,
			connectionStatus:    nodestatus.Online,
			compatibility:       nodeconf.NetworkCompatibilityStatusOk,
			grantRequired:       true,
		}
	}
	for _, tc := range []struct {
		name       string
		change     func(params *syncParams)
		wantStatus pb.EventSpaceStatus
		wantError  pb.EventSpaceSyncError
	}{
		{"alone", func(*syncParams) {}, pb.EventSpace_GrantRequired, pb.EventSpace_Null},
		{"and syncing: GrantRequired wins", func(p *syncParams) { p.objectsSyncingCount = 3 }, pb.EventSpace_GrantRequired, pb.EventSpace_Null},
		{"and storage nearly full: GrantRequired wins", func(p *syncParams) { p.bytesLeftPercentage = 0.01 }, pb.EventSpace_GrantRequired, pb.EventSpace_Null},
		{"and offline: offline wins", func(p *syncParams) { p.connectionStatus = nodestatus.ConnectionError }, pb.EventSpace_Offline, pb.EventSpace_NetworkError},
		{"and incompatible: that wins", func(p *syncParams) { p.compatibility = nodeconf.NetworkCompatibilityStatusIncompatible }, pb.EventSpace_Error, pb.EventSpace_IncompatibleVersion},
		{"and needs update: that wins", func(p *syncParams) { p.compatibility = nodeconf.NetworkCompatibilityStatusNeedsUpdate }, pb.EventSpace_NetworkNeedsUpdate, pb.EventSpace_Null},
	} {
		t.Run("refused "+tc.name, func(t *testing.T) {
			// given
			fx := newGrantFixture(t, nil, nil)
			params := base()
			tc.change(&params)

			// when
			got := fx.makeSyncEvent(grantSpace, params)

			// then
			assert.Equal(t, tc.wantStatus, got.Status)
			assert.Equal(t, tc.wantError, got.Error)
			assert.Equal(t, int64(params.objectsSyncingCount), got.SyncingObjectsCounter)
		})
	}
}
