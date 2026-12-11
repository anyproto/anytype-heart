package spacecore

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	anystore "github.com/anyproto/any-store"
	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/spacepayloads"
	"go.uber.org/zap"

	// nolint: misspell
	"github.com/anyproto/any-sync/commonspace/clientspaceproto"
	commonconfig "github.com/anyproto/any-sync/commonspace/config"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/peermanager"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/coordinator/coordinatorclient"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/server"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/block/object/treesyncer"
	"github.com/anyproto/anytype-heart/core/syncstatus/objectsyncstatus"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoreprovider"
	"github.com/anyproto/anytype-heart/space/spacecore/keyvalueobserver"
	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
	"github.com/anyproto/anytype-heart/space/spacecore/storage"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/anystorage"
	"github.com/anyproto/anytype-heart/space/spacedomain"
)

const (
	CName = "client.space.spacecore"
)

var log = logger.NewNamed(CName)

// ErrSpaceOffloaded is what a load of a space whose local data is being removed, or is gone, gets.
// To a peer it reads as a missing space.
var ErrSpaceOffloaded = fmt.Errorf("space is offloaded: %w", spacesyncproto.ErrSpaceMissing)

type ctxKey int

const OptsKey ctxKey = iota

type Opts struct {
	SignKey crypto.PrivKey
}

func New() SpaceCoreService {
	return &service{}
}

type PoolManager interface {
	UnaryPeerPool() pool.Pool
	StreamPeerPool() pool.Pool
}

type SpaceCoreService interface {
	Create(ctx context.Context, spaceType spacedomain.SpaceType, replicationKey uint64, metadataPayload []byte) (*AnySpace, error)
	Derive(ctx context.Context, spaceType spacedomain.SpaceType) (space *AnySpace, err error)
	DeriveID(ctx context.Context, spaceType spacedomain.SpaceType) (id string, err error)
	CreateOneToOneSpace(ctx context.Context, bPk crypto.PubKey) (space *AnySpace, err error)
	Delete(ctx context.Context, spaceId string) (err error)
	Get(ctx context.Context, id string) (*AnySpace, error)
	Pick(ctx context.Context, id string) (*AnySpace, error)
	CloseSpace(ctx context.Context, id string) error
	// ForbidLoad keeps the space from loading until AllowLoad: its local data is being removed, or is
	// gone. A peer's request loads a space too, and the cache never closes a space by itself, so a
	// sync node's request that comes while the space is removed would bring it back for good.
	ForbidLoad(id string)
	// AllowLoad lets the space load again: the space is loaded to be used, or created again
	AllowLoad(id string)
	IsLoadForbidden(id string) bool
	StorageExistsLocally(ctx context.Context, spaceId string) (exists bool, err error)
	// NodeAnsweredSpaceMissing reports whether the last answer of a node
	// responsible for the space, to a pull of it, was that the space does not
	// exist. An answer of a LAN peer or an own device never counts.
	NodeAnsweredSpaceMissing(spaceId string) bool
	app.ComponentRunnable
}

type service struct {
	conf                 commonconfig.Config
	spaceCache           ocache.OCache
	accountKeys          *accountdata.AccountKeys
	nodeConf             nodeconf.Service
	commonSpace          commonspace.SpaceService
	coordinator          coordinatorclient.CoordinatorClient
	wallet               wallet.Wallet
	spaceStorageProvider storage.ClientStorage
	streamPool           streampool.StreamPool
	peerStore            peerstore.PeerStore
	peerService          peerservice.PeerService
	// addrBook installs LAN addresses next to own-device tickets; nil in
	// tests that do not register it, where the peer service is written
	// directly, as before the book
	addrBook *accountp2p.AddrBook
	// devices is the own-device layer over iroh; nil when not registered
	devices deviceLayer
	// headSyncStats counts head sync with own devices over iroh; nil-safe
	headSyncStats *accountp2p.HeadSyncStats
	poolManager   PoolManager
	// held caches the spaces on disk for the asks of own devices (heldOf)
	held heldSpaces
	// peerEvents reports the connections this package opens outside the
	// pool to the peer observer; a no-op without one
	peerEvents peerobserver.Notifier
	// rec counts the LAN side of P2P between own devices (net/p2pstats);
	// nil in tests that build the service by hand (see recorder)
	rec p2pobs.Recorder
	// lastDisplaced is the iroh connection of each device that a LAN
	// connection was last counted as taking over from, held weakly
	// (displacedMu)
	displacedMu   sync.Mutex
	lastDisplaced map[string]displacedRef
	// probeDeviceExchange and beforeDevicePublish are seams for tests
	probeDeviceExchange func(ctx context.Context, p peer.Peer, ids []string) ([]string, error)
	beforeDevicePublish func()
	discoveryKeys       *discoveryKeySource
	// keyWork is the background work on the discovery keys: the backfill,
	// and the keys of loaded spaces
	keyWork keyWork
	// peerDiscoveryObserver is the recovery status tracker, when registered
	peerDiscoveryObserver PeerDiscoveryObserver
	// pullObserver is the same tracker, fed with SpacePull progress
	pullObserver commonspace.PullObserver
	pullTracker  *pullTracker

	// GO-7492: the derived tech space in every outbound exchange request, and
	// a re-exchange with known LAN peers once our own space list changes
	techSpaceOnce sync.Once
	techSpace     techSpaceExchange
	reexchange    *reexchanger
	ownMu         sync.Mutex
	lastOwn       *localdiscovery.OwnAddresses
	// peerIPs is each LAN peer's last known addresses, so an exchange can
	// tell it only our addresses on its subnets (GO-7580); guarded by ownMu
	peerIPs map[string][]netip.Addr
	// localAddrsMu guards localPeers and serializes installing a LAN peer's
	// address list, from discovery, an inbound exchange and route expiry;
	// taken before ownMu, never held across an RPC or a pool call
	localAddrsMu sync.Mutex
	// localPeers is where each LAN peer's dial list comes from (GO-7581)
	localPeers map[string]*localPeerAddrs
	// localAddrsClosed: the service closed, nothing is installed any more
	localAddrsClosed bool
	// exchangeFn is the outbound handshake with one peer (shared spaces, and
	// whether the result is a v2 proof); a seam for tests
	exchangeFn func(ctx context.Context, peerId string, own *localdiscovery.OwnAddresses) (shared []string, proof bool, err error)
	// accountPeers and knownSpaces make a proven account peer a pull
	// candidate for every space we know of but do not hold yet
	accountPeers *accountPeers
	knownSpaces  knownSpaceIdsProvider

	// forbiddenLoads is the spaces ForbidLoad keeps from loading
	forbiddenLoadsMu sync.Mutex
	forbiddenLoads   map[string]struct{}

	dbsAreFlushing     atomic.Bool
	componentCtx       context.Context
	componentCtxCancel context.CancelFunc

	pubsubCloser spaceCloser
}

// spaceCloser lets space close/eviction notify the pubsub component without a
// package cycle (core/pubsub imports spacecore); resolved by name at Init.
type spaceCloser interface {
	CloseSpace(spaceId string)
}

// pubsubCName mirrors core/pubsub.CName (import cycle).
const pubsubCName = "client.pubsub"

func (s *service) Init(a *app.App) (err error) {
	s.componentCtx, s.componentCtxCancel = context.WithCancel(context.Background())

	conf := a.MustComponent(config.CName).(*config.Config)
	s.conf = conf.GetSpace()
	s.accountKeys = a.MustComponent(accountservice.CName).(accountservice.Service).Account()
	s.nodeConf = a.MustComponent(nodeconf.CName).(nodeconf.Service)
	s.commonSpace = a.MustComponent(commonspace.CName).(commonspace.SpaceService)
	s.wallet = a.MustComponent(wallet.CName).(wallet.Wallet)
	s.coordinator = a.MustComponent(coordinatorclient.CName).(coordinatorclient.CoordinatorClient)
	s.poolManager = a.MustComponent(peermanager.CName).(PoolManager)
	s.peerEvents = peerobserver.FromApp(a)
	s.rec = p2pobs.FromApp(a)
	s.spaceStorageProvider = a.MustComponent(spacestorage.CName).(storage.ClientStorage)
	s.discoveryKeys = newDiscoveryKeySource(s.spaceStorageProvider, s.accountKeys)
	if provider, err := app.GetComponent[anystoreprovider.Provider](a); err == nil {
		// the keys outlive the run: no start opens a space database for them
		s.discoveryKeys.keepIn(provider.GetCommonDb)
		s.discoveryKeys.load()
	}
	s.peerStore = a.MustComponent(peerstore.CName).(peerstore.PeerStore)
	s.peerService = a.MustComponent(peerservice.CName).(peerservice.PeerService)
	localDiscovery := a.MustComponent(localdiscovery.CName).(localdiscovery.LocalDiscovery)
	localDiscovery.SetNotifier(s)
	s.peerDiscoveryObserver = lookupPeerDiscoveryObserver(a)
	s.pullTracker = newPullTracker(lookupPullObserver(a), s.nodeConf.NodeIds, func() string { return s.techSpaceExchangeInfo().id })
	s.pullObserver = s.pullTracker
	s.exchangeFn = s.exchangeOutbound
	s.reexchange = newReexchanger(reexchangeWindow, s.exchangeWithKnownPeers)
	s.accountPeers = newAccountPeers()
	s.knownSpaces = lookupKnownSpaces(a)
	s.addrBook, _ = a.Component(accountp2p.AddrBookCName).(*accountp2p.AddrBook)
	s.headSyncStats, _ = a.Component(accountp2p.HeadSyncStatsCName).(*accountp2p.HeadSyncStats)
	if devices, ok := a.Component(accountp2p.CName).(*accountp2p.Service); ok {
		s.devices = devices
		devices.AddObserver(s)
	}
	s.peerStore.AddObserver(func(peerId string, _, _ []string, removed bool) {
		if removed {
			s.forgetLocalPeer(peerId)
			s.forgetPeerIPs(peerId)
			// the LAN entry is gone: an own device's ticket takes over
			s.setLANActive(peerId, false)
		}
	})
	s.spaceCache = ocache.New(
		s.loadSpace,
		ocache.WithLogger(log.Sugar()),
		ocache.WithGCPeriod(time.Minute),
		ocache.WithTTL(time.Duration(s.conf.GCTTL)*time.Second),
	)
	s.streamPool = a.MustComponent(streampool.CName).(streampool.StreamPool)
	s.pubsubCloser, _ = a.Component(pubsubCName).(spaceCloser)
	err = spacesyncproto.DRPCRegisterSpaceSync(a.MustComponent(server.CName).(server.DRPCServer), &rpcHandler{s})
	if err != nil {
		return
	}
	return clientspaceproto.DRPCRegisterClientSpace(a.MustComponent(server.CName).(server.DRPCServer), &rpcHandler{s})
}

func (s *service) Name() (name string) {
	return CName
}

func (s *service) Run(ctx context.Context) (err error) {
	if s.devices != nil {
		s.runDeviceReprobe()
	}
	s.runDiscoveryKeyBackfill()
	return
}

// deriveStoragePayload builds the derived space payload with the v0 header
// builder. commonspace.DeriveSpace/DeriveId switched to the v1 builder, which
// content-addresses a different header and therefore yields a different space
// id for the same keys — every existing account would stop finding its
// personal and tech spaces. Both builders stay available upstream, so heart
// pins the v0 one until an id-continuity strategy exists.
func (s *service) deriveStoragePayload(spaceType spacedomain.SpaceType) (spacestorage.SpaceStorageCreatePayload, error) {
	return spacepayloads.StoragePayloadForSpaceDerive(spacepayloads.SpaceDerivePayload{
		SigningKey: s.wallet.GetAccountPrivkey(),
		MasterKey:  s.wallet.GetMasterKey(),
		SpaceType:  string(spaceType),
	})
}

func (s *service) Derive(ctx context.Context, spaceType spacedomain.SpaceType) (space *AnySpace, err error) {
	storageCreate, err := s.deriveStoragePayload(spaceType)
	if err != nil {
		return nil, fmt.Errorf("derive storage payload: %w", err)
	}
	if err = spacepayloads.ValidateSpaceStorageCreatePayload(storageCreate); err != nil {
		return nil, fmt.Errorf("validate storage payload: %w", err)
	}
	store, err := s.spaceStorageProvider.CreateSpaceStorage(ctx, storageCreate)
	if err != nil {
		if !errors.Is(err, spacestorage.ErrSpaceStorageExists) {
			return nil, fmt.Errorf("create space storage: %w", err)
		}
	} else if err = store.Close(ctx); err != nil {
		return nil, fmt.Errorf("close space storage: %w", err)
	}
	obj, err := s.spaceCache.Get(ctx, storageCreate.SpaceHeaderWithId.Id)
	if err != nil {
		return
	}
	return obj.(*AnySpace), nil
}

func (s *service) CreateOneToOneSpace(ctx context.Context, bPk crypto.PubKey) (space *AnySpace, err error) {
	id, err := s.commonSpace.DeriveOneToOneSpace(ctx, s.wallet.GetAccountPrivkey(), bPk)
	if err != nil {
		err = fmt.Errorf("derive one to one: %w", err)
		return
	}

	// the one-to-one space with this identity may have been deleted earlier in this run
	s.AllowLoad(id)
	obj, err := s.spaceCache.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return obj.(*AnySpace), nil
}

func (s *service) CloseSpace(ctx context.Context, id string) error {
	if s.pubsubCloser != nil {
		s.pubsubCloser.CloseSpace(id)
	}
	_, err := s.spaceCache.Remove(ctx, id)
	return err
}

func (s *service) DeriveID(ctx context.Context, spaceType spacedomain.SpaceType) (id string, err error) {
	storageCreate, err := s.deriveStoragePayload(spaceType)
	if err != nil {
		return "", fmt.Errorf("derive storage payload: %w", err)
	}
	return storageCreate.SpaceHeaderWithId.Id, nil
}

func (s *service) Create(ctx context.Context, spaceType spacedomain.SpaceType, replicationKey uint64, metadataPayload []byte) (container *AnySpace, err error) {
	metadataPrivKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	if err != nil {
		return nil, fmt.Errorf("generate metadata key: %w", err)
	}
	payload := spacepayloads.SpaceCreatePayload{
		SigningKey:     s.wallet.GetAccountPrivkey(),
		MasterKey:      s.wallet.GetMasterKey(),
		ReadKey:        crypto.NewAES(),
		MetadataKey:    metadataPrivKey,
		SpaceType:      string(spaceType),
		ReplicationKey: replicationKey,
		Metadata:       metadataPayload,
	}
	id, err := s.commonSpace.CreateSpace(ctx, payload)
	if err != nil {
		return
	}
	obj, err := s.spaceCache.Get(ctx, id)
	if err != nil {
		return
	}
	return obj.(*AnySpace), nil
}

func (s *service) Get(ctx context.Context, id string) (space *AnySpace, err error) {
	// validate space ids before the cache, which loads, and may pull, by id
	if !spacedomain.ValidSpaceId(id) {
		return nil, fmt.Errorf("get space: %w", spacedomain.ErrInvalidSpaceId)
	}
	v, err := s.spaceCache.Get(ctx, id)
	if err != nil {
		return
	}
	return v.(*AnySpace), nil
}

func (s *service) Pick(ctx context.Context, id string) (space *AnySpace, err error) {
	if !spacedomain.ValidSpaceId(id) {
		return nil, fmt.Errorf("pick space: %w", spacedomain.ErrInvalidSpaceId)
	}
	v, err := s.spaceCache.Pick(ctx, id)
	if err != nil {
		return
	}
	return v.(*AnySpace), nil
}

func (s *service) StorageExistsLocally(ctx context.Context, spaceId string) (exists bool, err error) {
	st, err := s.spaceStorageProvider.WaitSpaceStorage(ctx, spaceId)
	if err != nil && !errors.Is(err, spacestorage.ErrSpaceStorageMissing) {
		return false, err
	}
	if errors.Is(err, spacestorage.ErrSpaceStorageMissing) {
		return false, nil
	}
	err = st.Close(ctx)
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *service) Delete(ctx context.Context, spaceId string) (err error) {
	networkID := s.nodeConf.Configuration().NetworkId
	delConf, err := coordinatorproto.PrepareDeleteConfirmation(s.accountKeys.SignKey, spaceId, s.accountKeys.PeerId, networkID)
	if err != nil {
		return
	}
	err = s.coordinator.SpaceDelete(ctx, spaceId, delConf)
	if err != nil {
		err = convertCoordError(err)
		return
	}
	return
}

func (s *service) ForbidLoad(id string) {
	s.forbiddenLoadsMu.Lock()
	defer s.forbiddenLoadsMu.Unlock()
	if s.forbiddenLoads == nil {
		s.forbiddenLoads = make(map[string]struct{})
	}
	s.forbiddenLoads[id] = struct{}{}
}

func (s *service) AllowLoad(id string) {
	s.forbiddenLoadsMu.Lock()
	defer s.forbiddenLoadsMu.Unlock()
	delete(s.forbiddenLoads, id)
}

func (s *service) IsLoadForbidden(id string) bool {
	s.forbiddenLoadsMu.Lock()
	defer s.forbiddenLoadsMu.Unlock()
	_, ok := s.forbiddenLoads[id]
	return ok
}

func (s *service) loadSpace(ctx context.Context, id string) (value ocache.Object, err error) {
	// before anything else: a load pulls a space that is not on disk
	if s.IsLoadForbidden(id) {
		return nil, ErrSpaceOffloaded
	}
	// about to pull: every proven account peer is a candidate for this space
	if s.accountPeers != nil {
		s.refreshProvenPeers(id)
	}
	kvObserver := keyvalueobserver.New()
	statusService := objectsyncstatus.NewSyncStatusService()
	deps := commonspace.Deps{
		TreeSyncer:   treesyncer.NewTreeSyncer(id),
		SyncStatus:   statusService,
		Indexer:      kvObserver,
		PullObserver: s.pullObserver,
	}
	if res, ok := ctx.Value(OptsKey).(Opts); ok && res.SignKey != nil {
		// TODO: [stream] replace with real peer id
		pk, _, err := crypto.GenerateRandomEd25519KeyPair()
		if err != nil {
			return nil, err
		}
		acc := &accountdata.AccountKeys{
			PeerKey: pk,
			SignKey: res.SignKey,
			PeerId:  pk.GetPublic().PeerId(),
		}
		deps.AccountService = &customAccountService{acc}
	}
	// a pull under this ctx may only store the space that was asked for
	cc, err := s.commonSpace.NewSpace(anystorage.CtxWithExpectedSpaceId(ctx, id), id, deps)

	if err != nil {
		return
	}
	s.held.invalidate()
	// the space is on disk now: candidacy for it ends until the exchange
	// confirms it, and AllSpaceIds grew, so known LAN peers get a re-exchange
	// (coalesced; never inline, we are inside the cache load)
	if s.accountPeers != nil {
		s.refreshProvenPeers()
	}
	if s.reexchange != nil {
		s.reexchange.trigger()
	}
	ns, err := newAnySpace(cc, kvObserver)
	if err != nil {
		return
	}
	if err = ns.Init(ctx); err != nil {
		return
	}
	// the ACL is in memory now: its discovery key costs no database open
	s.learnDiscoveryKeyOfLoaded(id, ns.Space)
	return ns, nil
}

func (s *service) getOpenedSpaceIds() (ids []string) {
	s.spaceCache.ForEach(func(v ocache.Object) (isContinue bool) {
		ids = append(ids, v.(commonspace.Space).Id())
		return true
	})
	return
}

func (s *service) Close(ctx context.Context) (err error) {
	s.componentCtxCancel()
	s.keyWork.close()
	if s.reexchange != nil {
		s.reexchange.close()
	}
	s.closeLocalPeerAddrs()
	return s.spaceCache.Close()
}

// flushWaitSlack bounds how long Flush may wait past the per-DB timeout. SQLite does not
// promptly honor context cancellation inside a checkpoint, so a plain wg.Wait() can overrun
// by minutes on throttled mobile background I/O (GO-7393).
const flushWaitSlack = time.Second * 2

func (s *service) Flush(timeout time.Duration, waitPending bool, mode anystore.FlushMode) {
	if !s.dbsAreFlushing.CompareAndSwap(false, true) {
		return
	}

	var dbs []anystore.DB
	s.spaceCache.ForEach(func(v ocache.Object) (isContinue bool) {
		if space, ok := v.(commonspace.Space); ok {
			dbs = append(dbs, space.Storage().AnyStore())
		}
		return true
	})
	var idleDuration time.Duration
	if waitPending {
		idleDuration = time.Millisecond * 50
	}

	wg := &sync.WaitGroup{}
	for _, db := range dbs {
		wg.Add(1)
		go func(db anystore.DB) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(s.componentCtx, timeout)
			defer cancel()
			err := db.Flush(ctx, idleDuration, mode)
			if err != nil {
				log.With(zap.Error(err)).Error("failed to flush db")
			}
		}(db)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		// unlock the next flush only after the goroutines actually finished
		s.dbsAreFlushing.Store(false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout + flushWaitSlack):
		log.With(zap.Int("dbs", len(dbs)), zap.Duration("timeout", timeout)).Warn("flush overran its budget, returning early")
	}
}
