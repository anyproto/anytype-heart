package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/application"
	"github.com/anyproto/anytype-heart/core/block"
	"github.com/anyproto/anytype-heart/core/block/detailservice/mock_detailservice"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver/mock_idresolver"
	"github.com/anyproto/anytype-heart/core/block/object/objectcreator/mock_objectcreator"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/mock_space"
	"github.com/anyproto/anytype-heart/space/spacecore/typeprovider/mock_typeprovider"
	"github.com/anyproto/anytype-heart/tests/testutil"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

const (
	lockedSpaceId = "space.locked"
	openSpaceId   = "space.open"
)

// gateFixture is a middleware over the app of an account with the grants, the spaces
// and the resolver the entry checks read. No block service is in the app: a handler that
// goes past a closed gate to it panics.
type gateFixture struct {
	mw       *Middleware
	grants   *syncgrantstest.Fixture
	spaces   *mock_space.MockService
	resolver *mock_idresolver.MockResolver
	creator  *mock_objectcreator.MockService
	details  *mock_detailservice.MockService
	// lookups counts the lookups of spaces by the entry checks, resolved the lookups of the
	// spaces of objects, typed those of their types
	lookups   int
	resolved  int
	typed     int
	notLoaded map[string]bool
	// typeErr, when set, is the error the type provider answers with, beside the type
	typeErr error
}

func newGateFixture(t *testing.T) *gateFixture {
	ctx := context.Background()
	fx := &gateFixture{
		grants:   syncgrantstest.New(t),
		spaces:   mock_space.NewMockService(t),
		resolver: mock_idresolver.NewMockResolver(t),
		creator:  mock_objectcreator.NewMockService(t),
		details:  mock_detailservice.NewMockService(t),

		notLoaded: map[string]bool{},
	}
	fx.spaces.EXPECT().TechSpaceId().Return("space.tech").Maybe()
	fx.spaces.EXPECT().PersonalSpaceId().Return("space.personal").Maybe()
	// a member's space whose gate follows the grants, and a space that never locks (the
	// owner's); both are loaded unless the test says otherwise
	fx.spaces.EXPECT().GetLoaded(mock.Anything).RunAndReturn(func(spaceId string) (clientspace.Space, bool) {
		fx.lookups++
		if fx.notLoaded[spaceId] {
			return nil, false
		}
		spc := mock_clientspace.NewMockSpace(t)
		if spaceId == lockedSpaceId {
			spc.EXPECT().WriteGate().RunAndReturn(fx.grants.WriteGate(spaceId)).Maybe()
		} else {
			spc.EXPECT().WriteGate().Return(nil).Maybe()
		}
		return spc, true
	}).Maybe()
	fx.resolver.EXPECT().ResolveSpaceID(mock.Anything).RunAndReturn(func(objectId string) (string, error) {
		fx.resolved++
		switch objectId {
		case "locked1", "locked2", "lockedChat1", "lockedChat2":
			return lockedSpaceId, nil
		case "open1", "openChat1":
			return openSpaceId, nil
		}
		return "", errors.New("not found")
	}).Maybe()
	types := mock_typeprovider.NewMockSmartBlockTypeProvider(t)
	types.EXPECT().Type(mock.Anything, mock.Anything).RunAndReturn(func(_, objectId string) (coresb.SmartBlockType, error) {
		fx.typed++
		if strings.Contains(objectId, "Chat") {
			// the provider answers the type it read also when it could not keep it
			return coresb.SmartBlockTypeChatDerivedObject, fx.typeErr
		}
		return coresb.SmartBlockTypePage, fx.typeErr
	}).Maybe()
	a := new(app.App)
	a.Register(testutil.PrepareMock(ctx, a, types))
	a.Register(testutil.PrepareMock(ctx, a, fx.details))
	fx.grants.Register(a)
	a.Register(testutil.PrepareMock(ctx, a, fx.spaces))
	a.Register(testutil.PrepareMock(ctx, a, fx.resolver))
	a.Register(testutil.PrepareMock(ctx, a, fx.creator))
	fx.mw = &Middleware{applicationService: application.New()}
	fx.mw.applicationService.SetAppForTest(a)
	sender := mock_event.NewMockSender(t)
	sender.EXPECT().BroadcastToOtherSessions(mock.Anything, mock.Anything).Return().Maybe()
	fx.mw.SetEventSender(sender)
	return fx
}

func (fx *gateFixture) refuse(spaceIds ...string) {
	for _, spaceId := range spaceIds {
		fx.grants.SetWritable(authproto.Permission_SyncWrite, spaceId, false)
		fx.grants.SetRefused(authproto.Permission_SyncWrite, spaceId, true)
	}
}

// grantStates are the states of the grants an entry is asked in.
var grantStates = map[string]struct {
	prepare func(fx *gateFixture)
	refused bool
}{
	"not enforced": {prepare: func(*gateFixture) {}},
	"a lapsed receipt": {prepare: func(fx *gateFixture) {
		fx.grants.SetWritable(authproto.Permission_SyncWrite, lockedSpaceId, false)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, "", false)
	}},
	"refused by the coordinator": {prepare: func(fx *gateFixture) { fx.refuse(lockedSpaceId) }, refused: true},
}

const refusalDescription = "write grant required"

func TestObjectCreate_EntryCheck(t *testing.T) {
	ctx := context.Background()
	for state, tc := range grantStates {
		t.Run("a page in a member's space: "+state, func(t *testing.T) {
			// given
			fx := newGateFixture(t)
			tc.prepare(fx)
			if !tc.refused {
				fx.creator.EXPECT().CreateObjectUsingObjectUniqueTypeKey(mock.Anything, lockedSpaceId, bundle.TypeKeyPage.URL(), mock.Anything).
					Return("object1", domain.NewDetails(), nil).Once()
			}

			// when
			resp := fx.mw.ObjectCreate(ctx, &pb.RpcObjectCreateRequest{SpaceId: lockedSpaceId, ObjectTypeUniqueKey: bundle.TypeKeyPage.URL()})

			// then: refused before the creator is reached, or created; the space is looked
			// up only while refused
			if tc.refused {
				assert.Equal(t, pb.RpcObjectCreateResponseError_UNKNOWN_ERROR, resp.Error.Code)
				assert.Contains(t, resp.Error.Description, refusalDescription)
				assert.Empty(t, resp.ObjectId)
				assert.Equal(t, 1, fx.lookups)
			} else {
				assert.Equal(t, pb.RpcObjectCreateResponseError_NULL, resp.Error.Code)
				assert.Equal(t, "object1", resp.ObjectId)
				assert.Zero(t, fx.lookups)
			}
		})
	}

	t.Run("refused, a space that does not lock: the object is created", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse(openSpaceId)
		fx.creator.EXPECT().CreateObjectUsingObjectUniqueTypeKey(mock.Anything, openSpaceId, mock.Anything, mock.Anything).
			Return("object1", domain.NewDetails(), nil).Once()

		// when
		resp := fx.mw.ObjectCreate(ctx, &pb.RpcObjectCreateRequest{SpaceId: openSpaceId, ObjectTypeUniqueKey: bundle.TypeKeyPage.URL()})

		// then
		assert.Equal(t, pb.RpcObjectCreateResponseError_NULL, resp.Error.Code)
	})

	t.Run("refused: a date is answered, it is no object that is made", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)
		fx.creator.EXPECT().CreateObjectUsingObjectUniqueTypeKey(mock.Anything, lockedSpaceId, bundle.TypeKeyDate.URL(), mock.Anything).
			Return("_date_2026-12-18", domain.NewDetails(), nil).Once()

		// when
		resp := fx.mw.ObjectCreate(ctx, &pb.RpcObjectCreateRequest{SpaceId: lockedSpaceId, ObjectTypeUniqueKey: bundle.TypeKeyDate.URL()})

		// then: the space is not even looked up
		assert.Equal(t, pb.RpcObjectCreateResponseError_NULL, resp.Error.Code)
		assert.Equal(t, "_date_2026-12-18", resp.ObjectId)
		assert.Zero(t, fx.lookups)
	})
}

// A linked object: the link is a change of the object it is put into, the object a change
// of the space it is made in. A date is no object that is made.
func TestLinkedObject_EntryCheck(t *testing.T) {
	ctx := context.Background()
	date, page := bundle.TypeKeyDate.URL(), bundle.TypeKeyPage.URL()

	for name, tc := range map[string]struct {
		req     *pb.RpcBlockLinkCreateWithObjectRequest
		refused bool
		lookups int
	}{
		"a date and no link: nothing is made, nobody is asked": {
			req: &pb.RpcBlockLinkCreateWithObjectRequest{SpaceId: lockedSpaceId, ObjectTypeUniqueKey: date}},
		"a date and a link into a locked space": {
			req: &pb.RpcBlockLinkCreateWithObjectRequest{SpaceId: lockedSpaceId, ContextId: "locked1", ObjectTypeUniqueKey: date}, refused: true, lookups: 1},
		"a date and a link, the space told by the object alone": {
			req: &pb.RpcBlockLinkCreateWithObjectRequest{ContextId: "locked1", ObjectTypeUniqueKey: date}, refused: true, lookups: 1},
		"a date of a locked space and a link into an open one: the link is the only change": {
			req: &pb.RpcBlockLinkCreateWithObjectRequest{SpaceId: lockedSpaceId, ContextId: "open1", ObjectTypeUniqueKey: date}, lookups: 1},
		"a date of an open space and a link into a locked one": {
			req: &pb.RpcBlockLinkCreateWithObjectRequest{SpaceId: openSpaceId, ContextId: "locked1", ObjectTypeUniqueKey: date}, refused: true, lookups: 1},
		"a page and no link: the page is made": {
			req: &pb.RpcBlockLinkCreateWithObjectRequest{SpaceId: lockedSpaceId, ObjectTypeUniqueKey: page}, refused: true, lookups: 1},
		"a page and a link in one space: the space is asked once": {
			req: &pb.RpcBlockLinkCreateWithObjectRequest{SpaceId: openSpaceId, ContextId: "open1", ObjectTypeUniqueKey: page}, lookups: 1},
		"a page of a locked space and a link into an open one": {
			req: &pb.RpcBlockLinkCreateWithObjectRequest{SpaceId: lockedSpaceId, ContextId: "open1", ObjectTypeUniqueKey: page}, refused: true, lookups: 2},
		"a page of an open space and a link into a locked one": {
			req: &pb.RpcBlockLinkCreateWithObjectRequest{SpaceId: openSpaceId, ContextId: "locked1", ObjectTypeUniqueKey: page}, refused: true, lookups: 1},
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			// given: both spaces are refused by the coordinator, one of them does not lock
			fx := newGateFixture(t)
			fx.refuse(lockedSpaceId, openSpaceId)

			// when
			err := fx.mw.linkedObjectWriteGate(ctx, tc.req)

			// then
			assert.Equal(t, tc.lookups, fx.lookups)
			if !tc.refused {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, syncgrants.ErrWriteGrantRequired)
			resp := fx.mw.BlockLinkCreateWithObject(ctx, tc.req)
			assert.Equal(t, pb.RpcBlockLinkCreateWithObjectResponseError_UNKNOWN_ERROR, resp.Error.Code)
			assert.Contains(t, resp.Error.Description, refusalDescription)
		})
	}
}

// The details of a store-backed object (the name of a chat) are merged into its document
// before its store takes them: the requests that change details ask for such objects, all
// of them before the first is changed. The detail service itself asks nobody.
func TestDetails_EntryCheck(t *testing.T) {
	ctx := context.Background()
	name := []*model.Detail{{Key: bundle.RelationKeyName.String(), Value: pbtypes.String("B")}}
	nameOps := []*pb.RpcObjectListModifyDetailValuesRequestOperation{{RelationKey: bundle.RelationKeyName.String(), Set: pbtypes.String("B")}}

	for state, tc := range grantStates {
		t.Run("a rename of a chat: "+state, func(t *testing.T) {
			// given
			fx := newGateFixture(t)
			tc.prepare(fx)
			if !tc.refused {
				fx.details.EXPECT().SetDetails(mock.Anything, "lockedChat1", mock.Anything).Return(nil).Once()
			}

			// when
			resp := fx.mw.ObjectSetDetails(ctx, &pb.RpcObjectSetDetailsRequest{ContextId: "lockedChat1", Details: name})

			// then: the service is not reached by a refused request; while nothing is
			// refused nothing is looked up
			if tc.refused {
				assert.Equal(t, pb.RpcObjectSetDetailsResponseError_UNKNOWN_ERROR, resp.Error.Code)
				assert.Contains(t, resp.Error.Description, refusalDescription)
				return
			}
			assert.Equal(t, pb.RpcObjectSetDetailsResponseError_NULL, resp.Error.Code)
			assert.Zero(t, fx.resolved)
			assert.Zero(t, fx.typed)
			assert.Zero(t, fx.lookups)
		})
	}

	t.Run("refused: the other requests that change details of a chat", func(t *testing.T) {
		// given: a detail service that takes no call
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)

		// when
		flags := fx.mw.ObjectSetInternalFlags(ctx, &pb.RpcObjectSetInternalFlagsRequest{ContextId: "lockedChat1"})
		added := fx.mw.ObjectRelationAdd(ctx, &pb.RpcObjectRelationAddRequest{ContextId: "lockedChat1", RelationKeys: []string{bundle.RelationKeyDescription.String()}})
		list := fx.mw.ObjectListSetDetails(ctx, &pb.RpcObjectListSetDetailsRequest{ObjectIds: []string{"open1", "lockedChat1"}, Details: name})
		modified := fx.mw.ObjectListModifyDetailValues(ctx, &pb.RpcObjectListModifyDetailValuesRequest{ObjectIds: []string{"open1", "lockedChat1"}, Operations: nameOps})

		// then: a batch with a page before the chat changes neither
		assert.Contains(t, flags.Error.Description, refusalDescription)
		assert.Contains(t, added.Error.Description, refusalDescription)
		assert.Contains(t, list.Error.Description, refusalDescription)
		assert.Contains(t, modified.Error.Description, refusalDescription)
	})

	t.Run("refused: what is not asked", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId, openSpaceId)
		opened := []*model.Detail{{Key: bundle.RelationKeyLastOpenedDate.String(), Value: pbtypes.Int64(100)}}
		fx.details.EXPECT().SetDetails(mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(4)
		fx.details.EXPECT().SetDetailsList(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

		// when / then: a detail of this device, a page of a locked space, a chat of a space
		// that does not lock, an object whose space cannot be told
		for objectId, details := range map[string][]*model.Detail{"lockedChat1": opened, "locked1": name, "openChat1": name, "unknown": name} {
			resp := fx.mw.ObjectSetDetails(ctx, &pb.RpcObjectSetDetailsRequest{ContextId: objectId, Details: details})
			assert.Equal(t, pb.RpcObjectSetDetailsResponseError_NULL, resp.Error.Code, objectId)
		}
		resp := fx.mw.ObjectListSetDetails(ctx, &pb.RpcObjectListSetDetailsRequest{ObjectIds: []string{"locked1", "locked2", "openChat1"}, Details: name})
		assert.Equal(t, pb.RpcObjectListSetDetailsResponseError_NULL, resp.Error.Code)
	})

	t.Run("refused: a page before a chat of the same space does not answer for the chat", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)

		// when
		resp := fx.mw.ObjectListSetDetails(ctx, &pb.RpcObjectListSetDetailsRequest{ObjectIds: []string{"locked1", "lockedChat1"}, Details: name})

		// then
		assert.Contains(t, resp.Error.Description, refusalDescription)
	})

	t.Run("refused: a chat whose type was read and could not be kept is a chat all the same", func(t *testing.T) {
		// given: the provider answers the type together with the error of its cache
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)
		fx.typeErr = errors.New("set in store: the disk is full")

		// when: a batch with a page of another space before the chat
		resp := fx.mw.ObjectListSetDetails(ctx, &pb.RpcObjectListSetDetailsRequest{ObjectIds: []string{"open1", "lockedChat1"}, Details: name})

		// then: nothing of the batch is changed
		assert.Contains(t, resp.Error.Description, refusalDescription)
	})

	t.Run("refused: no type is read for a space that is not loaded, nor for a request its route let in", func(t *testing.T) {
		// given: reading the type of an object starts its space when the type is not kept yet
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)
		fx.notLoaded[lockedSpaceId] = true
		fx.details.EXPECT().SetDetails(mock.Anything, "lockedChat1", mock.Anything).Return(nil).Twice()

		// when: the space is put off
		resp := fx.mw.ObjectSetDetails(ctx, &pb.RpcObjectSetDetailsRequest{ContextId: "lockedChat1", Details: name})

		// then: the request goes on (best effort), and no type was asked for
		assert.Equal(t, pb.RpcObjectSetDetailsResponseError_NULL, resp.Error.Code)
		assert.Zero(t, fx.typed)

		// when: the space is loaded, and the route of the local API let the request in
		fx.notLoaded[lockedSpaceId] = false
		letIn := domain.CtxWithEntryDecided(ctx, lockedSpaceId)
		resp = fx.mw.ObjectSetDetails(letIn, &pb.RpcObjectSetDetailsRequest{ContextId: "lockedChat1", Details: name})

		// then
		assert.Equal(t, pb.RpcObjectSetDetailsResponseError_NULL, resp.Error.Code)
		assert.Zero(t, fx.typed)
		assert.Equal(t, 1, fx.lookups, "the space was looked up once, for the request that was not let in")
	})

	t.Run("refused, another space: a batch of chats is not asked", func(t *testing.T) {
		// given: the refusal is for a space the batch has no object in
		fx := newGateFixture(t)
		fx.refuse("space.other")
		fx.details.EXPECT().SetDetailsList(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

		// when
		resp := fx.mw.ObjectListSetDetails(ctx, &pb.RpcObjectListSetDetailsRequest{ObjectIds: []string{"lockedChat1", "lockedChat2"}, Details: name})

		// then: no type is read and no space is looked up
		assert.Equal(t, pb.RpcObjectListSetDetailsResponseError_NULL, resp.Error.Code)
		assert.Zero(t, fx.typed)
		assert.Zero(t, fx.lookups)
	})
}

// reachesBlockService runs a handler in the app of the fixture, which has no block
// service: a handler that goes past its entry check to that service panics on its lookup.
// It reports whether the handler got there.
func reachesBlockService(t *testing.T, handler func()) (reached bool) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			require.Contains(t, fmt.Sprint(r), block.CName, "the handler panicked for another reason")
			reached = true
		}
	}()
	handler()
	return false
}

// An upload in each of its modes (a file that becomes an object, a preload, an object of
// a preloaded file) and a deletion: refused before the block service while the space is
// locked, and passed on to it in every other state.
func TestUploadAndDeletion_EntryCheck(t *testing.T) {
	ctx := context.Background()
	requests := map[string]func(fx *gateFixture) (description string){
		"an upload": func(fx *gateFixture) string {
			return fx.mw.FileUpload(ctx, &pb.RpcFileUploadRequest{SpaceId: lockedSpaceId, LocalPath: "/tmp/file.txt"}).Error.Description
		},
		"a preload": func(fx *gateFixture) string {
			return fx.mw.FileUpload(ctx, &pb.RpcFileUploadRequest{SpaceId: lockedSpaceId, LocalPath: "/tmp/file.txt", PreloadOnly: true}).Error.Description
		},
		"an object of a preloaded file": func(fx *gateFixture) string {
			return fx.mw.FileUpload(ctx, &pb.RpcFileUploadRequest{SpaceId: lockedSpaceId, PreloadFileId: "preloaded1"}).Error.Description
		},
		"a drop into the space": func(fx *gateFixture) string {
			return fx.mw.FileDrop(ctx, &pb.RpcFileDropRequest{SpaceId: lockedSpaceId, LocalFilePaths: []string{"/tmp/file.txt"}}).Error.Description
		},
		"a deletion": func(fx *gateFixture) string {
			return fx.mw.ObjectListDelete(ctx, &pb.RpcObjectListDeleteRequest{ObjectIds: []string{"locked1"}}).Error.Description
		},
	}
	for state, tc := range grantStates {
		for name, request := range requests {
			t.Run(name+": "+state, func(t *testing.T) {
				// given
				fx := newGateFixture(t)
				tc.prepare(fx)
				var description string

				// when
				reached := reachesBlockService(t, func() { description = request(fx) })

				// then
				if tc.refused {
					assert.False(t, reached)
					assert.Contains(t, description, refusalDescription)
					return
				}
				assert.True(t, reached, "the request did not reach the block service: %s", description)
				assert.Zero(t, fx.lookups)
				assert.Zero(t, fx.resolved)
			})
		}
	}
}

func TestHandlers_RefusedBeforeTheirService(t *testing.T) {
	ctx := context.Background()

	t.Run("a drop into a locked space starts nothing", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)

		// when
		resp := fx.mw.FileDrop(ctx, &pb.RpcFileDropRequest{SpaceId: lockedSpaceId, LocalFilePaths: []string{"/tmp/file.txt"}})

		// then
		assert.Equal(t, pb.RpcFileDropResponseError_UNKNOWN_ERROR, resp.Error.Code)
		assert.Contains(t, resp.Error.Description, refusalDescription)
		assert.Zero(t, resp.FilesCount)
	})

	t.Run("an upload into a locked space starts nothing", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)

		// when
		resp := fx.mw.FileUpload(ctx, &pb.RpcFileUploadRequest{SpaceId: lockedSpaceId, LocalPath: "/tmp/file.txt"})

		// then
		assert.Equal(t, pb.RpcFileUploadResponseError_UNKNOWN_ERROR, resp.Error.Code)
		assert.Contains(t, resp.Error.Description, refusalDescription)
	})

	t.Run("a deletion of objects of an open and of a locked space deletes none", func(t *testing.T) {
		// given: both spaces are refused by the coordinator, one of them does not lock
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId, openSpaceId)

		// when
		resp := fx.mw.ObjectListDelete(ctx, &pb.RpcObjectListDeleteRequest{ObjectIds: []string{"open1", "locked1", "locked2"}})

		// then: each space was asked once, before anything was deleted
		assert.Equal(t, pb.RpcObjectListDeleteResponseError_UNKNOWN_ERROR, resp.Error.Code)
		assert.Contains(t, resp.Error.Description, refusalDescription)
		assert.Equal(t, 2, fx.lookups)
	})
}

func TestEntryGate(t *testing.T) {
	ctx := context.Background()

	t.Run("the spaces that cannot be locked are not looked up", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse("space.tech", "space.personal")

		// when / then
		require.NoError(t, fx.mw.spaceWriteGate(ctx, "space.tech"))
		require.NoError(t, fx.mw.spaceWriteGate(ctx, "space.personal"))
		assert.Zero(t, fx.lookups)
	})

	t.Run("while the account is not refused the spaces of objects are not resolved", func(t *testing.T) {
		for state, tc := range grantStates {
			if tc.refused {
				continue
			}
			// given
			fx := newGateFixture(t)
			tc.prepare(fx)

			// when / then
			require.NoError(t, fx.mw.objectWriteGate(ctx, "locked1", "locked2", "open1"), state)
			require.NoError(t, fx.mw.linkedObjectWriteGate(ctx, &pb.RpcBlockLinkCreateWithObjectRequest{ContextId: "locked1"}), state)
			assert.Zero(t, fx.resolved, state)
			assert.Zero(t, fx.lookups, state)
		}
	})

	t.Run("an object whose space cannot be told is not asked for", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId, "")

		// when / then
		require.NoError(t, fx.mw.objectWriteGate(ctx, "unknown"))
		assert.Zero(t, fx.lookups)
	})

	t.Run("a space that is not loaded is not asked, and nothing waits for it: the request goes on", func(t *testing.T) {
		// given: the lookup of the entry check neither starts a space nor waits for one;
		// the lookup that does is not made (the mock has no expectation for it)
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)
		fx.notLoaded[lockedSpaceId] = true

		// when / then
		require.NoError(t, fx.mw.spaceWriteGate(ctx, lockedSpaceId))
		require.NoError(t, fx.mw.objectWriteGate(ctx, "locked1"))
		assert.Equal(t, 2, fx.lookups)
	})

	t.Run("a request of the local API that was let in at its route is not asked again for that space", func(t *testing.T) {
		// given: the route let the request into the space, and the refusal arrived after that
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)
		requestCtx := domain.CtxWithEntryDecided(ctx, lockedSpaceId)

		// when / then: the steps of the request go on, and nothing is looked up for them
		require.NoError(t, fx.mw.spaceWriteGate(requestCtx, lockedSpaceId))
		require.NoError(t, fx.mw.objectWriteGate(requestCtx, "locked1", "locked2"))
		assert.Zero(t, fx.lookups)

		// then: a request of an app, and one the route decided for another space, are asked
		require.ErrorIs(t, fx.mw.spaceWriteGate(ctx, lockedSpaceId), syncgrants.ErrWriteGrantRequired)
		require.ErrorIs(t, fx.mw.spaceWriteGate(domain.CtxWithEntryDecided(ctx, openSpaceId), lockedSpaceId), syncgrants.ErrWriteGrantRequired)
		require.ErrorIs(t, fx.mw.objectWriteGate(domain.CtxWithEntryDecided(ctx, ""), "locked1"), syncgrants.ErrWriteGrantRequired)
	})

	t.Run("a refusal says what was refused, and is still the refusal", func(t *testing.T) {
		// given
		fx := newGateFixture(t)
		fx.refuse(lockedSpaceId)

		// when
		err := fx.mw.objectWriteGate(ctx, "open1", "locked1")

		// then
		require.ErrorIs(t, err, syncgrants.ErrWriteGrantRequired)
		assert.ErrorContains(t, err, "locked1")
		assert.ErrorContains(t, err, lockedSpaceId)
	})
}
