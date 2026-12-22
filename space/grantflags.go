package space

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/anyproto/any-sync/auth/authproto"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/participants"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/space/internal/components/aclobjectmanager"
)

type grantFlagDeps struct {
	// refusedAnywhere reports whether the coordinator refuses the account's sync writes to
	// any space at all; refused, whether it refuses them to one space
	refusedAnywhere func() bool
	refused         func(spaceId string) bool
	// open returns the write of the flag on the record of the account's own participant
	// of a space, bound to the index of the space as it is open now; opened is false for
	// a space with no open index, and none is made (ObjectStore.OpenedSpaceIndex). The
	// write sets the flag or takes it off: it never sets it on a record whose role is
	// not Writer or Admin, and after a nil error for required false the record has no
	// flag (participants.SetWriteGrantRequired)
	open func(spaceId string) (write func(required bool) error, opened bool)
	// loadMark reads the persisted mark of the account, the spaces whose record may carry
	// a flag; saveMark replaces it
	loadMark func() ([]string, error)
	saveMark func(spaceIds []string) error
}

// errSpaceIndexGone says that a space has no open index: it is not loaded any more, or
// its index is being opened.
var errSpaceIndexGone = errors.New("the index of the space is not open")

// grantFlags is the only writer of the flag on the account's own participant of a space,
// participantWriteGrantRequired, which tells the apps that this device makes no changes in
// the space until the account has a write grant. It is one goroutine, and it is
// level-triggered: a pass follows every pass of the grants and every processing of the
// ACL of a loaded space (the load of a space ends with one), and it makes the records say
// what the ACLs and the grants say now.
//
// It asks no space and no controller. The processing of an ACL hands over what the verdict
// needs of that ACL (whether the role of the account can be locked), read under the lock
// of the ACL; the writer keeps the latest of it per space, in memory, and decides from
// that and from the receipt. So a space is known to the writer from the moment its ACL
// was processed, whether the service shows it as loaded yet or not, and nothing has to be
// waited for or looked at again later.
//
// It touches only spaces whose ACL was processed in this run. The mark of the account is
// the persisted list of the spaces whose record may carry a flag: a space is put into it
// before its flag is set, and taken out only when no lock is wanted and its record was
// read and left without a flag. Both happen here, so no flag is written while a space is
// taken out. A space of the mark whose ACL was not processed yet stays in it and is seen
// to when it loads.
//
// An account that was never refused pays one read of the mark per run: while nothing is
// refused and the mark is empty, a pass reads no record and writes nothing; what the ACLs
// handed over is kept in memory, a boolean per space.
type grantFlags struct {
	grantFlagDeps
	wake chan struct{}
	// done is closed when the writer ends; nil until start
	done chan struct{}
	// passes counts the passes that are over
	passes atomic.Uint64
	// asked counts the calls of notify, served says up to which of them a pass that is
	// over has run: the writer has nothing to do and nothing under way exactly while they
	// are equal (see serve)
	asked, served atomic.Uint64

	// mu guards mark, the mark of the account as it is persisted, and markRead, which
	// says that it was read in this run. Only the writer changes the mark. It is held
	// across the read of the mark from the store
	mu       sync.Mutex
	mark     []string
	markRead bool

	// rolesMu guards lockableRoles, and nothing else: it is taken under the lock of an
	// ACL, and is never held across anything that waits. lockableRoles has, per space
	// whose ACL was processed in this run, whether the role of the account can be locked
	rolesMu       sync.Mutex
	lockableRoles map[string]bool
}

func newGrantFlags(deps grantFlagDeps) *grantFlags {
	return &grantFlags{grantFlagDeps: deps, wake: make(chan struct{}, 1), lockableRoles: map[string]bool{}}
}

// notify asks for a pass and never waits: it is called on the goroutine of the grants and
// under the lock of an ACL.
func (g *grantFlags) notify() {
	g.asked.Add(1)
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// start runs the writer until ctx ends. Its first pass needs no signal.
func (g *grantFlags) start(ctx context.Context) {
	g.done = make(chan struct{})
	g.notify()
	go func() {
		defer close(g.done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-g.wake:
				g.serve(ctx)
			}
		}
	}()
}

// serve makes passes until one that is over began after every call of notify so far. What
// a pass is to cover is read before the pass begins, and a pass is made only for a call
// that no pass covers yet: asked and served are equal exactly while the writer has nothing
// to do and nothing under way (a signal that is left of a call a pass has covered makes
// no pass).
func (g *grantFlags) serve(ctx context.Context) {
	for ctx.Err() == nil {
		upTo := g.asked.Load()
		if upTo == g.served.Load() {
			return
		}
		g.pass(ctx)
		g.served.Store(upTo)
	}
}

// wait returns when the writer has ended; its context must be done.
func (g *grantFlags) wait() {
	if g.done != nil {
		<-g.done
	}
}

// aclProcessed keeps what the ACL of a space says of the account's role, and asks for a
// pass. It is called under the lock of the ACL: it takes a lock that is held for a map
// write alone, and waits for nothing.
func (g *grantFlags) aclProcessed(spaceId string, lockableRole bool) {
	g.rolesMu.Lock()
	g.lockableRoles[spaceId] = lockableRole
	g.rolesMu.Unlock()
	g.notify()
}

// roles returns a copy of what the ACLs said so far.
func (g *grantFlags) roles() map[string]bool {
	g.rolesMu.Lock()
	defer g.rolesMu.Unlock()
	return maps.Clone(g.lockableRoles)
}

func (g *grantFlags) pass(ctx context.Context) {
	defer g.passes.Add(1)
	// the roles are read before the receipt: an ACL that is processed after this is
	// followed by a pass of its own, which reads both again
	roles := g.roles()
	marked, err := g.marked()
	if err != nil {
		log.Warn("read the mark of the write grant flags", zap.Error(err))
		return
	}
	if len(marked) == 0 && !g.refusedAnywhere() {
		// nothing is refused and no record may carry a flag: there is no space to look at
		return
	}
	spaceIds := make([]string, 0, len(roles))
	for spaceId := range roles {
		spaceIds = append(spaceIds, spaceId)
	}
	slices.Sort(spaceIds)
	for _, spaceId := range spaceIds {
		if ctx.Err() != nil {
			return
		}
		err := g.reconcile(spaceId, roles[spaceId], slices.Contains(marked, spaceId))
		switch {
		case err == nil:
		case errors.Is(err, errSpaceIndexGone):
			// the space is not loaded any more (its role is still known from its last
			// ACL): it keeps its place in the mark until it loads again
			log.Debug("set write grant required: no open index", zap.String("spaceId", spaceId))
		default:
			log.Warn("set write grant required", zap.String("spaceId", spaceId), zap.Error(err))
		}
	}
}

// reconcile makes the record of one space whose ACL was processed say what the ACL and
// the receipt say now. An error leaves the space in the mark: the next pass sees to it
// again.
func (g *grantFlags) reconcile(spaceId string, lockableRole, marked bool) error {
	locked := lockableRole && g.refused(spaceId)
	if !locked && !marked {
		// a flag is only ever set on a space of the mark: there is nothing to read
		return nil
	}
	// the index first: a space that has none (it was offloaded or deleted since its ACL
	// was processed) gets no new place in the mark, and keeps the one it has
	write, opened := g.open(spaceId)
	if !opened {
		return errSpaceIndexGone
	}
	if !marked {
		if err := g.setMarked(spaceId, true); err != nil {
			return fmt.Errorf("put the space into the mark: %w", err)
		}
	}
	if err := write(locked); err != nil {
		return fmt.Errorf("write the flag of the participant: %w", err)
	}
	if locked {
		return nil
	}
	// the record was read, and has no flag: the space leaves the mark
	if err := g.setMarked(spaceId, false); err != nil {
		return fmt.Errorf("take the space out of the mark: %w", err)
	}
	return nil
}

// marked returns the spaces of the mark, which is read from the store once per run.
func (g *grantFlags) marked() ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.markRead {
		mark, err := g.loadMark()
		if err != nil {
			return nil, err
		}
		g.mark, g.markRead = mark, true
	}
	return slices.Clone(g.mark), nil
}

// setMarked puts a space into the persisted mark or takes it out. What is kept in memory
// follows what was saved. Only the writer calls it, after marked.
func (g *grantFlags) setMarked(spaceId string, marked bool) error {
	g.mu.Lock()
	mark := slices.DeleteFunc(slices.Clone(g.mark), func(id string) bool { return id == spaceId })
	g.mu.Unlock()
	if marked {
		mark = append(mark, spaceId)
	}
	if err := g.saveMark(mark); err != nil {
		return err
	}
	g.mu.Lock()
	g.mark = mark
	g.mu.Unlock()
	return nil
}

// mayBeFlagged answers for a space that is not loaded: whether the mark has it, that is
// whether its record may carry the flag. No record is read for it. A mark that cannot be
// read says no: a space is read-only on a clear refusal alone, and a store that fails is
// none.
func (g *grantFlags) mayBeFlagged(spaceId string) bool {
	mark, err := g.marked()
	if err != nil {
		log.Warn("read the mark of the write grant flags", zap.Error(err))
		return false
	}
	return slices.Contains(mark, spaceId)
}

// neverGrantLocked is true for the spaces whose only member is the account, and for the
// marketplace: nothing about grants is asked or read for them.
func (s *service) neverGrantLocked(spaceId string) bool {
	return spaceId == s.techSpaceId || spaceId == s.personalSpaceId || spaceId == addr.AnytypeMarketplaceWorkspace
}

// ownParticipantId is the id of the record of the account's own participant of the space.
func (s *service) ownParticipantId(spaceId string) string {
	return domain.NewParticipantId(spaceId, s.accountService.Account().SignKey.GetPublic().Account())
}

func (s *service) grantLocked(spaceId string) (locked, loaded bool) {
	sp, err := s.loadedSpace(spaceId)
	if err != nil {
		return false, false
	}
	return sp.GrantLocked(), true
}

func (s *service) WriteGrantRequired(spaceId string) bool {
	if s.neverGrantLocked(spaceId) || !s.syncWritesRefused(spaceId) {
		return false
	}
	if locked, loaded := s.grantLocked(spaceId); loaded {
		return locked
	}
	// the ACL of a space that is not loaded is not at hand: while the refusal lasts, the
	// space is read-only when the mark of the flag writer has it, that is when its last
	// load locked it. No record is read and no index is opened for it; a space nobody
	// knows is in no mark.
	return s.grantFlags.mayBeFlagged(spaceId)
}

func (s *service) syncWritesRefused(spaceId string) bool {
	return s.grants.Refused(authproto.Permission_SyncWrite, spaceId)
}

// openOwnParticipantFlag returns the write of the flag to the index of a space; nothing is
// synced. The index is looked up without making one: a space that was offloaded since its
// ACL was processed has none, and its deleted index is not brought back.
func (s *service) openOwnParticipantFlag(spaceId string) (write func(required bool) error, opened bool) {
	index, opened := s.objectStore.OpenedSpaceIndex(spaceId)
	if !opened {
		return nil, false
	}
	return func(required bool) error {
		return participants.SetWriteGrantRequired(index, s.ownParticipantId(spaceId), required)
	}, true
}

var _ aclobjectmanager.AclProcessedListener = (*service)(nil)

// OnAclProcessed hands what the ACL of a loaded space says of the account's role to the
// writer of the grant flags, and wakes it (aclobjectmanager.AclProcessedListener). The
// tech space, the personal space and the marketplace are never locked: nothing is kept of
// them.
func (s *service) OnAclProcessed(spaceId string, lockableRole bool) {
	if s.grantFlags != nil && !s.neverGrantLocked(spaceId) {
		s.grantFlags.aclProcessed(spaceId, lockableRole)
	}
}
