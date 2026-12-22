package objectcreator

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/object/objectcache"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/relationutils"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
)

// These tests pin the install guard (install_guard.go). Without the
// guardBundledInstall call in InstallBundledObjects, or the check in
// createRelation's bundled branch, every "refused" case below writes the
// built-in next to the space's own property.

type installGuardFixture struct {
	*fixture
	creator *service
	market  *mock_clientspace.MockSpace
	// created records every tree the creator wrote, in order
	created []*state.State
}

func newInstallGuardFixture(t *testing.T) *installGuardFixture {
	t.Helper()
	f := &installGuardFixture{fixture: newFixture(t)}
	f.creator = f.service.(*service)
	f.market = mock_clientspace.NewMockSpace(t)
	f.spaceService.EXPECT().Get(mock.Anything, addr.AnytypeMarketplaceWorkspace).Return(f.market, nil).Maybe()
	f.spaceService.EXPECT().Get(mock.Anything, apiKeySpaceId).Return(f.spc, nil).Maybe()
	f.spc.EXPECT().Id().Return(apiKeySpaceId).Maybe()
	f.spc.EXPECT().IsReadOnlyByAcl().Return(false).Maybe()
	f.spc.EXPECT().DeriveObjectID(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, key domain.UniqueKey) (string, error) { return key.Marshal(), nil }).Maybe()
	f.spc.EXPECT().GetRelationIdByKey(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, key domain.RelationKey) (string, error) { return key.URL(), nil }).Maybe()
	f.spc.EXPECT().GetTypeIdByKey(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, key domain.TypeKey) (string, error) { return key.URL(), nil }).Maybe()
	// the marketplace serves every built-in definition, as it does in the app
	f.market.EXPECT().Do(mock.Anything, mock.Anything).RunAndReturn(func(id string, apply func(smartblock.SmartBlock) error) error {
		var details *domain.Details
		if key, err := bundle.RelationKeyFromID(id); err == nil && bundle.HasRelation(key) {
			details = (&relationutils.Relation{Relation: bundle.MustGetRelation(key)}).ToDetails()
			details.SetString(bundle.RelationKeyId, id)
		} else if typeKey, err := bundle.TypeKeyFromUrl(id); err == nil {
			details = (&relationutils.ObjectType{ObjectType: bundle.MustGetType(typeKey)}).BundledTypeDetails()
		}
		require.NotNil(t, details, "unexpected marketplace object %s", id)
		sb := smarttest.New(id)
		st := sb.NewState()
		st.SetDetails(details)
		require.NoError(t, sb.Apply(st))
		return apply(sb)
	}).Maybe()
	return f
}

// expectWrites lets the creator write trees and records each of them.
// Without it any write fails the test: the mock has no DeriveTreeObject.
func (f *installGuardFixture) expectWrites() {
	f.spc.EXPECT().DeriveTreeObject(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, params objectcache.TreeDerivationParams) (smartblock.SmartBlock, error) {
			id := params.Key.Marshal()
			sb := smarttest.New(id)
			initCtx := params.InitFunc(id)
			f.created = append(f.created, initCtx.State)
			return sb, sb.Init(initCtx)
		})
}

func (f *installGuardFixture) createdRelationKeys() []string {
	var keys []string
	for _, st := range f.created {
		if key := st.Details().GetString(bundle.RelationKeyRelationKey); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

func (f *installGuardFixture) assertNothingWritten(t *testing.T) {
	t.Helper()
	f.spc.AssertNotCalled(t, "DeriveTreeObject", mock.Anything, mock.Anything)
	f.spc.AssertNotCalled(t, "Do", mock.Anything, mock.Anything)
	f.spc.AssertNotCalled(t, "DoCtx", mock.Anything, mock.Anything, mock.Anything)
}

func ownProperty(id, key, slug, name string) objectstore.TestObject {
	obj := relationRecord(id, key, slug)
	obj[bundle.RelationKeyName] = domain.String(name)
	return obj
}

func liveBundledProperty(key domain.RelationKey) objectstore.TestObject {
	obj := relationRecord(key.URL(), key.String(), "")
	obj[bundle.RelationKeySourceObject] = domain.String(key.BundledURL())
	return obj
}

func TestInstallBundledObjects_RefusesHeldProperty(t *testing.T) {
	for _, tc := range []struct {
		name            string
		ownKey, ownSlug string
		install         domain.RelationKey
	}{
		{"own property holds the api key", "68b1c0aa4e1f0d0011223344", "author", bundle.RelationKeyAuthor},
		{"own property holds the derived api key", "68b1c0aa4e1f0d0011223344", "due_date", bundle.RelationKeyDueDate},
		{"own property holds the internal spelling as its api key", "68b1c0aa4e1f0d0011223344", "dueDate", bundle.RelationKeyDueDate},
		{"own property is stored under the derived api key", "due_date", "another_slug", bundle.RelationKeyDueDate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			f := newInstallGuardFixture(t)
			f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
				ownProperty("own", tc.ownKey, tc.ownSlug, "My property"),
			})
			want := &domain.BundledPropertyKeyHeldError{
				Key:        tc.install,
				HolderId:   "own",
				HolderKey:  tc.ownKey,
				HolderName: "My property",
			}

			// when
			ids, objects, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{tc.install.BundledURL()})

			// then
			var got *domain.BundledPropertyKeyHeldError
			require.ErrorAs(t, err, &got)
			assert.Equal(t, want, got)
			assert.Empty(t, ids)
			assert.Empty(t, objects)
			f.assertNothingWritten(t)
		})
	}

	t.Run("the refusal names the holder", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("ownId", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"Author"`)
		assert.Contains(t, err.Error(), "68b1c0aa4e1f0d0011223344")
		assert.Contains(t, err.Error(), "ownId")
	})

	t.Run("one held property refuses the whole batch", func(t *testing.T) {
		// given: genre is free, author is held
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{
			bundle.RelationKeyGenre.BundledURL(),
			bundle.RelationKeyAuthor.BundledURL(),
		})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, bundle.RelationKeyAuthor, got.Key)
		f.assertNothingWritten(t)
	})

	t.Run("a type whose dependency is held is refused with the rest of the batch", func(t *testing.T) {
		// given: Book brings author; genre comes in the same batch and is free
		f := newInstallGuardFixture(t)
		require.Contains(t, relationKeysOf(bundle.MustGetType(bundle.TypeKeyBook)), bundle.RelationKeyAuthor.String())
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{
			bundle.RelationKeyGenre.BundledURL(),
			bundle.TypeKeyBook.BundledURL(),
		})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, bundle.RelationKeyAuthor, got.Key)
		assert.Equal(t, "own", got.HolderId)
		f.assertNothingWritten(t)
	})

	t.Run("a live built-in created under the api key is a holder", func(t *testing.T) {
		// given: Genre was created with the api key author, which was free then
		f := newInstallGuardFixture(t)
		genre := liveBundledProperty(bundle.RelationKeyGenre)
		genre[bundle.RelationKeyApiObjectKey] = domain.String("author")
		genre[bundle.RelationKeyName] = domain.String("Genre")
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{genre})
		want := &domain.BundledPropertyKeyHeldError{
			Key:        bundle.RelationKeyAuthor,
			HolderId:   bundle.RelationKeyGenre.URL(),
			HolderKey:  bundle.RelationKeyGenre.String(),
			HolderName: "Genre",
		}

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, want, got)
		f.assertNothingWritten(t)
	})

	t.Run("the api key the mint stores for the built-in is checked too", func(t *testing.T) {
		// given: `_score` is stored with the api key `score`, which the
		// space's own Score holds
		f := newInstallGuardFixture(t)
		key := domain.RelationKey("_score")
		require.True(t, bundle.HasRelation(key))
		require.Equal(t, "score", bundle.MintApiSlug(key.String()))
		require.NotEqual(t, "score", bundle.ApiSlug(key.String()))
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "score", "Score"),
		})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{key.BundledURL()})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, key, got.Key)
		assert.Equal(t, "own", got.HolderId)
		f.assertNothingWritten(t)
	})

	t.Run("another object that carries the built-in's stored key is a holder, not the built-in", func(t *testing.T) {
		// given: a property object made from a document that stated the key
		// "author": it is not derived from that key, so its unique key is its own
		f := newInstallGuardFixture(t)
		impostor := ownProperty("ownId", bundle.RelationKeyAuthor.String(), "", "Author")
		impostor[bundle.RelationKeyUniqueKey] = domain.String("rel-68b1c0aa4e1f0d0011223344")
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{impostor})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		var held *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &held)
		assert.Equal(t, "ownId", held.HolderId)
		f.assertNothingWritten(t)
	})

	t.Run("an uninstalled built-in is not brought back over the holder", func(t *testing.T) {
		// given: the built-in was removed, then the space's own took the key
		f := newInstallGuardFixture(t)
		removed := liveBundledProperty(bundle.RelationKeyAuthor)
		removed[bundle.RelationKeyIsUninstalled] = domain.Bool(true)
		removed[bundle.RelationKeyIsArchived] = domain.Bool(true)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			removed,
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		f.assertNothingWritten(t)
	})
}

func relationKeysOf(t *model.ObjectType) []string {
	keys := make([]string, 0, len(t.RelationLinks))
	for _, link := range t.RelationLinks {
		keys = append(keys, link.Key)
	}
	return keys
}

func TestInstallBundledObjects_AllowedInstalls(t *testing.T) {
	t.Run("a built-in that is already live is an idempotent success", func(t *testing.T) {
		// given: a legacy space where both answer to the key already
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
			liveBundledProperty(bundle.RelationKeyAuthor),
		})

		// when
		ids, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		require.NoError(t, err)
		assert.Empty(t, ids)
		f.assertNothingWritten(t)
	})

	t.Run("a live built-in known by its derived unique key is an idempotent success", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		builtIn := liveBundledProperty(bundle.RelationKeyAuthor)
		builtIn[bundle.RelationKeyUniqueKey] = domain.String(bundle.RelationKeyAuthor.URL())
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{builtIn})

		// when
		ids, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		require.NoError(t, err)
		assert.Empty(t, ids)
		f.assertNothingWritten(t)
	})

	t.Run("a built-in nobody holds is installed", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "writer", "Writer"),
		})
		want := []string{bundle.RelationKeyAuthor.String()}

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, f.createdRelationKeys())
	})

	t.Run("import and restore install the exact identity over a holder", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})
		ctx := domain.WithBundledInstallPolicy(context.Background(), domain.KeepBundledIdentity)

		// when
		_, _, err := f.creator.InstallBundledObjects(ctx, f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		require.NoError(t, err)
		require.Len(t, f.created, 1)
		got := f.created[0].Details()
		assert.Equal(t, bundle.RelationKeyAuthor.String(), got.GetString(bundle.RelationKeyRelationKey))
		assert.Equal(t, bundle.RelationKeyAuthor.String(), f.created[0].UniqueKeyInternal())
		assert.Equal(t, bundle.RelationKeyAuthor.BundledURL(), got.GetString(bundle.RelationKeySourceObject))
	})

	t.Run("import and restore bring an archived built-in back under its own id over a holder", func(t *testing.T) {
		// given: the built-in Author was renamed and archived, then the
		// space's own took the key
		f := newInstallGuardFixture(t)
		key := bundle.RelationKeyAuthor
		archived := liveBundledProperty(key)
		archived[bundle.RelationKeyIsArchived] = domain.Bool(true)
		archived[bundle.RelationKeyIsUninstalled] = domain.Bool(true)
		archived[bundle.RelationKeyName] = domain.String("Renamed before the bin")
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			archived,
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})
		existing := smarttest.New(key.URL())
		st := existing.NewState()
		st.SetDetails(domain.NewDetailsFromMap(archived))
		require.NoError(t, existing.Apply(st))
		f.spc.EXPECT().Do(key.URL(), mock.Anything).RunAndReturn(func(_ string, apply func(smartblock.SmartBlock) error) error {
			return apply(existing)
		}).Once()
		// the index of this fixture does not follow the object, so the install
		// loop still sees no live row and tries to create the tree that exists
		f.spc.EXPECT().DeriveTreeObject(mock.Anything, mock.MatchedBy(func(params objectcache.TreeDerivationParams) bool {
			return params.Key.Marshal() == key.URL()
		})).Return(nil, treestorage.ErrTreeExists).Once()
		type unarchive struct {
			id         string
			isArchived bool
		}
		var unarchived []unarchive
		f.creator.archiver = archiverStub(func(_ session.Context, _ context.Context, id string, isArchived bool, _ bool) error {
			unarchived = append(unarchived, unarchive{id: id, isArchived: isArchived})
			return nil
		})
		ctx := domain.WithBundledInstallPolicy(context.Background(), domain.KeepBundledIdentity)
		wantIds := []string{key.URL()}
		wantUnarchived := []unarchive{{id: key.URL(), isArchived: false}}

		// when
		ids, _, err := f.creator.InstallBundledObjects(ctx, f.spc, []string{key.BundledURL()})

		// then: the original derived object carries the built-in definition again
		require.NoError(t, err)
		assert.Equal(t, wantIds, ids)
		assert.Equal(t, wantUnarchived, unarchived)
		got := existing.CombinedDetails()
		assert.Equal(t, bundle.MustGetRelation(key).Name, got.GetString(bundle.RelationKeyName))
		assert.Equal(t, key.String(), got.GetString(bundle.RelationKeyRelationKey))
		assert.Equal(t, key.BundledURL(), got.GetString(bundle.RelationKeySourceObject))
		assert.False(t, got.GetBool(bundle.RelationKeyIsUninstalled))
	})

	t.Run("a built-in that keeps its key everywhere is guarded like any other", func(t *testing.T) {
		// given: a row of the space's own spelled like a system property's api key
		f := newInstallGuardFixture(t)
		require.True(t, bundle.RelationKeepsApiSlug(bundle.RelationKeyLastModifiedDate))
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "last_modified_date", "Last modified date"),
		})
		want := &domain.BundledPropertyKeyHeldError{
			Key:        bundle.RelationKeyLastModifiedDate,
			HolderId:   "own",
			HolderKey:  "68b1c0aa4e1f0d0011223344",
			HolderName: "Last modified date",
		}

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyLastModifiedDate.BundledURL()})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, want, got)
		f.assertNothingWritten(t)
	})
}

func TestCreateRelation_BundledKey(t *testing.T) {
	bundledDetails := func(key domain.RelationKey) *domain.Details {
		return (&relationutils.Relation{Relation: bundle.MustGetRelation(key)}).ToDetails()
	}

	t.Run("creating under a held built-in key is refused", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})
		want := &domain.BundledPropertyKeyHeldError{
			Key:        bundle.RelationKeyAuthor,
			HolderId:   "own",
			HolderKey:  "68b1c0aa4e1f0d0011223344",
			HolderName: "Author",
		}

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       bundledDetails(bundle.RelationKeyAuthor),
		})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, want, got)
		f.assertNothingWritten(t)
	})

	t.Run("creating under a built-in key with another property's api key is refused", func(t *testing.T) {
		// given: genre is free, but the caller sends it the api key the
		// space's own Author answers to
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})
		details := bundledDetails(bundle.RelationKeyGenre)
		details.SetString(bundle.RelationKeyApiObjectKey, "author")
		want := &domain.BundledPropertyKeyHeldError{
			Key:        bundle.RelationKeyGenre,
			HolderId:   "own",
			HolderKey:  "68b1c0aa4e1f0d0011223344",
			HolderName: "Author",
		}

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       details,
		})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, want, got)
		f.assertNothingWritten(t)
	})

	t.Run("creating under a built-in key whose api key a live built-in was created with is refused", func(t *testing.T) {
		// given: Genre was created with the api key author
		f := newInstallGuardFixture(t)
		genre := liveBundledProperty(bundle.RelationKeyGenre)
		genre[bundle.RelationKeyApiObjectKey] = domain.String("author")
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{genre})

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       bundledDetails(bundle.RelationKeyAuthor),
		})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, bundle.RelationKeyAuthor, got.Key)
		assert.Equal(t, bundle.RelationKeyGenre.String(), got.HolderKey)
		f.assertNothingWritten(t)
	})

	t.Run("creating under a built-in key with the derived api key of a live built-in is refused", func(t *testing.T) {
		// given: the live Due date stores no api key and answers to due_date
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{liveBundledProperty(bundle.RelationKeyDueDate)})
		details := bundledDetails(bundle.RelationKeyGenre)
		details.SetString(bundle.RelationKeyApiObjectKey, "due_date")

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       details,
		})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, bundle.RelationKeyDueDate.String(), got.HolderKey)
		f.assertNothingWritten(t)
	})

	t.Run("creating under a built-in key with a free api key of the caller's keeps that api key", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		details := bundledDetails(bundle.RelationKeyGenre)
		details.SetString(bundle.RelationKeyApiObjectKey, "style")

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       details,
		})

		// then
		require.NoError(t, err)
		require.Len(t, f.created, 1)
		assert.Equal(t, "style", f.created[0].Details().GetString(bundle.RelationKeyApiObjectKey))
	})

	t.Run("creating under a free built-in key installs it", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		want := []string{bundle.RelationKeyAuthor.String()}

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       bundledDetails(bundle.RelationKeyAuthor),
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, f.createdRelationKeys())
	})

	t.Run("restore creates under a held built-in key", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})
		ctx := domain.WithBundledInstallPolicy(context.Background(), domain.KeepBundledIdentity)
		want := []string{bundle.RelationKeyAuthor.String()}

		// when
		_, _, err := f.service.CreateObject(ctx, apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       bundledDetails(bundle.RelationKeyAuthor),
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, f.createdRelationKeys())
	})
}

// A property the user creates in a client still takes the key of a built-in
// the space has not installed: the guard is about installs, not about mints.
func TestCreateRelation_OwnPropertyStillTakesUninstalledBuiltInKey(t *testing.T) {
	// given: a space without the built-in Author
	f := newInstallGuardFixture(t)
	f.expectWrites()
	details := domain.NewDetails()
	details.SetString(bundle.RelationKeyName, "Author")
	details.SetInt64(bundle.RelationKeyRelationFormat, int64(model.RelationFormat_longtext))

	// when
	_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
		ObjectTypeKey: bundle.TypeKeyRelation,
		Details:       details,
	})

	// then
	require.NoError(t, err)
	require.Len(t, f.created, 1)
	got := f.created[0].Details()
	assert.Equal(t, "author", got.GetString(bundle.RelationKeyApiObjectKey))
	assert.NotEqual(t, "author", got.GetString(bundle.RelationKeyRelationKey))
	assert.Empty(t, got.GetString(bundle.RelationKeySourceObject))
}

func TestCreateObjectType_HeldBuiltInProperties(t *testing.T) {
	newTypeDetails := func() *domain.Details {
		details := domain.NewDetails()
		details.SetString(bundle.RelationKeyName, "Recipe")
		return details
	}
	createType := func(ctx context.Context, f *installGuardFixture, details *domain.Details) error {
		_, _, err := f.service.CreateObject(ctx, apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyObjectType,
			Details:       details,
		})
		return err
	}
	// the built-in Tag is in the bin and the space's own Tag holds its key
	binnedTag := func() objectstore.TestObject {
		tag := liveBundledProperty(bundle.RelationKeyTag)
		tag[bundle.RelationKeyIsArchived] = domain.Bool(true)
		return tag
	}
	ownTag := func() objectstore.TestObject {
		return ownProperty("ownTag", "68b1c0aa4e1f0d0011223344", "tag", "Tag")
	}
	// createdTypes are the type trees written, as opposed to property installs
	createdTypes := func(f *installGuardFixture) []*state.State {
		var out []*state.State
		for _, st := range f.created {
			if st.Details().GetString(bundle.RelationKeyRelationKey) == "" {
				out = append(out, st)
			}
		}
		return out
	}

	t.Run("a name-only create leaves a held default out and the type is created", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{binnedTag(), ownTag()})
		wantFeatured := []string{bundle.RelationKeyType.URL(), bundle.RelationKeyBacklinks.URL()}

		// when
		err := createType(context.Background(), f, newTypeDetails())

		// then
		require.NoError(t, err)
		types := createdTypes(f)
		require.Len(t, types, 1)
		assert.Equal(t, wantFeatured, types[0].Details().GetStringList(bundle.RelationKeyRecommendedFeaturedRelations))
		for _, list := range recommendedRelationLists {
			assert.NotContains(t, types[0].Details().GetStringList(list), bundle.RelationKeyTag.URL())
		}
		// the built-in Tag is neither installed anew nor taken out of the bin
		assert.NotContains(t, f.createdRelationKeys(), bundle.RelationKeyTag.String())
		f.spc.AssertNotCalled(t, "Do", mock.Anything, mock.Anything)
		f.spc.AssertNotCalled(t, "DoCtx", mock.Anything, mock.Anything, mock.Anything)
		binned, err := f.objectStore.SpaceIndex(apiKeySpaceId).GetDetails(bundle.RelationKeyTag.URL())
		require.NoError(t, err)
		assert.True(t, binned.GetBool(bundle.RelationKeyIsArchived))
		// the space's own Tag is as it was
		own, err := f.objectStore.SpaceIndex(apiKeySpaceId).GetDetails("ownTag")
		require.NoError(t, err)
		assert.Equal(t, "tag", own.GetString(bundle.RelationKeyApiObjectKey))
		assert.Equal(t, "68b1c0aa4e1f0d0011223344", own.GetString(bundle.RelationKeyRelationKey))
	})

	t.Run("a free default is installed as before", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		wantFeatured := []string{bundle.RelationKeyType.URL(), bundle.RelationKeyBacklinks.URL(), bundle.RelationKeyTag.URL()}

		// when
		err := createType(context.Background(), f, newTypeDetails())

		// then
		require.NoError(t, err)
		assert.Contains(t, f.createdRelationKeys(), bundle.RelationKeyTag.String())
		types := createdTypes(f)
		require.Len(t, types, 1)
		assert.Equal(t, wantFeatured, types[0].Details().GetStringList(bundle.RelationKeyRecommendedFeaturedRelations))
	})

	for _, list := range recommendedRelationLists {
		t.Run("a held built-in the caller named in "+list.String()+" is refused and no type is created", func(t *testing.T) {
			// given
			f := newInstallGuardFixture(t)
			f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
				ownProperty("ownAuthor", "68b1c0aa4e1f0d0011223355", "author", "Author"),
			})
			details := newTypeDetails()
			details.SetStringList(list, []string{bundle.RelationKeyAuthor.BundledURL()})
			want := &domain.BundledPropertyKeyHeldError{
				Key:        bundle.RelationKeyAuthor,
				HolderId:   "ownAuthor",
				HolderKey:  "68b1c0aa4e1f0d0011223355",
				HolderName: "Author",
			}

			// when
			err := createType(context.Background(), f, details)

			// then
			var got *domain.BundledPropertyKeyHeldError
			require.ErrorAs(t, err, &got)
			assert.Equal(t, want, got)
			f.assertNothingWritten(t)
		})

		t.Run("a held built-in named in "+list.String()+" is refused when the regular list starts with an id of the space", func(t *testing.T) {
			// given: lists the fill would take as already filled
			f := newInstallGuardFixture(t)
			f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
				ownProperty("ownAuthor", "68b1c0aa4e1f0d0011223355", "author", "Author"),
			})
			details := newTypeDetails()
			details.SetStringList(bundle.RelationKeyRecommendedRelations, []string{"bafyOwnPropertyObjectId"})
			details.SetStringList(list, append(details.GetStringList(list), bundle.RelationKeyAuthor.BundledURL()))

			// when
			err := createType(context.Background(), f, details)

			// then
			var got *domain.BundledPropertyKeyHeldError
			require.ErrorAs(t, err, &got)
			assert.Equal(t, bundle.RelationKeyAuthor, got.Key)
			f.assertNothingWritten(t)
		})
	}

	t.Run("a held built-in the caller named is refused even when it is also a default", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{binnedTag(), ownTag()})
		details := newTypeDetails()
		details.SetStringList(bundle.RelationKeyRecommendedRelations, []string{bundle.RelationKeyTag.BundledURL()})

		// when
		err := createType(context.Background(), f, details)

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, bundle.RelationKeyTag, got.Key)
		assert.Equal(t, "ownTag", got.HolderId)
		f.assertNothingWritten(t)
	})

	t.Run("a free built-in the caller named is installed", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		details := newTypeDetails()
		details.SetStringList(bundle.RelationKeyRecommendedRelations, []string{bundle.RelationKeyAuthor.BundledURL()})

		// when
		err := createType(context.Background(), f, details)

		// then
		require.NoError(t, err)
		assert.Contains(t, f.createdRelationKeys(), bundle.RelationKeyAuthor.String())
	})

	t.Run("import and restore keep a held default and install it", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{ownTag()})
		ctx := domain.WithBundledInstallPolicy(context.Background(), domain.KeepBundledIdentity)
		wantFeatured := []string{bundle.RelationKeyType.URL(), bundle.RelationKeyBacklinks.URL(), bundle.RelationKeyTag.URL()}

		// when
		err := createType(ctx, f, newTypeDetails())

		// then
		require.NoError(t, err)
		assert.Contains(t, f.createdRelationKeys(), bundle.RelationKeyTag.String())
		types := createdTypes(f)
		require.Len(t, types, 1)
		assert.Equal(t, wantFeatured, types[0].Details().GetStringList(bundle.RelationKeyRecommendedFeaturedRelations))
	})

	t.Run("lists that are already filled are written as sent and install nothing", func(t *testing.T) {
		// given: ids of the space, the way the API and the type editor send them
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{ownTag()})
		details := newTypeDetails()
		wantRecommended := []string{"bafyOwnTagObjectId", bundle.RelationKeyTag.URL()}
		details.SetStringList(bundle.RelationKeyRecommendedRelations, wantRecommended)

		// when
		err := createType(context.Background(), f, details)

		// then
		require.NoError(t, err)
		require.Len(t, f.created, 1)
		assert.Empty(t, f.createdRelationKeys())
		assert.Equal(t, wantRecommended, f.created[0].Details().GetStringList(bundle.RelationKeyRecommendedRelations))
	})
}

// The guard takes any other live row answering to one of a built-in's
// spellings as a holder, a built-in's row included. That is only right while
// no two built-ins share a spelling.
func TestBundledPropertySpellingsAreDistinct(t *testing.T) {
	owner := map[string]domain.RelationKey{}
	for _, key := range bundle.ListRelationsKeys() {
		for _, spelling := range bundledPropertySpellings(key) {
			if other, ok := owner[spelling]; ok && other != key {
				t.Errorf("built-in properties %q and %q both answer to %q", other, key, spelling)
			}
			owner[spelling] = key
		}
	}
}
