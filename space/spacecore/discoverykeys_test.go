package spacecore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace/clientspaceproto"
	"github.com/anyproto/any-sync/commonspace/mock_commonspace"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl"
	"github.com/anyproto/any-sync/commonspace/spacestorage/mock_spacestorage"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/core/wallet/mock_wallet"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/mock_storage"
	"github.com/anyproto/anytype-heart/space/spacedomain"
)

// keysFixture is a service whose discovery keys are kept in a common
// database, over a storage mock that fails the test on any call it was not
// told to expect: a space database opened unasked is a WaitSpaceStorage.
type keysFixture struct {
	*service
	storage *mock_storage.MockClientStorage
	// rounds counts the re-exchange rounds the service started
	rounds atomic.Int32
}

// newKeysFixture builds the service of one run of the app over db, with
// onDisk as the spaces on disk.
func newKeysFixture(t *testing.T, db anystore.DB, onDisk []string) *keysFixture {
	t.Helper()
	s, _, _ := newAccountPeersService(t, nil, onDisk)
	fx := &keysFixture{service: s, storage: s.spaceStorageProvider.(*mock_storage.MockClientStorage)}
	s.discoveryKeys.keepIn(func() anystore.DB { return db })
	s.discoveryKeys.load()
	s.reexchange = newReexchanger(time.Millisecond, func() { fx.rounds.Add(1) })
	t.Cleanup(s.reexchange.close)
	return fx
}

// openCommonDb opens a common database that outlives the runs of one test.
func openCommonDb(t *testing.T) anystore.DB {
	t.Helper()
	db, err := anystore.Open(context.Background(), filepath.Join(t.TempDir(), "common.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// accountAcl builds in memory the ACL of a space the fixture's account owns:
// its first read key is readable to the account, as in a loaded space.
func accountAcl(t *testing.T, s *service) list.AclList {
	t.Helper()
	payload, err := s.deriveStoragePayload(spacedomain.SpaceTypeTech)
	require.NoError(t, err)
	aclStorage, err := list.NewInMemoryStorage(payload.AclWithId.Id, []*consensusRecord{payload.AclWithId})
	require.NoError(t, err)
	acl, err := list.BuildAclListWithIdentity(s.accountKeys, aclStorage, recordverifier.NewValidateFull())
	require.NoError(t, err)
	return acl
}

// answeringDevice is an own device's connection that answers a space
// exchange from the spaces it holds.
type answeringDevice struct {
	*connectedDevice
	// callerPeerId is the device id of the service that asks
	callerPeerId string
	keys         map[string][]byte
}

func (d *answeringDevice) DoDrpc(_ context.Context, do func(conn drpc.Conn) error) error {
	return do(answerConn{device: d})
}

type answerConn struct {
	drpc.Conn
	device *answeringDevice
}

func (c answerConn) Invoke(_ context.Context, _ string, _ drpc.Encoding, in, out drpc.Message) error {
	req, ok := in.(*clientspaceproto.SpaceExchangeV2Request)
	if !ok {
		return fmt.Errorf("unexpected request %T", in)
	}
	resp, ok := out.(*clientspaceproto.SpaceExchangeV2Response)
	if !ok {
		return fmt.Errorf("unexpected response %T", out)
	}
	ids := make([]string, 0, len(c.device.keys))
	for id := range c.device.keys {
		ids = append(ids, id)
	}
	// the device answers as the responder: the pair is (caller, device)
	_, resp.SpaceTokens = respondTokens(ids, c.device.keys, req.SpaceTokens, req.Nonce, c.device.callerPeerId, c.device.id)
	return nil
}

// withDeviceKey gives the fixture's wallet a device key and returns its peer
// id.
func withDeviceKey(t *testing.T, s *service) string {
	t.Helper()
	deviceKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	s.wallet.(*mock_wallet.MockWallet).EXPECT().GetDevicePrivkey().Return(deviceKey).Maybe()
	return deviceKey.GetPublic().PeerId()
}

func TestDiscoveryKeysAfterRestart(t *testing.T) {
	t.Run("a probe builds its token from the stored key and opens no space database", func(t *testing.T) {
		// given: an earlier run stored the key of spaceA; the storage mock
		// expects no WaitSpaceStorage
		db := openCommonDb(t)
		keyA := discoveryKeyFor(t, "spaceA")
		earlier := newKeysFixture(t, db, nil)
		require.True(t, earlier.discoveryKeys.remember("spaceA", keyA))
		fx := newKeysFixture(t, db, []string{"spaceA"})
		device := &answeringDevice{
			connectedDevice: connectDevice(fx.service, "dev"),
			callerPeerId:    withDeviceKey(t, fx.service),
			keys:            map[string][]byte{"spaceA": keyA},
		}
		fx.accountPeers.devicesMu.Lock()
		fx.accountPeers.deviceConn["dev"] = device
		fx.accountPeers.devicesMu.Unlock()

		// when
		answered := fx.probeDevice(t.Context(), device)

		// then
		require.True(t, answered)
		assert.Equal(t, []string{"dev"}, fx.peerStore.DevicePeerIds("spaceA"))
	})

	t.Run("a space without a known key is left out of the exchange", func(t *testing.T) {
		// given
		fx := newKeysFixture(t, openCommonDb(t), []string{"spaceA"})

		// when
		got := fx.discoveryKeys.DiscoveryKeys(t.Context(), []string{"spaceA"})

		// then
		assert.Empty(t, got)
	})
}

func TestLearnDiscoveryKey(t *testing.T) {
	t.Run("a loaded space keeps its key in the common database", func(t *testing.T) {
		// given
		db := openCommonDb(t)
		fx := newKeysFixture(t, db, nil)
		acl := accountAcl(t, fx.service)
		want, err := discoveryKeyOf(acl, "spaceL")
		require.NoError(t, err)

		// when
		fx.learnDiscoveryKey("spaceL", acl)

		// then: the next run knows it, and the spaces are exchanged again
		next := newKeysFixture(t, db, nil)
		assert.Equal(t, map[string][]byte{"spaceL": want}, next.discoveryKeys.DiscoveryKeys(t.Context(), []string{"spaceL"}))
		assert.Eventually(t, func() bool { return fx.rounds.Load() == 1 }, time.Second, time.Millisecond)
	})

	t.Run("a key that is known starts nothing", func(t *testing.T) {
		// given
		fx := newKeysFixture(t, openCommonDb(t), nil)
		acl := accountAcl(t, fx.service)
		fx.learnDiscoveryKey("spaceL", acl)
		require.Eventually(t, func() bool { return fx.rounds.Load() == 1 }, time.Second, time.Millisecond)

		// when
		fx.learnDiscoveryKey("spaceL", acl)

		// then
		time.Sleep(20 * time.Millisecond)
		assert.Equal(t, int32(1), fx.rounds.Load())
	})
}

func TestBackfillDiscoveryKeys(t *testing.T) {
	t.Run("a space is derived from storage once, and the next run opens nothing", func(t *testing.T) {
		// given: spaceB is on disk and was never loaded
		db := openCommonDb(t)
		first := newKeysFixture(t, db, []string{"spaceB"})
		acl := accountAcl(t, first.service)
		want, err := discoveryKeyOf(acl, "spaceB")
		require.NoError(t, err)
		ctrl := gomock.NewController(t)
		spaceStorage := mock_spacestorage.NewMockSpaceStorage(ctrl)
		payload, err := first.deriveStoragePayload(spacedomain.SpaceTypeTech)
		require.NoError(t, err)
		aclStorage, err := list.NewInMemoryStorage(payload.AclWithId.Id, []*consensusRecord{payload.AclWithId})
		require.NoError(t, err)
		spaceStorage.EXPECT().AclStorage().Return(aclStorage, nil)
		spaceStorage.EXPECT().Close(gomock.Any()).Return(nil)
		first.storage.EXPECT().WaitSpaceStorage(mock.Anything, "spaceB").Return(spaceStorage, nil).Once()

		// when
		first.backfillDiscoveryKeys(t.Context())
		next := newKeysFixture(t, db, []string{"spaceB"})
		next.backfillDiscoveryKeys(t.Context())

		// then: one re-exchange after the run that derived; the next run
		// knows the key and opened no space database
		assert.Equal(t, map[string][]byte{"spaceB": want}, next.discoveryKeys.DiscoveryKeys(t.Context(), []string{"spaceB"}))
		assert.Eventually(t, func() bool { return first.rounds.Load() == 1 }, time.Second, time.Millisecond)
		assert.Zero(t, next.rounds.Load())
	})

	t.Run("a stopped backfill derives nothing", func(t *testing.T) {
		// given
		fx := newKeysFixture(t, openCommonDb(t), []string{"spaceB"})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		// when
		fx.backfillDiscoveryKeys(ctx)

		// then: the storage mock saw no WaitSpaceStorage
		assert.Empty(t, fx.discoveryKeys.DiscoveryKeys(t.Context(), []string{"spaceB"}))
	})
}

func TestDiscoveryKeyNegativeCache(t *testing.T) {
	t.Run("a context that ended is not held against the space", func(t *testing.T) {
		// given: the first derivation runs out of time, the second fails
		fx := newKeysFixture(t, openCommonDb(t), nil)
		fx.storage.EXPECT().WaitSpaceStorage(mock.Anything, "spaceC").Return(nil, context.DeadlineExceeded).Once()
		fx.storage.EXPECT().WaitSpaceStorage(mock.Anything, "spaceC").Return(nil, errors.New("broken")).Once()

		// when
		_, timedOut := fx.discoveryKeys.get(t.Context(), "spaceC")
		_, broken := fx.discoveryKeys.get(t.Context(), "spaceC")
		_, again := fx.discoveryKeys.get(t.Context(), "spaceC")

		// then: storage was asked again after the timeout, not after the
		// failure
		require.ErrorIs(t, timedOut, context.DeadlineExceeded)
		require.Error(t, broken)
		assert.NotErrorIs(t, broken, context.DeadlineExceeded)
		assert.ErrorIs(t, again, errDiscoveryKeyFailedRecently)
	})
}

// memorySyncAcl is the sync ACL of a loaded space over an ACL in memory. It
// answers what a discovery key is derived from; any other call panics.
type memorySyncAcl struct {
	syncacl.SyncAcl
	acl list.AclList
}

func (a memorySyncAcl) RLock()                   { a.acl.RLock() }
func (a memorySyncAcl) RUnlock()                 { a.acl.RUnlock() }
func (a memorySyncAcl) Id() string               { return a.acl.Id() }
func (a memorySyncAcl) AclState() *list.AclState { return a.acl.AclState() }

func TestExchangeDiscoveryKeys(t *testing.T) {
	// withLoadedSpace gives the fixture a space cache holding id, loaded,
	// over acl; any other space it is asked to load fails the test.
	withLoadedSpace := func(t *testing.T, fx *keysFixture, id string, acl list.AclList) {
		t.Helper()
		sp := mock_commonspace.NewMockSpace(gomock.NewController(t))
		sp.EXPECT().Acl().Return(memorySyncAcl{acl: acl}).AnyTimes()
		sp.EXPECT().Close().Return(nil).AnyTimes()
		fx.spaceCache = ocache.New(func(_ context.Context, loadId string) (ocache.Object, error) {
			if loadId != id {
				t.Errorf("space %s loaded for its discovery key", loadId)
				return nil, errors.New("unexpected load")
			}
			return &AnySpace{Space: sp}, nil
		})
		t.Cleanup(func() { _ = fx.spaceCache.Close() })
		_, err := fx.spaceCache.Get(t.Context(), id)
		require.NoError(t, err)
	}

	t.Run("a loaded space without a known key is sent with the key of its ACL in memory", func(t *testing.T) {
		// given: spaceJ is loaded, and its key was not known at the load
		db := openCommonDb(t)
		fx := newKeysFixture(t, db, nil)
		acl := accountAcl(t, fx.service)
		want, err := discoveryKeyOf(acl, "spaceJ")
		require.NoError(t, err)
		withLoadedSpace(t, fx, "spaceJ", acl)

		// when
		got := fx.exchangeDiscoveryKeys(t.Context(), []string{"spaceJ", "spaceN"})

		// then: spaceN, not loaded, is left out and was not loaded; the key
		// is stored, and the spaces are exchanged again
		assert.Equal(t, map[string][]byte{"spaceJ": want}, got)
		next := newKeysFixture(t, db, nil)
		assert.Equal(t, map[string][]byte{"spaceJ": want}, next.discoveryKeys.DiscoveryKeys(t.Context(), []string{"spaceJ"}))
		assert.Eventually(t, func() bool { return fx.rounds.Load() == 1 }, time.Second, time.Millisecond)
	})
}
