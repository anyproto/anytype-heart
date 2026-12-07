package api

import (
	"context"
	"errors"
	"testing"

	"github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/object/objectcreator/mock_objectcreator"
	"github.com/anyproto/anytype-heart/core/block/simple"
	"github.com/anyproto/anytype-heart/core/block/template"
	"github.com/anyproto/anytype-heart/core/block/template/mock_template"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/mock_space"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

func TestSnapshotRootId(t *testing.T) {
	t.Run("finds the smartblock root among the blocks", func(t *testing.T) {
		// given
		snapshot := &model.SmartBlockSnapshotBase{Blocks: []*model.Block{
			{Id: "p1", Content: &model.BlockContentOfText{Text: &model.BlockContentText{Text: "hi"}}},
			{Id: "root1", Content: &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}}},
		}}

		// then
		assert.Equal(t, "root1", snapshotRootId(snapshot))
	})

	t.Run("no root and nil snapshot yield empty", func(t *testing.T) {
		assert.Empty(t, snapshotRootId(nil))
		assert.Empty(t, snapshotRootId(&model.SmartBlockSnapshotBase{Blocks: []*model.Block{{Id: "p1"}}}))
	})
}

func TestBundledSourceIds(t *testing.T) {
	t.Run("bundled keys map to their source ids, custom keys are skipped", func(t *testing.T) {
		// given
		relationKeys := []domain.RelationKey{bundle.RelationKeyDueDate, "customKey"}
		typeKeys := []domain.TypeKey{bundle.TypeKeyTask, "customType"}
		want := []string{
			bundle.RelationKeyDueDate.BundledURL(),
			"_ot" + string(bundle.TypeKeyTask),
		}

		// when
		got := bundledSourceIds(relationKeys, typeKeys)

		// then
		assert.Equal(t, want, got)
	})

	t.Run("nothing bundled yields an empty list", func(t *testing.T) {
		assert.Empty(t, bundledSourceIds([]domain.RelationKey{"x"}, []domain.TypeKey{"y"}))
	})
}

// The create path never adds a built-in type or property to a space: one the
// space does not have is refused before anything is written, and only the
// system's own built-ins are still installed.
func TestCreateObjectFromSnapshotBuiltIns(t *testing.T) {
	// strictFixture is the adapter over mocks with NO installer expectation:
	// an install call the test did not ask for fails it
	strictFixture := func(t *testing.T) *createAdapterFixture {
		creator := mock_objectcreator.NewMockService(t)
		spaces := mock_space.NewMockService(t)
		spc := mock_clientspace.NewMockSpace(t)
		store := objectstore.NewStoreFixture(t)
		require.NoError(t, store.WaitStoresLoaded(context.Background()))
		spc.EXPECT().Id().Return("space1").Maybe()
		spaces.EXPECT().Get(mock.Anything, "space1").Return(spc, nil).Maybe()
		return &createAdapterFixture{
			ObjectCreator: newObjectCreateAdapter(creator, spaces, mock_template.NewMockService(t), store),
			creator:       creator,
			space:         spc,
			store:         store,
		}
	}
	// live rows as the index holds them: a type by its unique key, a
	// property by its key. Neither carries sourceObject — a definition is
	// live by what it is, not by where it was installed from.
	liveType := func(id string, key domain.TypeKey) objectstore.TestObject {
		return objectstore.TestObject{
			bundle.RelationKeyId:             domain.String(id),
			bundle.RelationKeyUniqueKey:      domain.String(key.URL()),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
		}
	}
	liveProperty := func(id string, key domain.RelationKey) objectstore.TestObject {
		return objectstore.TestObject{
			bundle.RelationKeyId:             domain.String(id),
			bundle.RelationKeyRelationKey:    domain.String(key.String()),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
		}
	}
	snapshotOf := func(typeKey string, details map[string]*types.Value) *model.SmartBlockSnapshotBase {
		return &model.SmartBlockSnapshotBase{
			Details:     &types.Struct{Fields: details},
			ObjectTypes: []string{typeKey},
			Blocks: []*model.Block{
				{Id: "docRoot", Content: &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}}},
			},
		}
	}

	t.Run("a built-in type the space does not have is refused and nothing is written", func(t *testing.T) {
		// given
		fx := strictFixture(t)
		want := &apicore.BuiltInAbsentError{TypeKey: bundle.TypeKeyBook}

		// when
		_, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", snapshotOf("book", map[string]*types.Value{}), "")

		// then
		var got *apicore.BuiltInAbsentError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, want, got)
		fx.creator.AssertNotCalled(t, "InstallBundledObjects", mock.Anything, mock.Anything, mock.Anything)
		fx.creator.AssertNotCalled(t, "CreateSmartBlockFromStateInSpace", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("a built-in property the space does not have is refused and nothing is written", func(t *testing.T) {
		// given: the type is live, the property the document carries is not
		fx := strictFixture(t)
		require.False(t, bundle.RelationKeepsApiSlug(bundle.RelationKeyAuthor))
		fx.store.AddObjects(t, "space1", []objectstore.TestObject{
			liveType("type-book", bundle.TypeKeyBook),
		})
		want := &apicore.BuiltInAbsentError{PropertyKey: bundle.RelationKeyAuthor}

		// when
		_, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", snapshotOf("book", map[string]*types.Value{
			bundle.RelationKeyAuthor.String(): pbtypes.String("Someone"),
		}), "")

		// then
		var got *apicore.BuiltInAbsentError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, want, got)
		fx.creator.AssertNotCalled(t, "InstallBundledObjects", mock.Anything, mock.Anything, mock.Anything)
		fx.creator.AssertNotCalled(t, "CreateSmartBlockFromStateInSpace", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("a removed type row is not live", func(t *testing.T) {
		// given
		fx := strictFixture(t)
		removed := liveType("type-book", bundle.TypeKeyBook)
		removed[bundle.RelationKeyIsUninstalled] = domain.Bool(true)
		fx.store.AddObjects(t, "space1", []objectstore.TestObject{removed})
		want := &apicore.BuiltInAbsentError{TypeKey: bundle.TypeKeyBook}

		// when
		_, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", snapshotOf("book", map[string]*types.Value{}), "")

		// then
		var got *apicore.BuiltInAbsentError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, want, got)
	})

	t.Run("live definitions are used as they are, with no install, whether or not they name a source object", func(t *testing.T) {
		// given: the rows carry no sourceObject, as a type made from a
		// document under the key "book" does not. The service lists such a
		// type as live and lets the dry run through; the commit must agree.
		fx := strictFixture(t)
		fx.store.AddObjects(t, "space1", []objectstore.TestObject{
			liveType("type-book", bundle.TypeKeyBook),
			liveProperty("rel-author", bundle.RelationKeyAuthor),
			liveProperty("rel-origin", bundle.RelationKeyOrigin),
		})
		fx.creator.EXPECT().CreateSmartBlockFromStateInSpace(mock.Anything, mock.Anything, []domain.TypeKey{bundle.TypeKeyBook}, mock.Anything).
			Return("obj1", nil, nil).Once()

		// when
		outcome, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", snapshotOf("book", map[string]*types.Value{
			bundle.RelationKeyAuthor.String(): pbtypes.String("Someone"),
		}), "")

		// then
		require.NoError(t, err)
		assert.Equal(t, "obj1", outcome.Id)
		fx.creator.AssertNotCalled(t, "InstallBundledObjects", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("a system type and a property that keeps its key are still provided", func(t *testing.T) {
		// given: an option object, whose type and relation_key the space
		// holds as system machinery, here without index rows
		fx := strictFixture(t)
		require.True(t, bundle.IsSystemType(bundle.TypeKeyRelationOption))
		require.True(t, bundle.RelationKeepsApiSlug(bundle.RelationKeyRelationKey))
		var installed []string
		fx.creator.EXPECT().InstallBundledObjects(mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, _ clientspace.Space, ids []string) ([]string, []*domain.Details, error) {
				installed = append(installed, ids...)
				return nil, nil, nil
			}).Once()
		fx.creator.EXPECT().CreateSmartBlockFromStateInSpace(mock.Anything, mock.Anything, []domain.TypeKey{bundle.TypeKeyRelationOption}, mock.Anything).
			Return("opt1", nil, nil).Once()

		// when
		outcome, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", snapshotOf(bundle.TypeKeyRelationOption.String(), map[string]*types.Value{
			bundle.RelationKeyRelationKey.String(): pbtypes.String("someProperty"),
		}), "")

		// then
		require.NoError(t, err)
		assert.Equal(t, "opt1", outcome.Id)
		assert.Contains(t, installed, bundle.TypeKeyRelationOption.BundledURL())
		assert.Contains(t, installed, bundle.RelationKeyRelationKey.BundledURL())
		for _, id := range installed {
			if key, err := bundle.RelationKeyFromID(id); err == nil && bundle.HasRelation(key) {
				assert.True(t, bundle.RelationKeepsApiSlug(key), "only system properties are installed, got %s", id)
			}
		}
	})
}

// docState builds the state a create document produces: a smartblock root
// with the given children, each a paragraph carrying its own id as text.
func docState(t *testing.T, rootId string, childIds ...string) *state.State {
	t.Helper()
	blocks := []*model.Block{{
		Id:          rootId,
		ChildrenIds: childIds,
		Content:     &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}},
	}}
	for _, id := range childIds {
		blocks = append(blocks, &model.Block{
			Id:      id,
			Content: &model.BlockContentOfText{Text: &model.BlockContentText{Text: "doc " + id}},
		})
	}
	st, err := state.NewDocFromSnapshot(rootId, &pb.ChangeSnapshot{Data: &model.SmartBlockSnapshotBase{Blocks: blocks}})
	require.NoError(t, err)
	return st
}

// templateState builds the state a template produces: a root whose children
// are the template's own blocks.
func templateState(t *testing.T, rootId string, childIds ...string) *state.State {
	t.Helper()
	blocks := []*model.Block{{
		Id:          rootId,
		ChildrenIds: childIds,
		Content:     &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}},
	}}
	for _, id := range childIds {
		blocks = append(blocks, &model.Block{
			Id:      id,
			Content: &model.BlockContentOfText{Text: &model.BlockContentText{Text: "template " + id}},
		})
	}
	st, err := state.NewDocFromSnapshot(rootId, &pb.ChangeSnapshot{Data: &model.SmartBlockSnapshotBase{Blocks: blocks}})
	require.NoError(t, err)
	return st
}

// blockText reads one block's text out of a state, for asserting WHICH block
// an id ended up naming.
func blockText(st *state.State, id string) string {
	b := st.Pick(id)
	if b == nil {
		return ""
	}
	return b.Model().GetText().GetText()
}

func TestMergeDocumentIntoTemplate(t *testing.T) {
	t.Run("the document's blocks land after the template's, in order", func(t *testing.T) {
		// given
		base := templateState(t, "tplRoot", "header", "intro")
		doc := docState(t, "docRoot", "p1", "p2")

		// when
		mergeDocumentIntoTemplate(base, doc)

		// then
		assert.Equal(t, []string{"header", "intro", "p1", "p2"}, base.Pick(base.RootId()).Model().ChildrenIds)
		assert.Equal(t, "doc p1", blockText(base, "p1"))
		assert.Equal(t, "template intro", blockText(base, "intro"), "the template's own blocks survive")
	})

	t.Run("a document block whose id the template holds is reminted, references included", func(t *testing.T) {
		// given — `title` is an ordinary word for a caller and a real block id
		// in a template state; the collision must not overwrite the template's
		base := templateState(t, "tplRoot", "title")
		doc := docState(t, "docRoot", "title", "after")
		// the caller's own block nests the colliding one
		doc.Get("after").Model().ChildrenIds = []string{"title"}
		doc.Get("docRoot").Model().ChildrenIds = []string{"after"}

		// when
		mergeDocumentIntoTemplate(base, doc)

		// then
		assert.Equal(t, "template title", blockText(base, "title"), "the template's block keeps the id")
		children := base.Pick(base.RootId()).Model().ChildrenIds
		require.Equal(t, []string{"title", "after"}, children)
		nested := base.Pick("after").Model().ChildrenIds
		require.Len(t, nested, 1)
		assert.NotEqual(t, "title", nested[0], "the caller's block was reminted")
		assert.Equal(t, "doc title", blockText(base, nested[0]), "and its parent points at the new id")
	})

	t.Run("relation links and collection items travel with the document", func(t *testing.T) {
		// given
		base := templateState(t, "tplRoot", "intro")
		doc := docState(t, "docRoot", "p1")
		doc.AddRelationLinks(&model.RelationLink{Key: "severity", Format: model.RelationFormat_status})
		doc.UpdateStoreSlice("objects", []string{"obj1", "obj2"})

		// when
		mergeDocumentIntoTemplate(base, doc)

		// then
		assert.True(t, base.PickRelationLinks().Has("severity"), "a value whose link is missing is written as a removal")
		assert.Equal(t, []string{"obj1", "obj2"}, pbtypes.GetStringList(base.Store(), "objects"))
	})

	t.Run("a document with no blocks leaves the template untouched", func(t *testing.T) {
		// given
		base := templateState(t, "tplRoot", "header", "intro")
		doc := docState(t, "docRoot")

		// when
		mergeDocumentIntoTemplate(base, doc)

		// then
		assert.Equal(t, []string{"header", "intro"}, base.Pick(base.RootId()).Model().ChildrenIds)
	})
}

// createAdapterFixture wires the create adapter over mocks, with one space
// holding a `memo` type whose recommended layout is note.
type createAdapterFixture struct {
	apicore.ObjectCreator
	creator   *mock_objectcreator.MockService
	templates *mock_template.MockService
	space     *mock_clientspace.MockSpace
	store     *objectstore.StoreFixture
}

func newCreateAdapterFixture(t *testing.T) *createAdapterFixture {
	creator := mock_objectcreator.NewMockService(t)
	templates := mock_template.NewMockService(t)
	spaces := mock_space.NewMockService(t)
	spc := mock_clientspace.NewMockSpace(t)
	store := objectstore.NewStoreFixture(t)
	require.NoError(t, store.WaitStoresLoaded(context.Background()))
	store.AddObjects(t, "space1", []objectstore.TestObject{{
		bundle.RelationKeyId:                domain.String("type-memo"),
		bundle.RelationKeyUniqueKey:         domain.String("ot-memo"),
		bundle.RelationKeyName:              domain.String("Memo"),
		bundle.RelationKeyRecommendedLayout: domain.Int64(int64(model.ObjectType_note)),
		bundle.RelationKeyResolvedLayout:    domain.Int64(int64(model.ObjectType_objectType)),
	}})
	spc.EXPECT().Id().Return("space1").Maybe()
	spaces.EXPECT().Get(mock.Anything, "space1").Return(spc, nil).Maybe()
	// the document names system relations (name) the fixture's store has no
	// rows for, which the create path still provides
	creator.EXPECT().InstallBundledObjects(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil, nil).Maybe()
	return &createAdapterFixture{
		ObjectCreator: newObjectCreateAdapter(creator, spaces, templates, store),
		creator:       creator,
		templates:     templates,
		space:         spc,
		store:         store,
	}
}

// memoSnapshot is a create document of type memo with one paragraph.
func memoSnapshot() *model.SmartBlockSnapshotBase {
	return &model.SmartBlockSnapshotBase{
		Details: &types.Struct{Fields: map[string]*types.Value{
			bundle.RelationKeyName.String(): pbtypes.String("Monday"),
		}},
		ObjectTypes: []string{"memo"},
		Blocks: []*model.Block{
			{Id: "docRoot", ChildrenIds: []string{"p1"},
				Content: &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}}},
			{Id: "p1", Content: &model.BlockContentOfText{Text: &model.BlockContentText{Text: "body"}}},
		},
	}
}

func TestCreateObjectFromSnapshotTemplate(t *testing.T) {
	t.Run("no template id leaves the template service out of it", func(t *testing.T) {
		// given
		fx := newCreateAdapterFixture(t)
		var created *state.State
		fx.creator.EXPECT().CreateSmartBlockFromStateInSpace(mock.Anything, mock.Anything, []domain.TypeKey{"memo"}, mock.Anything).
			RunAndReturn(func(_ context.Context, _ clientspace.Space, _ []domain.TypeKey, st *state.State) (string, *domain.Details, error) {
				created = st
				return "obj1", nil, nil
			})

		// when
		outcome, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", memoSnapshot(), "")

		// then
		require.NoError(t, err)
		assert.Equal(t, "obj1", outcome.Id)
		assert.Zero(t, outcome.TemplateBlocks, "no template, nothing added")
		require.NotNil(t, created)
		assert.Equal(t, []string{"p1"}, created.Pick(created.RootId()).Model().ChildrenIds)
		assert.Equal(t, int64(model.ObjectOrigin_api), created.Details().GetInt64(bundle.RelationKeyOrigin))
	})

	t.Run("an unnamed document keeps its first block: it gets an empty title, not a name taken from it", func(t *testing.T) {
		// given
		fx := newCreateAdapterFixture(t)
		snapshot := memoSnapshot()
		snapshot.Details = &types.Struct{Fields: map[string]*types.Value{}}
		snapshot.Blocks[1].Content = &model.BlockContentOfText{Text: &model.BlockContentText{Text: "Context", Style: model.BlockContentText_Header2}}
		var created *state.State
		fx.creator.EXPECT().CreateSmartBlockFromStateInSpace(mock.Anything, mock.Anything, []domain.TypeKey{"memo"}, mock.Anything).
			RunAndReturn(func(_ context.Context, _ clientspace.Space, _ []domain.TypeKey, st *state.State) (string, *domain.Details, error) {
				created = st
				return "obj1", nil, nil
			})

		// when
		_, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", snapshot, "")

		// then
		require.NoError(t, err)
		require.NotNil(t, created)
		require.True(t, created.Exists(state.TitleBlockID), "the title block the layout conversion checks for")
		assert.Empty(t, created.Pick(state.TitleBlockID).Model().GetText().GetText())
		assert.Contains(t, created.Pick(created.RootId()).Model().ChildrenIds, "p1", "the heading stays a block")
		assert.Empty(t, created.Details().GetString(bundle.RelationKeyName))
	})

	t.Run("a template id builds the base state and the document lands on top", func(t *testing.T) {
		// given
		fx := newCreateAdapterFixture(t)
		fx.space.EXPECT().GetTypeIdByKey(mock.Anything, domain.TypeKey("memo")).Return("type-memo", nil)
		var request template.CreateTemplateRequest
		fx.templates.EXPECT().CreateTemplateStateWithDetails(mock.Anything).
			RunAndReturn(func(req template.CreateTemplateRequest) (*state.State, error) {
				request = req
				return templateState(t, "tpl-weekly", "intro"), nil
			})
		var created *state.State
		fx.creator.EXPECT().CreateSmartBlockFromStateInSpace(mock.Anything, mock.Anything, []domain.TypeKey{"memo"}, mock.Anything).
			RunAndReturn(func(_ context.Context, _ clientspace.Space, _ []domain.TypeKey, st *state.State) (string, *domain.Details, error) {
				created = st
				return "obj1", nil, nil
			})

		// when
		outcome, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", memoSnapshot(), "tpl-weekly")

		// then
		require.NoError(t, err)
		assert.Equal(t, "obj1", outcome.Id)
		assert.Equal(t, 1, outcome.TemplateBlocks, "the template's one content block, counted before the merge")
		assert.Equal(t, "tpl-weekly", request.TemplateId)
		assert.Equal(t, "type-memo", request.TypeId)
		assert.Equal(t, "space1", request.SpaceId)
		assert.Equal(t, model.ObjectType_note, request.Layout, "the type's recommended layout, as a client create reads it")
		assert.False(t, request.WithTemplateValidation, "the id was validated before the response promised it")
		assert.Equal(t, "Monday", request.Details.GetString(bundle.RelationKeyName), "the caller's details are the template service's to merge")
		assert.Empty(t, request.Details.GetInt64(bundle.RelationKeyOrigin), "origin is this create's, not the document's")

		require.NotNil(t, created)
		assert.Equal(t, []string{"intro", "p1"}, created.Pick(created.RootId()).Model().ChildrenIds)
		assert.Equal(t, []domain.TypeKey{"memo"}, created.ObjectTypeKeys())
		assert.Equal(t, int64(model.ObjectOrigin_api), created.Details().GetInt64(bundle.RelationKeyOrigin))
	})

	t.Run("a request's icon replaces the template's whole, and none keeps it", func(t *testing.T) {
		named := map[domain.RelationKey]domain.Value{
			bundle.RelationKeyIconName:   domain.String("book"),
			bundle.RelationKeyIconOption: domain.Int64(3),
		}
		for _, tc := range []struct {
			name     string
			template map[domain.RelationKey]domain.Value
			sent     map[string]*types.Value
			want     map[domain.RelationKey]domain.Value
		}{
			{
				name:     "an emoji replaces a named, coloured icon",
				template: named,
				sent:     map[string]*types.Value{bundle.RelationKeyIconEmoji.String(): pbtypes.String("🎯")},
				want:     map[domain.RelationKey]domain.Value{bundle.RelationKeyIconEmoji: domain.String("🎯")},
			},
			{
				name:     "an image replaces an image the template service merged it with",
				template: map[domain.RelationKey]domain.Value{bundle.RelationKeyIconImage: domain.StringList([]string{"image-a"})},
				sent:     map[string]*types.Value{bundle.RelationKeyIconImage.String(): pbtypes.StringList([]string{"image-b"})},
				want:     map[domain.RelationKey]domain.Value{bundle.RelationKeyIconImage: domain.StringList([]string{"image-b"})},
			},
			{
				name:     "no icon keeps the template's",
				template: named,
				sent:     map[string]*types.Value{},
				want:     named,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given: the template service merges details key by key, and
				// a file relation's lists are joined (templateimpl), so
				// without the replacement the template's icon would stay
				// beside the request's, or ahead of it in one list
				fx := newCreateAdapterFixture(t)
				fx.space.EXPECT().GetTypeIdByKey(mock.Anything, domain.TypeKey("memo")).Return("type-memo", nil)
				fx.templates.EXPECT().CreateTemplateStateWithDetails(mock.Anything).
					RunAndReturn(func(req template.CreateTemplateRequest) (*state.State, error) {
						st := templateState(t, "tpl-weekly", "intro")
						for key, value := range tc.template {
							st.SetDetail(key, value)
						}
						for key, value := range req.Details.Iterate() {
							if key == bundle.RelationKeyIconImage {
								merged := append(st.Details().GetStringList(key), value.StringList()...)
								st.SetDetail(key, domain.StringList(merged))
								continue
							}
							st.SetDetail(key, value)
						}
						return st, nil
					})
				var created *state.State
				fx.creator.EXPECT().CreateSmartBlockFromStateInSpace(mock.Anything, mock.Anything, []domain.TypeKey{"memo"}, mock.Anything).
					RunAndReturn(func(_ context.Context, _ clientspace.Space, _ []domain.TypeKey, st *state.State) (string, *domain.Details, error) {
						created = st
						return "obj1", nil, nil
					})
				snapshot := memoSnapshot()
				for key, value := range tc.sent {
					snapshot.Details.Fields[key] = value
				}

				// when
				_, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", snapshot, "tpl-weekly")

				// then: the merged state the object is created from holds
				// exactly the wanted icon details
				require.NoError(t, err)
				require.NotNil(t, created)
				details := created.Details()
				for _, key := range []domain.RelationKey{
					bundle.RelationKeyIconEmoji, bundle.RelationKeyIconImage,
					bundle.RelationKeyIconName, bundle.RelationKeyIconOption,
				} {
					want, wanted := tc.want[key]
					got, has := details.TryGet(key)
					if !wanted {
						assert.False(t, has, "%s should be cleared, holds %v", key, got)
						continue
					}
					assert.True(t, want.Equal(got), "%s: want %v, got %v", key, want, got)
				}
				assert.Equal(t, []string{"intro", "p1"}, created.Pick(created.RootId()).Model().ChildrenIds)
			})
		}
	})

	t.Run("a template that cannot be built fails the create rather than silently emptying it", func(t *testing.T) {
		// given
		fx := newCreateAdapterFixture(t)
		fx.space.EXPECT().GetTypeIdByKey(mock.Anything, domain.TypeKey("memo")).Return("type-memo", nil)
		fx.templates.EXPECT().CreateTemplateStateWithDetails(mock.Anything).
			Return(nil, errors.New("template gone"))

		// when — no create expectation: nothing may be written
		_, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", memoSnapshot(), "tpl-weekly")

		// then
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tpl-weekly")
	})
}

func TestApplyTemplateGuards(t *testing.T) {
	t.Run("a blank state stands in for a template that could not load, and is reported", func(t *testing.T) {
		// given — templateimpl degrades a deleted or archived template to the
		// blank template and returns no error; the caller's layer has already
		// told the caller which template applies
		fx := newCreateAdapterFixture(t)
		fx.space.EXPECT().GetTypeIdByKey(mock.Anything, domain.TypeKey("memo")).Return("type-memo", nil)
		fx.templates.EXPECT().CreateTemplateStateWithDetails(mock.Anything).
			RunAndReturn(func(req template.CreateTemplateRequest) (*state.State, error) {
				return templateState(t, "blank"), nil
			})

		// when — no create expectation: nothing may be written
		_, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", memoSnapshot(), "tpl-weekly")

		// then
		require.Error(t, err)
		assert.ErrorIs(t, err, apicore.ErrTemplateUnavailable)
	})

	t.Run("a template service failure is the same unavailable signal", func(t *testing.T) {
		fx := newCreateAdapterFixture(t)
		fx.space.EXPECT().GetTypeIdByKey(mock.Anything, domain.TypeKey("memo")).Return("type-memo", nil)
		fx.templates.EXPECT().CreateTemplateStateWithDetails(mock.Anything).Return(nil, errors.New("tree missing"))

		_, err := fx.CreateObjectFromSnapshot(context.Background(), "space1", memoSnapshot(), "tpl-weekly")

		require.ErrorIs(t, err, apicore.ErrTemplateUnavailable)
	})
}

// tableSnapshotState builds a document holding a one-cell table: the cell's
// id is arithmetic over the row and column ids, not a reference.
func tableSnapshotState(t *testing.T, rowId, colId string) *state.State {
	t.Helper()
	cellId := rowId + "-" + colId
	blocks := []*model.Block{
		{Id: "docRoot", ChildrenIds: []string{"tbl"},
			Content: &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}}},
		{Id: "tbl", ChildrenIds: []string{"cols", "rows"},
			Content: &model.BlockContentOfTable{Table: &model.BlockContentTable{}}},
		{Id: "cols", ChildrenIds: []string{colId},
			Content: &model.BlockContentOfLayout{Layout: &model.BlockContentLayout{Style: model.BlockContentLayout_TableColumns}}},
		{Id: colId, Content: &model.BlockContentOfTableColumn{TableColumn: &model.BlockContentTableColumn{}}},
		{Id: "rows", ChildrenIds: []string{rowId},
			Content: &model.BlockContentOfLayout{Layout: &model.BlockContentLayout{Style: model.BlockContentLayout_TableRows}}},
		{Id: rowId, ChildrenIds: []string{cellId},
			Content: &model.BlockContentOfTableRow{TableRow: &model.BlockContentTableRow{}}},
		{Id: cellId, Content: &model.BlockContentOfText{Text: &model.BlockContentText{Text: "cell"}}},
	}
	st, err := state.NewDocFromSnapshot("docRoot", &pb.ChangeSnapshot{Data: &model.SmartBlockSnapshotBase{Blocks: blocks}})
	require.NoError(t, err)
	return st
}

// cellIdOf reads the one cell id a row block points at.
func cellIdOf(st *state.State, rowId string) string {
	row := st.Pick(rowId)
	if row == nil || len(row.Model().ChildrenIds) != 1 {
		return ""
	}
	return row.Model().ChildrenIds[0]
}

func TestMergeDocumentIntoTemplateTables(t *testing.T) {
	t.Run("a renamed row carries its cells with it", func(t *testing.T) {
		// given — the caller's row id is a word a template state also uses
		base := templateState(t, "tplRoot", "title")
		doc := tableSnapshotState(t, "title", "c1")

		// when
		mergeDocumentIntoTemplate(base, doc)

		// then
		assert.Equal(t, "template title", blockText(base, "title"), "the template's block keeps the id")
		rows := base.Pick("rows")
		require.NotNil(t, rows)
		require.Len(t, rows.Model().ChildrenIds, 1)
		newRow := rows.Model().ChildrenIds[0]
		assert.NotEqual(t, "title", newRow)
		assert.Equal(t, newRow+"-c1", cellIdOf(base, newRow),
			"a cell is addressed as rowId-colId, so the rename has to reach it")
		assert.NotNil(t, base.Pick(newRow+"-c1"), "and the cell block itself must carry the derived id")
	})

	t.Run("a colliding cell renames its row instead of taking a fresh id", func(t *testing.T) {
		// given — only the CELL collides; reminting it alone would detach it
		base := templateState(t, "tplRoot", "r1-c1")
		doc := tableSnapshotState(t, "r1", "c1")

		// when
		mergeDocumentIntoTemplate(base, doc)

		// then
		rows := base.Pick("rows")
		require.NotNil(t, rows)
		newRow := rows.Model().ChildrenIds[0]
		assert.NotEqual(t, "r1", newRow, "the collision was promoted to the row")
		assert.Equal(t, newRow+"-c1", cellIdOf(base, newRow))
		assert.Equal(t, "template r1-c1", blockText(base, "r1-c1"), "the template's block kept the colliding id")
	})

	t.Run("a table with no collision is untouched", func(t *testing.T) {
		base := templateState(t, "tplRoot", "intro")
		doc := tableSnapshotState(t, "r1", "c1")

		mergeDocumentIntoTemplate(base, doc)

		assert.Equal(t, "r1-c1", cellIdOf(base, "r1"))
	})
}

func TestMergeDocumentIntoTemplateRootAttributes(t *testing.T) {
	t.Run("the caller's root attributes survive the template's root", func(t *testing.T) {
		// given
		base := templateState(t, "tplRoot", "intro")
		base.Get("tplRoot").Model().BackgroundColor = "grey"
		base.Get("tplRoot").Model().Fields = &types.Struct{Fields: map[string]*types.Value{"width": pbtypes.Float64(0.75)}}
		doc := docState(t, "docRoot", "p1")
		docRoot := doc.Get("docRoot").Model()
		docRoot.BackgroundColor = "red"
		docRoot.Fields = &types.Struct{Fields: map[string]*types.Value{"width": pbtypes.Float64(0)}}

		// when
		mergeDocumentIntoTemplate(base, doc)

		// then
		root := base.Pick(base.RootId()).Model()
		assert.Equal(t, "red", root.BackgroundColor, "the caller said something; the template's value was a default")
		require.Contains(t, root.Fields.GetFields(), "width")
		assert.Equal(t, 0.0, pbtypes.GetFloat64(root.Fields, "width"))
	})

	t.Run("a document that sets nothing leaves the template's root alone", func(t *testing.T) {
		base := templateState(t, "tplRoot", "intro")
		base.Get("tplRoot").Model().BackgroundColor = "grey"
		base.Get("tplRoot").Model().Fields = &types.Struct{Fields: map[string]*types.Value{"width": pbtypes.Float64(0.75)}}
		doc := docState(t, "docRoot", "p1")

		mergeDocumentIntoTemplate(base, doc)

		assert.Equal(t, "grey", base.Pick(base.RootId()).Model().BackgroundColor)
		assert.Equal(t, 0.75, pbtypes.GetFloat64(base.Pick(base.RootId()).Model().Fields, "width"))
	})
}

func TestCountContentBlocks(t *testing.T) {
	t.Run("the header the object would carry anyway is not counted", func(t *testing.T) {
		// given — a template state holds the header, title and featured
		// relations of its layout; counting them would report a number that
		// moved because an object has a title
		st := templateState(t, "tpl-1", "header", "intro", "steps")
		st.Add(simple.New(&model.Block{Id: "title", Content: &model.BlockContentOfText{Text: &model.BlockContentText{}}}))
		st.Add(simple.New(&model.Block{Id: "featuredRelations", Content: &model.BlockContentOfFeaturedRelations{FeaturedRelations: &model.BlockContentFeaturedRelations{}}}))
		st.Get("header").Model().ChildrenIds = []string{"title", "featuredRelations"}

		// then
		assert.Equal(t, 2, countContentBlocks(st), "intro and steps")
	})

	t.Run("nested content counts, and a cycle terminates", func(t *testing.T) {
		st := templateState(t, "tpl-1", "intro")
		st.Add(simple.New(&model.Block{Id: "nested", Content: &model.BlockContentOfText{Text: &model.BlockContentText{}}}))
		st.Get("intro").Model().ChildrenIds = []string{"nested"}
		st.Get("nested").Model().ChildrenIds = []string{"intro"} // malformed on purpose

		assert.Equal(t, 2, countContentBlocks(st))
	})

	t.Run("a template with nothing but its header counts zero", func(t *testing.T) {
		st := templateState(t, "tpl-1", "header")
		assert.Zero(t, countContentBlocks(st))
	})
}

func TestMergeDocumentIntoTemplateReservedIds(t *testing.T) {
	t.Run("a caller block carrying an editor-owned id is reminted even when the template has none", func(t *testing.T) {
		// given — a note template carries no title block, and note layout
		// UNLINKS the block with that id at creation, so a caller's paragraph
		// under it would go with it
		base := templateState(t, "tplRoot", "intro")
		doc := docState(t, "docRoot", "title", "p1")

		// when
		mergeDocumentIntoTemplate(base, doc)

		// then
		children := base.Pick(base.RootId()).Model().ChildrenIds
		require.Len(t, children, 3)
		assert.Equal(t, "intro", children[0])
		assert.NotEqual(t, "title", children[1], "the caller's block does not keep an id the editor owns")
		assert.Equal(t, "doc title", blockText(base, children[1]), "and its content survives under the new id")
	})

	t.Run("every editor-owned id is covered", func(t *testing.T) {
		base := templateState(t, "tplRoot", "intro")
		doc := docState(t, "docRoot", "header", "title", "description", "featuredRelations")

		mergeDocumentIntoTemplate(base, doc)

		for _, reserved := range []string{"header", "title", "description", "featuredRelations"} {
			assert.Nil(t, base.Pick(reserved), "%s must not be the caller's", reserved)
		}
		assert.Len(t, base.Pick(base.RootId()).Model().ChildrenIds, 5)
	})
}

func TestMergeDocumentIntoTemplateColumnCollision(t *testing.T) {
	t.Run("a renamed column carries the cells addressed by it", func(t *testing.T) {
		// given — only the COLUMN collides
		base := templateState(t, "tplRoot", "c1")
		doc := tableSnapshotState(t, "r1", "c1")

		// when
		mergeDocumentIntoTemplate(base, doc)

		// then
		cols := base.Pick("cols")
		require.NotNil(t, cols)
		require.Len(t, cols.Model().ChildrenIds, 1)
		newCol := cols.Model().ChildrenIds[0]
		assert.NotEqual(t, "c1", newCol, "the template's block kept the id")
		assert.Equal(t, "template c1", blockText(base, "c1"))
		assert.Equal(t, "r1-"+newCol, cellIdOf(base, "r1"), "the cell follows its column")
		assert.NotNil(t, base.Pick("r1-"+newCol))
	})
}
