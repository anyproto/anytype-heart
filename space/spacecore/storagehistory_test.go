package spacecore

import (
	"os"
	"path/filepath"
	"testing"

	anystore "github.com/anyproto/any-store"
	anystorev2 "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-store/v2/anyenc"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/spacepayloads"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/anystorage"
	"github.com/anyproto/anytype-heart/space/spacedomain"
	"github.com/stretchr/testify/require"
)

func TestPriorTechSpaceEvidenceInAccountRepository(t *testing.T) {
	ctx := t.Context()
	repo := t.TempDir()
	root := filepath.Join(repo, "spaceStoreNew")
	native := anystorage.New(root, &anystore.Config{})
	require.NoError(t, native.Init(new(app.App)))
	s := &service{wallet: wallet.NewWithRepoDirAndRandomKeys(repo), spaceStorageProvider: native}
	key := func() crypto.PrivKey {
		k, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		return k
	}
	payload := func(kind spacedomain.SpaceType) spacepayloads.SpaceCreatePayload {
		return spacepayloads.SpaceCreatePayload{SigningKey: key(), MasterKey: key(), MetadataKey: key(), ReadKey: crypto.NewAES(), SpaceType: string(kind), ReplicationKey: 1}
	}
	personal, err := spacepayloads.StoragePayloadForSpaceCreate(payload(spacedomain.SpaceTypeRegular))
	require.NoError(t, err)
	tech, err := spacepayloads.StoragePayloadForSpaceCreate(payload(spacedomain.SpaceTypeTech))
	require.NoError(t, err)
	id := tech.SpaceHeaderWithId.Id
	st, err := native.CreateSpaceStorage(ctx, personal)
	require.NoError(t, err)
	require.NoError(t, st.Close(ctx))
	// A pre-Tech layout has a real, reopenable personal store and no Tech Space evidence.
	ok, err := s.StorageExistsLocally(ctx, personal.SpaceHeaderWithId.Id)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = s.StorageExistsLocally(ctx, id)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = s.HasPriorSpaceStorage(id)
	require.NoError(t, err)
	require.False(t, ok)
	st, err = native.CreateSpaceStorage(ctx, tech)
	require.NoError(t, err)
	require.NoError(t, st.Close(ctx))
	ok, err = s.StorageExistsLocally(ctx, id)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, os.Rename(filepath.Join(root, id), filepath.Join(root, id+"_backup123")))
	native = anystorage.New(root, &anystore.Config{})
	require.NoError(t, native.Init(new(app.App)))
	s.spaceStorageProvider = native
	ok, err = s.StorageExistsLocally(ctx, id)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = s.HasPriorSpaceStorage(id)
	require.NoError(t, err)
	require.True(t, ok)
	conf, err := spacepayloads.StoragePayloadForSpaceCreate(payload(spacedomain.SpaceTypeTech))
	require.NoError(t, err)
	index := filepath.Join(repo, "objectstore", conf.SpaceHeaderWithId.Id)
	require.NoError(t, os.MkdirAll(index, 0700))
	indexDB, err := anystorev2.Open(ctx, filepath.Join(index, "objects.db"), nil)
	require.NoError(t, err)
	objects, err := indexDB.Collection(ctx, "objects")
	require.NoError(t, err)
	require.NoError(t, objects.Insert(ctx, anyenc.MustParseJson(`{"id":"prior-space-view"}`)))
	require.NoError(t, indexDB.Close())
	ok, err = s.HasPriorSpaceStorage(conf.SpaceHeaderWithId.Id)
	require.NoError(t, err)
	require.True(t, ok)
}
