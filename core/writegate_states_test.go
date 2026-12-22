package core

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block"
	"github.com/anyproto/anytype-heart/core/block/object/objectcreator"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// What a request with an entry check goes on to when its check lets it through, in the
// app of the gate fixture: one of the two services the fixture has as mocks, or a service
// it does not have, whose lookup panics with a message that names it.
const (
	// theCreator and theDetails: the request calls the mock once and is answered without
	// an error
	theCreator = "the object creator"
	theDetails = "the detail service"
	// blockService is looked up by its name, blockServiceByType by its type
	blockService       = "'" + block.CName + "'"
	blockServiceByType = "block.Service"
)

// gatedRequest is a request with an entry check, into the locked space or for an object
// of it: call makes it and returns the response, reaches says where it goes on to.
type gatedRequest struct {
	reaches string
	call    func(ctx context.Context, mw *Middleware) any
}

var chatName = []*model.Detail{{Key: bundle.RelationKeyName.String(), Value: pbtypes.String("B")}}

// gatedRequests has every request with an entry check (writeGatedHandlers).
var gatedRequests = map[string]gatedRequest{
	"ObjectAddDiscussion": {reaches: blockServiceByType, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectAddDiscussion(ctx, &pb.RpcObjectDiscussionAddRequest{ObjectId: "locked1"})
	}},
	"ObjectCreateSet": {reaches: theCreator, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectCreateSet(ctx, &pb.RpcObjectCreateSetRequest{SpaceId: lockedSpaceId})
	}},
	"ObjectCreateBookmark": {reaches: theCreator, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectCreateBookmark(ctx, &pb.RpcObjectCreateBookmarkRequest{SpaceId: lockedSpaceId})
	}},
	"ObjectCreateObjectType": {reaches: theCreator, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectCreateObjectType(ctx, &pb.RpcObjectCreateObjectTypeRequest{SpaceId: lockedSpaceId})
	}},
	"ObjectCreateRelation": {reaches: theCreator, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectCreateRelation(ctx, &pb.RpcObjectCreateRelationRequest{SpaceId: lockedSpaceId})
	}},
	"ObjectCreateRelationOption": {reaches: theCreator, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectCreateRelationOption(ctx, &pb.RpcObjectCreateRelationOptionRequest{SpaceId: lockedSpaceId})
	}},
	"ObjectCreateFromUrl": {reaches: blockServiceByType, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectCreateFromUrl(ctx, &pb.RpcObjectCreateFromUrlRequest{SpaceId: lockedSpaceId, Url: "https://example.com"})
	}},
	"BlockListConvertToObjects": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.BlockListConvertToObjects(ctx, &pb.RpcBlockListConvertToObjectsRequest{ContextId: "locked1"})
	}},
	"BlockBookmarkFetch": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.BlockBookmarkFetch(ctx, &pb.RpcBlockBookmarkFetchRequest{ContextId: "locked1"})
	}},
	"BlockBookmarkCreateAndFetch": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.BlockBookmarkCreateAndFetch(ctx, &pb.RpcBlockBookmarkCreateAndFetchRequest{ContextId: "locked1"})
	}},
	"BlockFileCreateAndUpload": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.BlockFileCreateAndUpload(ctx, &pb.RpcBlockFileCreateAndUploadRequest{ContextId: "locked1"})
	}},
	"BlockUpload": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.BlockUpload(ctx, &pb.RpcBlockUploadRequest{ContextId: "locked1"})
	}},
	"WorkspaceObjectListRemove": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.WorkspaceObjectListRemove(ctx, &pb.RpcWorkspaceObjectListRemoveRequest{ObjectIds: []string{"locked1"}})
	}},
	"WorkspaceObjectListAdd": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.WorkspaceObjectListAdd(ctx, &pb.RpcWorkspaceObjectListAddRequest{SpaceId: lockedSpaceId, ObjectIds: []string{"bundled1"}})
	}},
	"WorkspaceObjectAdd": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.WorkspaceObjectAdd(ctx, &pb.RpcWorkspaceObjectAddRequest{SpaceId: lockedSpaceId, ObjectId: "bundled1"})
	}},
	"ObjectDuplicate": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectDuplicate(ctx, &pb.RpcObjectDuplicateRequest{ContextId: "locked1"})
	}},
	"ObjectListDuplicate": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectListDuplicate(ctx, &pb.RpcObjectListDuplicateRequest{ObjectIds: []string{"locked1"}})
	}},
	"ObjectBookmarkFetch": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectBookmarkFetch(ctx, &pb.RpcObjectBookmarkFetchRequest{ContextId: "locked1"})
	}},
	"TemplateCreateFromObject": {reaches: "template.Service", call: func(ctx context.Context, mw *Middleware) any {
		return mw.TemplateCreateFromObject(ctx, &pb.RpcTemplateCreateFromObjectRequest{ContextId: "locked1"})
	}},
	"TemplateClone": {reaches: "template.Service", call: func(ctx context.Context, mw *Middleware) any {
		return mw.TemplateClone(ctx, &pb.RpcTemplateCloneRequest{SpaceId: lockedSpaceId, ContextId: "template1"})
	}},
	"UnsplashDownload": {reaches: "unsplash.Unsplash", call: func(ctx context.Context, mw *Middleware) any {
		return mw.UnsplashDownload(ctx, &pb.RpcUnsplashDownloadRequest{SpaceId: lockedSpaceId, PictureId: "picture1"})
	}},
	"ObjectImportUseCase": {reaches: "builtinobjects.BuiltinObjects", call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectImportUseCase(ctx, &pb.RpcObjectImportUseCaseRequest{SpaceId: lockedSpaceId})
	}},
	"ObjectImportExperience": {reaches: "builtinobjects.BuiltinObjects", call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectImportExperience(ctx, &pb.RpcObjectImportExperienceRequest{SpaceId: lockedSpaceId, Url: "https://example.com/experience.zip"})
	}},
	"ObjectCreate": {reaches: theCreator, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectCreate(ctx, &pb.RpcObjectCreateRequest{SpaceId: lockedSpaceId, ObjectTypeUniqueKey: bundle.TypeKeyPage.URL()})
	}},
	"BlockLinkCreateWithObject": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.BlockLinkCreateWithObject(ctx, &pb.RpcBlockLinkCreateWithObjectRequest{SpaceId: lockedSpaceId, ObjectTypeUniqueKey: bundle.TypeKeyPage.URL()})
	}},
	"FileUpload": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.FileUpload(ctx, &pb.RpcFileUploadRequest{SpaceId: lockedSpaceId, LocalPath: "/tmp/file.txt"})
	}},
	"FileDrop": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.FileDrop(ctx, &pb.RpcFileDropRequest{SpaceId: lockedSpaceId, LocalFilePaths: []string{"/tmp/file.txt"}})
	}},
	"ObjectListDelete": {reaches: blockService, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectListDelete(ctx, &pb.RpcObjectListDeleteRequest{ObjectIds: []string{"locked1"}})
	}},
	// the details of a store-backed object (a chat's name)
	"ObjectSetDetails": {reaches: theDetails, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectSetDetails(ctx, &pb.RpcObjectSetDetailsRequest{ContextId: "lockedChat1", Details: chatName})
	}},
	"ObjectListSetDetails": {reaches: theDetails, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectListSetDetails(ctx, &pb.RpcObjectListSetDetailsRequest{ObjectIds: []string{"lockedChat1"}, Details: chatName})
	}},
	"ObjectSetInternalFlags": {reaches: theDetails, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectSetInternalFlags(ctx, &pb.RpcObjectSetInternalFlagsRequest{ContextId: "lockedChat1"})
	}},
	"ObjectListModifyDetailValues": {reaches: theDetails, call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectListModifyDetailValues(ctx, &pb.RpcObjectListModifyDetailValuesRequest{
			ObjectIds:  []string{"lockedChat1"},
			Operations: []*pb.RpcObjectListModifyDetailValuesRequestOperation{{RelationKey: bundle.RelationKeyName.String(), Set: pbtypes.String("B")}},
		})
	}},
	"ObjectRelationAdd": {reaches: "objectstore.ObjectStore", call: func(ctx context.Context, mw *Middleware) any {
		return mw.ObjectRelationAdd(ctx, &pb.RpcObjectRelationAddRequest{ContextId: "lockedChat1", RelationKeys: []string{bundle.RelationKeyDescription.String()}})
	}},
}

// errorOf reads the error of a response of the middleware: every response has one, with a
// code and a description.
func errorOf(t *testing.T, resp any) (code int64, description string) {
	t.Helper()
	rpcErr := reflect.ValueOf(resp).Elem().FieldByName("Error")
	require.True(t, rpcErr.IsValid() && !rpcErr.IsNil(), "%T has no error", resp)
	return rpcErr.Elem().FieldByName("Code").Int(), rpcErr.Elem().FieldByName("Description").String()
}

// Every request with an entry check, in every state of the grants: while the space is
// locked it is answered with an error that says so, and nothing behind the check is
// reached; in every other state it goes on to the very service that does its work, and
// nothing is looked up for the check.
func TestGatedHandlers_InEveryStateOfTheGrants(t *testing.T) {
	ctx := context.Background()

	t.Run("every request with an entry check is in the table", func(t *testing.T) {
		for name := range writeGatedHandlers {
			assert.Contains(t, gatedRequests, name, "%s has no behavioural test", name)
		}
		assert.Len(t, gatedRequests, len(writeGatedHandlers))
	})

	for state, tc := range grantStates {
		for name, request := range gatedRequests {
			t.Run(name+": "+state, func(t *testing.T) {
				// given: the two mocks answer when they are reached, and count it; no
				// other service is in the app
				fx := newGateFixture(t)
				tc.prepare(fx)
				reached := map[string]int{}
				created := func() (string, *domain.Details, error) {
					reached[theCreator]++
					return "object1", domain.NewDetails(), nil
				}
				changed := func() error {
					reached[theDetails]++
					return nil
				}
				fx.creator.EXPECT().CreateObject(mock.Anything, lockedSpaceId, mock.Anything).
					RunAndReturn(func(context.Context, string, objectcreator.CreateObjectRequest) (string, *domain.Details, error) {
						return created()
					}).Maybe()
				fx.creator.EXPECT().CreateObjectUsingObjectUniqueTypeKey(mock.Anything, lockedSpaceId, mock.Anything, mock.Anything).
					RunAndReturn(func(context.Context, string, string, objectcreator.CreateObjectRequest) (string, *domain.Details, error) {
						return created()
					}).Maybe()
				fx.details.EXPECT().SetDetails(mock.Anything, "lockedChat1", mock.Anything).
					RunAndReturn(func(session.Context, string, []domain.Detail) error { return changed() }).Maybe()
				fx.details.EXPECT().SetDetailsList(mock.Anything, []string{"lockedChat1"}, mock.Anything).
					RunAndReturn(func(session.Context, []string, []domain.Detail) error { return changed() }).Maybe()
				fx.details.EXPECT().ModifyDetails(mock.Anything, "lockedChat1", mock.Anything).
					RunAndReturn(func(session.Context, string, func(*domain.Details) (*domain.Details, error)) error { return changed() }).Maybe()
				fx.details.EXPECT().ModifyDetailsList(mock.Anything).
					RunAndReturn(func(*pb.RpcObjectListModifyDetailValuesRequest) error { return changed() }).Maybe()
				var resp any

				// when
				panicked := func() (panicked string) {
					defer func() {
						if r := recover(); r != nil {
							panicked = fmt.Sprint(r)
						}
					}()
					resp = request.call(ctx, fx.mw)
					return ""
				}()

				// then
				if tc.refused {
					require.Empty(t, panicked, "the handler went past its check")
					code, description := errorOf(t, resp)
					assert.NotZero(t, code, "a refused request was answered without an error")
					assert.Contains(t, description, refusalDescription)
					assert.Empty(t, reached)
					assert.Equal(t, 1, fx.lookups, "the locked space is asked once")
					return
				}
				switch request.reaches {
				case theCreator, theDetails:
					require.Empty(t, panicked)
					assert.Equal(t, map[string]int{request.reaches: 1}, reached)
					code, description := errorOf(t, resp)
					assert.Zero(t, code, description)
				default:
					// the lookup of the service the handler needs, and no other failure
					require.Contains(t, panicked, request.reaches, "the request did not go on to its service")
					assert.Empty(t, reached)
				}
				assert.Zero(t, fx.lookups)
				assert.Zero(t, fx.resolved)
				assert.Zero(t, fx.typed)
			})
		}
	}
}
