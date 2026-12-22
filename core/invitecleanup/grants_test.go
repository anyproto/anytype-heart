package invitecleanup

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/mock_space"
	"github.com/anyproto/anytype-heart/space/techspace"
	"github.com/anyproto/anytype-heart/space/techspace/mock_techspace"
)

// fakeReads answers what CleanupSpace reads of a space, and records the order of the
// refreshes of the acl and of the rotations.
type fakeReads struct {
	mu         sync.Mutex
	acl        aclView
	candidates []inviteFile
	steps      *[]string
}

func (r *fakeReads) view() aclView {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.acl
}

func (r *fakeReads) readAcl(clientspace.Space) (aclView, error) { return r.view(), nil }

func (r *fakeReads) refreshAcl(context.Context, clientspace.Space) (aclView, error) {
	r.mu.Lock()
	*r.steps = append(*r.steps, "refresh acl")
	r.mu.Unlock()
	return r.view(), nil
}

func (r *fakeReads) readWorkspace(clientspace.Space) (workspaceView, error) {
	return workspaceView{liveCids: map[string]struct{}{}}, nil
}

func (r *fakeReads) collectCandidates(context.Context, clientspace.Space) ([]inviteFile, error) {
	return r.candidates, nil
}

// orderedRotator is the rotator stub that also notes its calls among the steps.
type orderedRotator struct {
	mu    sync.Mutex
	steps *[]string
	reads *fakeReads
	err   error
}

func (r *orderedRotator) RotateReadKey(context.Context, string, string) error {
	r.reads.mu.Lock()
	*r.steps = append(*r.steps, "rotate")
	r.reads.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// grantsFixture is the service over the real syncgrants service, with what CleanupSpace
// reads of a space answered by the test.
type grantsFixture struct {
	*fixture
	grants    *syncgrantstest.Fixture
	reads     *fakeReads
	rotator   *orderedRotator
	steps     *[]string
	certified *string
}

func newGrantsFixture(t *testing.T) *grantsFixture {
	steps, certified := &[]string{}, new(string)
	fx := &grantsFixture{fixture: newFixture(t), grants: syncgrantstest.New(t), steps: steps, certified: certified}
	fx.reads = &fakeReads{steps: steps}
	fx.rotator = &orderedRotator{steps: steps, reads: fx.reads}
	fx.service.reads = fx.reads
	fx.service.readKeyRotator = fx.rotator
	fx.service.grants = fx.grants
	fx.service.ctx, fx.service.cancel = context.WithCancel(context.Background())
	fx.service.passes = make(chan struct{}, concurrentPasses)

	// the certificate of the space lives in its view
	view := mock_techspace.NewMockSpaceView(t)
	view.EXPECT().GetInviteCleanupDone().RunAndReturn(func() string { return *certified }).Maybe()
	view.EXPECT().SetInviteCleanupDone(mock.Anything).RunAndReturn(func(covered string) error {
		*certified = covered
		return nil
	}).Maybe()
	techSpace := mock_techspace.NewMockTechSpace(t)
	techSpace.EXPECT().DoSpaceView(mock.Anything, testSpaceId, mock.Anything).
		RunAndReturn(func(_ context.Context, _ string, apply func(techspace.SpaceView) error) error { return apply(view) }).Maybe()
	spaceService := fx.service.spaceService.(*mock_space.MockService)
	spaceService.EXPECT().TechSpace().Return(&clientspace.TechSpace{TechSpace: techSpace}).Maybe()
	spaceService.EXPECT().Get(mock.Anything, testSpaceId).Return(fx.space, nil).Maybe()

	t.Cleanup(func() { require.NoError(t, fx.service.Close(context.Background())) })
	return fx
}

func (fx *grantsFixture) refuse() {
	fx.grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
}

func (fx *grantsFixture) stepsTaken() []string {
	fx.reads.mu.Lock()
	defer fx.reads.mu.Unlock()
	return append([]string(nil), *fx.steps...)
}

// needsRotation is an acl of the owner with a retired invite whose read key is still current.
func needsRotation() aclView {
	return aclView{isOwner: true, lastRevocation: "revoke1", head: "head1", needsReadKeyRotation: true}
}

func TestCleanupSpace_Grants(t *testing.T) {
	ctx := context.Background()

	t.Run("refused: a revoked invite that needs no rotation is still deleted on the coordinator, and the space certified", func(t *testing.T) {
		// given: deleting needs no grant
		fx := newGrantsFixture(t)
		fx.refuse()
		key := newInviteKey(t)
		acl := revokedAcl(key)
		acl.lastRevocation, acl.head = "revoke1", "head1"
		fx.reads.acl = acl
		fx.reads.candidates = []inviteFile{fx.storedInvite(t, key, key.payload())}
		fx.noFileObjects()
		fx.coordinator.EXPECT().AclDeleteInvite(gomock.Any(), testSpaceId, gomock.Any()).Return(nil)

		// when
		err := fx.CleanupSpace(ctx, fx.space)

		// then
		require.NoError(t, err)
		assert.Equal(t, "revoke1", *fx.certified)
		assert.Equal(t, []string{"refresh acl"}, fx.stepsTaken())
	})
	t.Run("not enforced: the rotation runs in the pass, after the acl was refreshed", func(t *testing.T) {
		// given
		fx := newGrantsFixture(t)
		fx.reads.acl = needsRotation()

		// when
		err := fx.CleanupSpace(ctx, fx.space)

		// then
		require.NoError(t, err)
		assert.Equal(t, []string{"refresh acl", "rotate"}, fx.stepsTaken())
		assert.Empty(t, *fx.certified, "nothing is certified in the pass of a rotation")
	})
	t.Run("refused: the rotation is not attempted and the pass says that it waits; after the grant the next pass refreshes the acl and rotates", func(t *testing.T) {
		// given
		fx := newGrantsFixture(t)
		fx.refuse()
		fx.reads.acl = needsRotation()

		// when
		err := fx.CleanupSpace(ctx, fx.space)

		// then
		require.ErrorIs(t, err, ErrWaitsForWriteGrant)
		assert.Equal(t, []string{"refresh acl"}, fx.stepsTaken())
		assert.Empty(t, *fx.certified)

		// when: the grant, and the pass its caller runs then
		fx.grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, true)
		err = fx.CleanupSpace(ctx, fx.space)

		// then
		require.NoError(t, err)
		assert.Equal(t, []string{"refresh acl", "refresh acl", "rotate"}, fx.stepsTaken())
	})
	t.Run("the node denies the rotation: the pass says that it waits", func(t *testing.T) {
		// given: the receipt client takes the space for writable
		fx := newGrantsFixture(t)
		fx.reads.acl = needsRotation()
		fx.rotator.err = fmt.Errorf("acl service error: %w", auth.ErrGrantRequired)

		// when
		err := fx.CleanupSpace(ctx, fx.space)

		// then
		require.ErrorIs(t, err, ErrWaitsForWriteGrant)
		assert.Equal(t, []string{"refresh acl", "rotate"}, fx.stepsTaken())
	})
	t.Run("a rotation that fails for another reason, or finds the acl moved, ends the pass as before", func(t *testing.T) {
		for _, rotateErr := range []error{errors.New("the node is busy"), ErrAclHeadChanged} {
			// given
			fx := newGrantsFixture(t)
			fx.reads.acl = needsRotation()
			fx.rotator.err = rotateErr

			// when, then: the next load of the space is its next pass
			require.NoError(t, fx.CleanupSpace(ctx, fx.space))
		}
	})
	t.Run("the error of a waiting pass is found by its method, also when it is wrapped", func(t *testing.T) {
		// the space components cannot import this package
		var waits interface{ WaitsForWriteGrant() bool }
		require.ErrorAs(t, fmt.Errorf("cleanup: %w", ErrWaitsForWriteGrant), &waits)
		assert.True(t, waits.WaitsForWriteGrant())
	})
}

func TestRotateReadKey_Grants(t *testing.T) {
	ctx := context.Background()
	t.Run("without the grants component the rotation runs, against the head it was decided on", func(t *testing.T) {
		// given
		fx := newFixture(t)

		// when
		fx.rotateReadKey(ctx, testSpaceId, "head1")

		// then
		assert.Equal(t, []string{"head1"}, fx.rotator.calls)
	})
	t.Run("another space is refused, or only the file writes: the rotation runs", func(t *testing.T) {
		// given
		fx := newFixture(t)
		grants := syncgrantstest.New(t)
		grants.SetWritable(authproto.Permission_SyncWrite, "another space", false)
		grants.SetWritable(authproto.Permission_FileWrite, testSpaceId, false)
		fx.grants = grants

		// when
		fx.rotateReadKey(ctx, testSpaceId, "head1")

		// then
		assert.Equal(t, []string{"head1"}, fx.rotator.calls)
	})
}
