package block

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/object/objectcreator"
	"github.com/anyproto/anytype-heart/core/block/object/objectcreator/mock_objectcreator"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/mock_space"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// pageTypeUniqueKey is the raw unique key form ("ot-page") accepted by
// CreateLinkToTheNewObject.
var pageTypeUniqueKey = domain.MustUniqueKey(coresb.SmartBlockTypeObjectType, "page").Marshal()

func TestService_CreateLinkToTheNewObject_BakesCreatedInContextIntoInitialDetails(t *testing.T) {
	// given
	const (
		spaceId  = "space1"
		parentId = "parentPage"
	)
	creator := mock_objectcreator.NewMockService(t)
	svc := &Service{objectCreator: creator}
	sctx := session.NewContext()

	stop := errors.New("stop before link block creation")

	var captured objectcreator.CreateObjectRequest
	creator.EXPECT().
		CreateObject(mock.Anything, spaceId, mock.Anything).
		RunAndReturn(func(_ context.Context, _ string, req objectcreator.CreateObjectRequest) (string, *domain.Details, error) {
			captured = req
			return "", nil, stop
		})

	// when
	linkID, _, _, err := svc.CreateLinkToTheNewObject(context.Background(), sctx, &pb.RpcBlockLinkCreateWithObjectRequest{
		SpaceId:             spaceId,
		ContextId:           parentId,
		ObjectTypeUniqueKey: pageTypeUniqueKey,
	})

	// then
	require.ErrorIs(t, err, stop)
	require.NotEmpty(t, linkID, "linkID must be pre-generated before CreateObject is called")
	require.NotNil(t, captured.Details)
	assert.Equal(t, parentId, captured.Details.GetString(bundle.RelationKeyCreatedInContext))
	assert.Equal(t, linkID, captured.Details.GetString(bundle.RelationKeyCreatedInContextRef),
		"createdInContextRef must equal the pre-generated link block id")
}

func TestService_CreateLinkToTheNewObject_NoContextSkipsCreatedInContext(t *testing.T) {
	// given
	const spaceId = "space1"
	creator := mock_objectcreator.NewMockService(t)
	svc := &Service{objectCreator: creator}

	var captured objectcreator.CreateObjectRequest
	creator.EXPECT().
		CreateObject(mock.Anything, spaceId, mock.Anything).
		RunAndReturn(func(_ context.Context, _ string, req objectcreator.CreateObjectRequest) (string, *domain.Details, error) {
			captured = req
			return "newObj", domain.NewDetails(), nil
		})

	// when
	linkID, objectId, _, err := svc.CreateLinkToTheNewObject(context.Background(), nil, &pb.RpcBlockLinkCreateWithObjectRequest{
		SpaceId:             spaceId,
		ContextId:           "",
		ObjectTypeUniqueKey: pageTypeUniqueKey,
	})

	// then
	require.NoError(t, err)
	assert.Empty(t, linkID, "no link block should be created when ContextId is empty")
	assert.Equal(t, "newObj", objectId)
	require.NotNil(t, captured.Details)
	assert.Empty(t, captured.Details.GetString(bundle.RelationKeyCreatedInContext))
	assert.Empty(t, captured.Details.GetString(bundle.RelationKeyCreatedInContextRef))
}

func TestService_CreateLinkToTheNewObject_RejectsNonLinkBlockBeforeObjectCreation(t *testing.T) {
	// Regression: with ContextId set, validation must happen before objectCreator.CreateObject.
	// Otherwise a malformed Block leaves an orphan object in the space (the new object is
	// created, then the link-block insert fails, then the RPC returns an error — but the
	// object stays).
	// given
	creator := mock_objectcreator.NewMockService(t)
	svc := &Service{objectCreator: creator}
	// no EXPECT().CreateObject(...) — testify mock auto-fails on any call

	nonLinkBlock := &model.Block{
		Content: &model.BlockContentOfText{
			Text: &model.BlockContentText{Text: "not a link"},
		},
	}

	// when
	linkID, objectId, details, err := svc.CreateLinkToTheNewObject(
		context.Background(),
		session.NewContext(),
		&pb.RpcBlockLinkCreateWithObjectRequest{
			SpaceId:             "space1",
			ContextId:           "parent",
			ObjectTypeUniqueKey: pageTypeUniqueKey,
			Block:               nonLinkBlock,
		},
	)

	// then
	require.Error(t, err, "non-link block must be rejected")
	assert.Empty(t, linkID)
	assert.Empty(t, objectId, "no objectId returned — proxy for: no orphan object in the space")
	assert.Nil(t, details)
	creator.AssertNotCalled(t, "CreateObject", mock.Anything, mock.Anything, mock.Anything)
}

type createCallerKey struct{}

// A space create that has begun runs on when its caller stops waiting (an
// API client past its deadline, a reset gRPC stream), keeping the caller's
// values: cut short, it left a space half made. It ends when the service
// closes, or createGrace after the caller leaves. A caller already gone
// gets nothing made.
func TestCreateWorkspaceOutlivesItsCaller(t *testing.T) {
	req := &pb.RpcWorkspaceCreateRequest{Details: &types.Struct{Fields: map[string]*types.Value{
		bundle.RelationKeyName.String():      pbtypes.String("Film Club"),
		bundle.RelationKeySpaceType.String(): pbtypes.Float64(float64(model.SpaceType_SpaceTypeRegular)),
	}}}
	stop := errors.New("stop after the space create")
	// run drives one CreateWorkspace; inCreate sees the context the space
	// create got
	run := func(t *testing.T, svc *Service, caller context.Context, inCreate func(ctx context.Context)) error {
		spaces := mock_space.NewMockService(t)
		svc.spaceService = spaces
		spaces.EXPECT().Create(mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, _ *spaceinfo.SpaceDescription) (clientspace.Space, error) {
				inCreate(ctx)
				return nil, stop
			}).Once()
		_, _, err := svc.CreateWorkspace(caller, req)
		return err
	}
	ended := func(t *testing.T, ctx context.Context, what string) {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Error(what)
		}
	}

	t.Run("the caller leaving does not end it", func(t *testing.T) {
		svc := &Service{componentCtx: context.Background()}
		caller, leave := context.WithCancel(context.WithValue(context.Background(), createCallerKey{}, "attribution"))
		err := run(t, svc, caller, func(ctx context.Context) {
			leave()
			assert.NoError(t, ctx.Err(), "the create ended with its caller")
			assert.Equal(t, "attribution", ctx.Value(createCallerKey{}), "the create lost the caller's values")
		})
		require.ErrorIs(t, err, stop)
	})
	t.Run("it ends createGrace after the caller leaves", func(t *testing.T) {
		grace := createGrace
		createGrace = 10 * time.Millisecond
		t.Cleanup(func() { createGrace = grace })
		svc := &Service{componentCtx: context.Background()}
		caller, leave := context.WithCancel(context.Background())
		err := run(t, svc, caller, func(ctx context.Context) {
			leave()
			ended(t, ctx, "the create outlived its grace")
		})
		require.ErrorIs(t, err, stop)
	})
	t.Run("it ends when the service closes", func(t *testing.T) {
		life, closeService := context.WithCancel(context.Background())
		svc := &Service{componentCtx: life}
		err := run(t, svc, context.Background(), func(ctx context.Context) {
			closeService()
			ended(t, ctx, "the create outlived the service")
		})
		require.ErrorIs(t, err, stop)
	})
	t.Run("a caller already gone gets nothing made", func(t *testing.T) {
		// no expectation on the space service: a create fails the test
		svc := &Service{componentCtx: context.Background(), spaceService: mock_space.NewMockService(t)}
		gone, leave := context.WithCancel(context.Background())
		leave()
		_, _, err := svc.CreateWorkspace(gone, req)
		require.ErrorIs(t, err, context.Canceled)
	})
}
