package payments

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/debugstat"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mock_ppclient "github.com/anyproto/any-sync/paymentservice/paymentserviceclient/mock"
	ppclient2 "github.com/anyproto/any-sync/paymentservice/paymentserviceclient2"
	mock_ppclient2 "github.com/anyproto/any-sync/paymentservice/paymentserviceclient2/mock"
	psp "github.com/anyproto/any-sync/paymentservice/paymentserviceproto"

	mock_emailcollector "github.com/anyproto/anytype-heart/core/payments/emailcollector/mock_emailcollector"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/files/filesync/mock_filesync"
	"github.com/anyproto/anytype-heart/core/nameservice/mock_nameservice"
	"github.com/anyproto/anytype-heart/core/payments/cache"
	"github.com/anyproto/anytype-heart/core/payments/cache/mock_cache"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/core/wallet/mock_wallet"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoreprovider"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/deletioncontroller/mock_deletioncontroller"
	"github.com/anyproto/anytype-heart/tests/testutil"
)

var ctx = context.Background()

var timeNow time.Time = time.Now().UTC()
var subsExpire time.Time = timeNow.Add(365 * 24 * time.Hour)

type mockGlobalNamesUpdater struct {
	lastGlobalName string
	callCount      int
}

func (u *mockGlobalNamesUpdater) UpdateOwnGlobalName(name string) {
	u.lastGlobalName = name
	u.callCount++
}

func (u *mockGlobalNamesUpdater) Init(*app.App) (err error) {
	return nil
}

func (u *mockGlobalNamesUpdater) Name() string {
	return ""
}

type fixture struct {
	a    *app.App
	ctrl *gomock.Controller
	// cache is the mock cache; nil with withRealCache
	cache                    *mock_cache.MockCacheService
	ppclient                 *mock_ppclient.MockAnyPpClientService
	ppclient2                *mock_ppclient2.MockAnyPpClientServiceV2
	wallet                   *mock_wallet.MockWallet
	eventSender              *mock_event.MockSender
	identitiesUpdater        *mockGlobalNamesUpdater
	multiplayerLimitsUpdater *mock_deletioncontroller.MockDeletionController
	fileLimitsUpdater        *mock_filesync.MockFileSync
	ns                       *mock_nameservice.MockService
	emailCollector           *mock_emailcollector.MockEmailCollector
	events                   *eventRecorder
	limitsNotifications      atomic.Int32
	grants                   *countingGrants

	*service
}

type fixtureConfig struct {
	v2 bool
	// realCacheDir: use the DB-backed cache in this directory
	realCacheDir string
	statService  *fakeStatService
	// syncGrants: the real syncgrants service over a mock receipt client,
	// in place of the counting stub
	syncGrants *syncgrantstest.Fixture
	// watchOpen answers WatchStatus; nil: the payment node has no stream
	watchOpen func(ctx context.Context) (ppclient2.StatusStream, error)
	// components are registered too; ppclient2, if set, replaces the mock
	components []app.Component
	ppclient2  app.Component
	localOnly  bool
}

// withStatService registers a debugstat service
func withStatService(f *fakeStatService) fixtureOption {
	return func(c *fixtureConfig) { c.statService = f }
}

// fakeStatService records registered providers
type fakeStatService struct {
	debugstat.StatService
	mu        sync.Mutex
	providers map[debugstat.StatProvider]bool
}

func (f *fakeStatService) Name() string                { return debugstat.CName }
func (f *fakeStatService) Init(*app.App) error         { return nil }
func (f *fakeStatService) Run(context.Context) error   { return nil }
func (f *fakeStatService) Close(context.Context) error { return nil }
func (f *fakeStatService) AddProvider(p debugstat.StatProvider) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.providers == nil {
		f.providers = map[debugstat.StatProvider]bool{}
	}
	f.providers[p] = true
}
func (f *fakeStatService) RemoveProvider(p debugstat.StatProvider) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.providers, p)
}
func (f *fakeStatService) has(p debugstat.StatProvider) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.providers[p]
}

type fixtureOption func(*fixtureConfig)

// withV2 enables membership V2 before the app starts, as AccountSelect does
func withV2() fixtureOption {
	return func(c *fixtureConfig) { c.v2 = true }
}

// withRealCache uses the DB-backed cache in dir (reuse dir to "restart")
func withRealCache(dir string) fixtureOption {
	return func(c *fixtureConfig) { c.realCacheDir = dir }
}

// withWatchOpen answers the status stream opens in place of "no stream"
func withWatchOpen(open func(ctx context.Context) (ppclient2.StatusStream, error)) fixtureOption {
	return func(c *fixtureConfig) { c.watchOpen = open }
}

// withLocalOnly starts the account in local-only mode
func withLocalOnly() fixtureOption {
	return func(c *fixtureConfig) { c.localOnly = true }
}

// withPPClient2 registers client, with the components it needs, in place of
// the V2 payment node mock
func withPPClient2(client app.Component, needs ...app.Component) fixtureOption {
	return func(c *fixtureConfig) { c.ppclient2, c.components = client, needs }
}

// eventRecorder records every broadcast event, so tests can assert the exact
// sequence
type eventRecorder struct {
	mu     sync.Mutex
	events []*pb.EventMessage
	// onEvent is called for every broadcast, in the sender's goroutine
	onEvent func()
}

func (r *eventRecorder) add(e *pb.Event) {
	r.mu.Lock()
	r.events = append(r.events, e.Messages...)
	onEvent := r.onEvent
	r.mu.Unlock()
	if onEvent != nil {
		onEvent()
	}
}

func (r *eventRecorder) all() []*pb.EventMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*pb.EventMessage(nil), r.events...)
}

func newFixture(t *testing.T, opts ...fixtureOption) *fixture {
	var cfg fixtureConfig
	for _, o := range opts {
		o(&cfg)
	}
	fx := &fixture{
		a:                 new(app.App),
		ctrl:              gomock.NewController(t),
		service:           New().(*service),
		identitiesUpdater: &mockGlobalNamesUpdater{},
		events:            &eventRecorder{},
		grants:            &countingGrants{},
	}

	var cacheComponent app.Component
	if cfg.realCacheDir != "" {
		dbProvider, err := anystoreprovider.NewInPath(cfg.realCacheDir)
		require.NoError(t, err)
		fx.a.Register(dbProvider)
		cacheComponent = cache.New()
	} else {
		fx.cache = mock_cache.NewMockCacheService(t)
		cacheComponent = testutil.PrepareMock(ctx, fx.a, fx.cache)
	}
	fx.ppclient = mock_ppclient.NewMockAnyPpClientService(fx.ctrl)
	fx.ppclient2 = mock_ppclient2.NewMockAnyPpClientServiceV2(fx.ctrl)
	fx.wallet = mock_wallet.NewMockWallet(t)
	fx.eventSender = mock_event.NewMockSender(t)
	fx.multiplayerLimitsUpdater = mock_deletioncontroller.NewMockDeletionController(t)
	fx.fileLimitsUpdater = mock_filesync.NewMockFileSync(t)
	fx.ns = mock_nameservice.NewMockService(t)
	fx.emailCollector = mock_emailcollector.NewMockEmailCollector(t)

	// init w mock
	SignKey := "psqF8Rj52Ci6gsUl5ttwBVhINTP8Yowc2hea73MeFm4Ek9AxedYSB4+r7DYCclDL4WmLggj2caNapFUmsMtn5Q=="
	decodedSignKey, err := crypto.DecodeKeyFromString(
		SignKey,
		crypto.UnmarshalEd25519PrivateKey,
		nil)

	assert.NoError(t, err)

	ak := accountdata.AccountKeys{
		PeerId:  "123",
		SignKey: decodedSignKey,
	}

	fx.wallet.EXPECT().Account().Return(&ak).Maybe()
	fx.wallet.EXPECT().GetAccountPrivkey().Return(decodedSignKey).Maybe()
	fx.wallet.EXPECT().RepoPath().Return(t.TempDir())

	fx.eventSender.EXPECT().Broadcast(mock.AnythingOfType("*pb.Event")).Run(fx.events.add).Maybe()
	// limits are refreshed by non-blocking notifications only
	fx.multiplayerLimitsUpdater.EXPECT().UpdateCoordinatorStatus().Run(func() { fx.limitsNotifications.Add(1) }).Maybe()
	fx.fileLimitsUpdater.EXPECT().RequestNodeUsageUpdate().Maybe()

	if cfg.watchOpen == nil {
		cfg.watchOpen = func(context.Context) (ppclient2.StatusStream, error) {
			return nil, ppclient2.ErrStatusWatchUnsupported
		}
	}
	fx.ppclient2.EXPECT().WatchStatus(gomock.Any()).DoAndReturn(cfg.watchOpen).AnyTimes()
	ppclient2Component := cfg.ppclient2
	if ppclient2Component == nil {
		ppclient2Component = testutil.PrepareMock(ctx, fx.a, fx.ppclient2)
	}
	networkMode := pb.RpcAccount_DefaultConfig
	if cfg.localOnly {
		networkMode = pb.RpcAccount_LocalOnly
	}
	for _, c := range cfg.components {
		fx.a.Register(c)
	}

	refreshIntervalSecs = 0
	if cfg.statService != nil {
		fx.a.Register(cfg.statService)
	}
	fx.a.Register(fx.service).
		Register(cacheComponent).
		Register(testutil.PrepareMock(ctx, fx.a, fx.ppclient)).
		Register(ppclient2Component).
		Register(testutil.PrepareMock(ctx, fx.a, fx.wallet)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.emailCollector)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.eventSender)).
		Register(fx.identitiesUpdater).
		Register(testutil.PrepareMock(ctx, fx.a, fx.multiplayerLimitsUpdater)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.fileLimitsUpdater)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.ns)).
		Register(&config.Config{DisableFileConfig: true, NetworkMode: networkMode, PeferYamuxTransport: true, EnableMembershipV2: cfg.v2})
	if cfg.syncGrants != nil {
		cfg.syncGrants.Register(fx.a)
	} else {
		fx.a.Register(fx.grants)
	}

	require.NoError(t, fx.a.Start(ctx))

	return fx
}

func (fx *fixture) finish(t *testing.T) {
	assert.NoError(t, fx.a.Close(ctx))
}

func TestFetchV2Products_Timeout(t *testing.T) {
	fx := newFixture(t)
	defer fx.finish(t)

	old := getProductsTimeout
	getProductsTimeout = 50 * time.Millisecond
	defer func() { getProductsTimeout = old }()

	fx.ppclient2.EXPECT().GetProducts(gomock.Any(), gomock.Any()).
		DoAndReturn(func(callCtx context.Context, _ *psp.MembershipV2_GetProductsRequest) (*psp.MembershipV2_GetProductsResponse, error) {
			select {
			case <-callCtx.Done(): // production wrapped ctx with getProductsTimeout
				return nil, callCtx.Err()
			case <-time.After(2 * time.Second): // safety net: proves the deadline did NOT propagate
				return nil, errors.New("ctx was not bounded by getProductsTimeout")
			}
		})

	start := time.Now()
	_, err := fx.fetchV2Products(context.Background())
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, elapsed, time.Second, "should return shortly after the deadline, not hang")
}

// TestGetSubscriptionStatus tests the cache-only RPC method
func TestGetStatus(t *testing.T) {
	t.Run("return default if cache is empty (cache-only RPC)", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		// RPC method only calls CacheGet() and returns empty status if cache is empty
		fx.cache.EXPECT().CacheGet().Return(nil, nil, time.Time{}, cache.ErrCacheDbError)

		resp, err := fx.GetSubscriptionStatus(ctx, &pb.RpcMembershipGetStatusRequest{})
		assert.NoError(t, err)
		assert.Equal(t, uint32(psp.SubscriptionTier_TierUnknown), resp.Data.Tier)
		assert.Equal(t, model.Membership_StatusUnknown, resp.Data.Status)
	})

	t.Run("returns cached values (cache-only RPC)", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		cachedStatus := &model.Membership{
			Tier:          uint32(psp.SubscriptionTier_TierExplorer),
			Status:        model.Membership_StatusActive,
			PaymentMethod: model.Membership_MethodCrypto,
		}

		fx.cache.EXPECT().CacheGet().Return(cachedStatus, nil, time.Time{}, nil)

		resp, err := fx.GetSubscriptionStatus(ctx, &pb.RpcMembershipGetStatusRequest{})
		assert.NoError(t, err)
		assert.Equal(t, cachedStatus.Tier, resp.Data.Tier)
		assert.Equal(t, cachedStatus.Status, resp.Data.Status)
	})
}

func TestFetchAndUpdateMembership(t *testing.T) {
	t.Run("network success updates cache and limits", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		fx.cache.EXPECT().CacheGet().Return(nil, nil, time.Time{}, cache.ErrCacheDbError)

		networkStatus := &psp.GetSubscriptionResponse{
			Tier:             uint32(psp.SubscriptionTier_TierExplorer),
			Status:           psp.SubscriptionStatus_StatusActive,
			DateStarted:      uint64(timeNow.Unix()),
			DateEnds:         uint64(subsExpire.Unix()),
			IsAutoRenew:      true,
			PaymentMethod:    psp.PaymentMethod_MethodCrypto,
			RequestedAnyName: "alice.any",
		}
		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(networkStatus, nil)
		fx.cache.EXPECT().CacheSet(mock.AnythingOfType("*model.Membership"), mock.Anything).Return(nil)

		changed, _, membership, err := fx.service.fetchAndUpdate(ctx, true, false, true)
		assert.NoError(t, err)
		assert.True(t, changed)
		// limits are refreshed through a non-blocking notification
		assert.Equal(t, int32(1), fx.limitsNotifications.Load())
		assert.Equal(t, uint32(psp.SubscriptionTier_TierExplorer), membership.Tier)
		assert.Equal(t, model.Membership_StatusActive, membership.Status)
	})

	t.Run("network failure with cache falls back to cached membership", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		cachedMembership := &model.Membership{
			Tier:   uint32(psp.SubscriptionTier_TierExplorer),
			Status: model.Membership_StatusActive,
		}
		fx.cache.EXPECT().CacheGet().Return(cachedMembership, nil, time.Time{}, nil)
		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(nil, errors.New("network error"))

		changed, _, membership, err := fx.service.fetchAndUpdate(ctx, true, false, true)
		assert.EqualError(t, err, "network error")
		assert.False(t, changed)
		assert.Equal(t, cachedMembership, membership)
	})

	t.Run("network failure without cache returns default membership", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		fx.cache.EXPECT().CacheGet().Return(nil, nil, time.Time{}, cache.ErrCacheDbError)
		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(nil, errors.New("network error"))

		changed, _, membership, err := fx.service.fetchAndUpdate(ctx, true, false, true)
		assert.EqualError(t, err, "network error")
		assert.False(t, changed)
		assert.Equal(t, uint32(psp.SubscriptionTier_TierUnknown), membership.Tier)
		assert.Equal(t, model.Membership_StatusUnknown, membership.Status)
	})

	t.Run("cache fresh and not forced skips network fetch", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		cachedMembership := &model.Membership{
			Tier:   uint32(psp.SubscriptionTier_TierBuilder1Year),
			Status: model.Membership_StatusActive,
		}
		expiration := time.Now().Add(10 * time.Minute)
		fx.cache.EXPECT().CacheGet().Return(cachedMembership, nil, expiration, nil)

		changed, _, membership, err := fx.service.fetchAndUpdate(ctx, false, false, true)
		assert.NoError(t, err)
		assert.False(t, changed)
		assert.Equal(t, cachedMembership, membership)
	})
}

// expectForcedRefresh expects the V1 status fetch of the forced refresh that
// purchase calls start in the background, and reports when it ran
func expectForcedRefresh(fx *fixture) chan struct{} {
	refreshed := make(chan struct{})
	fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, *psp.GetSubscriptionRequestSigned) (*psp.GetSubscriptionResponse, error) {
			close(refreshed)
			return &psp.GetSubscriptionResponse{PaymentMethod: psp.PaymentMethod_MethodNone}, nil
		})
	return refreshed
}

func waitForcedRefresh(t *testing.T, refreshed chan struct{}) {
	t.Helper()
	select {
	case <-refreshed:
	case <-time.After(10 * time.Second):
		t.Fatal("forced background refresh didn't run")
	}
}

func TestRegisterPaymentRequest(t *testing.T) {
	t.Run("fail if BuySubscription method fails", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90"))

		fx.ppclient.EXPECT().BuySubscription(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.BuySubscriptionResponse, error) {
			return nil, errors.New("bad error")
		}).MinTimes(1)

		// ethPrivateKey := ecdsa.PrivateKey{}
		// w.EXPECT().GetAccountEthPrivkey().Return(&ethPrivateKey)

		// Create a test request
		req := &pb.RpcMembershipRegisterPaymentRequestRequest{
			RequestedTier: uint32(psp.SubscriptionTier_TierBuilder1Year),
			PaymentMethod: model.Membership_MethodCrypto,
			NsName:        "something",
			NsNameType:    model.NameserviceNameType_AnyName,
		}

		// Call the function being tested
		_, err := fx.RegisterPaymentRequest(ctx, req)
		assert.Error(t, err)
	})

	t.Run("success", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90"))

		fx.ppclient.EXPECT().BuySubscription(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.BuySubscriptionResponse, error) {
			var out psp.BuySubscriptionResponse
			out.PaymentUrl = "https://xxxx.com"
			out.BillingID = "killbillingid"

			return &out, nil
		}).MinTimes(1)

		// Create a test request
		req := &pb.RpcMembershipRegisterPaymentRequestRequest{
			RequestedTier: uint32(psp.SubscriptionTier_TierBuilder1Year),
			PaymentMethod: model.Membership_MethodCrypto,
			NsName:        "something",
			NsNameType:    model.NameserviceNameType_AnyName,
		}

		// force refresh after RegisterPaymentRequest
		fx.cache.EXPECT().CacheGet().Return(&model.Membership{}, []*model.MembershipTierData{{}}, time.Now().Add(time.Hour), nil)
		// despite of being not expired, we refresh
		fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(&psp.GetTiersResponse{Tiers: []*psp.TierData{{}}}, nil)
		refreshed := expectForcedRefresh(fx)

		resp, err := fx.RegisterPaymentRequest(ctx, req)
		assert.NoError(t, err)
		waitForcedRefresh(t, refreshed)
		assert.Equal(t, "https://xxxx.com", resp.PaymentUrl)
		assert.Equal(t, "killbillingid", resp.BillingId)
		// what the link starts reaches the receipt client through the forced poll
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
}

func TestGetPortalURL(t *testing.T) {
	t.Run("fail if GetPortal method fails", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		fx.ppclient.EXPECT().GetSubscriptionPortalLink(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.GetSubscriptionPortalLinkResponse, error) {
			return nil, errors.New("bad error")
		}).MinTimes(1)

		// Create a test request
		req := &pb.RpcMembershipGetPortalLinkUrlRequest{}

		// Call the function being tested
		_, err := fx.GetPortalLink(ctx, req)
		assert.Error(t, err)
	})

	t.Run("success", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		fx.ppclient.EXPECT().GetSubscriptionPortalLink(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.GetSubscriptionPortalLinkResponse, error) {
			return &psp.GetSubscriptionPortalLinkResponse{
				PortalUrl: "https://xxxx.com",
			}, nil
		}).MinTimes(1)

		// Create a test request
		req := &pb.RpcMembershipGetPortalLinkUrlRequest{}
		// force refresh after RegisterPaymentRequest
		fx.cache.EXPECT().CacheGet().Return(&model.Membership{}, []*model.MembershipTierData{{}}, time.Now().Add(time.Hour), nil)
		// despite of being not expired, we refresh
		fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(&psp.GetTiersResponse{Tiers: []*psp.TierData{{}}}, nil)
		refreshed := expectForcedRefresh(fx)

		// Call the function being tested
		resp, err := fx.GetPortalLink(ctx, req)
		assert.NoError(t, err)
		assert.Equal(t, "https://xxxx.com", resp.PortalUrl)
		waitForcedRefresh(t, refreshed)
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
}

func TestGetVerificationEmail(t *testing.T) {
	t.Run("fail if SetRequest method fails", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		fx.emailCollector.EXPECT().SetRequest(
			&pb.RpcMembershipGetVerificationEmailRequest{
				Email:                   "some@mail.com",
				SubscribeToNewsletter:   true,
				InsiderTipsAndTutorials: false,
				IsOnboardingList:        true,
			},
		).Return(errors.New("bad error")).Once()

		// Create a test request
		req := &pb.RpcMembershipGetVerificationEmailRequest{}
		req.Email = "some@mail.com"
		req.SubscribeToNewsletter = true
		req.InsiderTipsAndTutorials = false
		req.IsOnboardingList = true

		// Call the function being tested
		_, err := fx.GetVerificationEmail(ctx, req)
		assert.Error(t, err)
	})

	t.Run("success", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		fx.emailCollector.EXPECT().SetRequest(
			&pb.RpcMembershipGetVerificationEmailRequest{
				Email:                   "some@mail.com",
				SubscribeToNewsletter:   true,
				InsiderTipsAndTutorials: false,
				IsOnboardingList:        true,
			},
		).Return(nil).Once()

		// Create a test request
		req := &pb.RpcMembershipGetVerificationEmailRequest{}
		req.Email = "some@mail.com"
		req.SubscribeToNewsletter = true
		req.IsOnboardingList = true

		// Call the function being tested
		resp, err := fx.GetVerificationEmail(ctx, req)
		assert.NoError(t, err)
		assert.Equal(t, pb.RpcMembershipGetVerificationEmailResponseErrorCode(0), resp.Error.Code)
	})
}

func TestVerifyEmailCode(t *testing.T) {
	t.Run("fail if VerifyEmail method fails", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		// no errors
		fx.ppclient.EXPECT().VerifyEmail(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.VerifyEmailResponse, error) {
			return nil, errors.New("bad error")
		}).MinTimes(1)

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90"))

		// Create a test request
		req := &pb.RpcMembershipVerifyEmailCodeRequest{}
		req.Code = "1234"

		// Call the function being tested
		_, err := fx.VerifyEmailCode(ctx, req)
		assert.Error(t, err)
	})

	t.Run("success", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		// no errors
		fx.ppclient.EXPECT().VerifyEmail(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.VerifyEmailResponse, error) {
			return &psp.VerifyEmailResponse{}, nil
		}).MinTimes(1)

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90"))

		// Create a test request
		req := &pb.RpcMembershipVerifyEmailCodeRequest{}
		req.Code = "1234"

		// Call the function being tested
		_, err := fx.VerifyEmailCode(ctx, req)
		assert.NoError(t, err)
	})
}

func TestFinalizeSubscription(t *testing.T) {
	t.Run("fail if FinalizeSubscription method fails", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		// no errors
		fx.ppclient.EXPECT().FinalizeSubscription(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.FinalizeSubscriptionResponse, error) {
			return nil, errors.New("bad error")
		}).MinTimes(1)

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90")).Once()

		// Create a test request
		req := &pb.RpcMembershipFinalizeRequest{}

		// Call the function being tested
		_, err := fx.FinalizeSubscription(ctx, req)
		assert.Error(t, err)
	})

	t.Run("success", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		// no errors
		fx.ppclient.EXPECT().FinalizeSubscription(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.FinalizeSubscriptionResponse, error) {
			return &psp.FinalizeSubscriptionResponse{}, nil
		}).MinTimes(1)

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90")).Once()

		// Create a test request
		req := &pb.RpcMembershipFinalizeRequest{}

		// force refresh after FinalizeSubscription
		fx.cache.EXPECT().CacheGet().Return(&model.Membership{}, []*model.MembershipTierData{{}}, time.Now().Add(time.Hour), nil)
		// despite of being not expired, we refresh
		fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(&psp.GetTiersResponse{Tiers: []*psp.TierData{{}}}, nil)
		refreshed := expectForcedRefresh(fx)

		// Call the function being tested
		_, err := fx.FinalizeSubscription(ctx, req)
		assert.NoError(t, err)
		waitForcedRefresh(t, refreshed)
	})
}

func TestGetTiers(t *testing.T) {
	t.Run("return empty if cache is empty (cache-only RPC)", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		// RPC method only calls CacheGet() and returns empty tiers if cache is empty
		fx.cache.EXPECT().CacheGet().Return(nil, nil, time.Time{}, cache.ErrCacheDbError)

		resp, err := fx.GetTiers(ctx, &pb.RpcMembershipGetTiersRequest{})
		assert.NoError(t, err)
		assert.Empty(t, resp.Tiers)
	})

	t.Run("returns cached tiers (cache-only RPC)", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		cachedTiers := []*model.MembershipTierData{
			{Id: 1, Name: "Explorer"},
			{Id: 2, Name: "Builder"},
		}
		fx.cache.EXPECT().CacheGet().Return(nil, cachedTiers, time.Time{}, nil)

		resp, err := fx.GetTiers(ctx, &pb.RpcMembershipGetTiersRequest{})
		assert.NoError(t, err)
		assert.Len(t, resp.Tiers, 2)
		assert.Equal(t, "Explorer", resp.Tiers[0].Name)
	})
}

func TestIsNameValid(t *testing.T) {
	t.Run("validation error", func(t *testing.T) {
		fx := newFixture(t)

		fx.ppclient.EXPECT().IsNameValid(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.IsNameValidResponse, error) {
			return &psp.IsNameValidResponse{
				Code: psp.IsNameValidResponse_HasInvalidChars,
			}, nil
		}).MinTimes(1)

		req := pb.RpcMembershipIsNameValidRequest{
			RequestedTier: 4,
			NsName:        "something",
			NsNameType:    model.NameserviceNameType_AnyName,
		}
		resp, err := fx.IsNameValid(ctx, &req)
		assert.NoError(t, err)
		assert.Equal(t, pb.RpcMembershipIsNameValidResponseError_HAS_INVALID_CHARS, resp.Error.Code)
	})

	t.Run("error if name is not available", func(t *testing.T) {
		fx := newFixture(t)

		fx.ppclient.EXPECT().IsNameValid(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.IsNameValidResponse, error) {
			return &psp.IsNameValidResponse{
				Code: psp.IsNameValidResponse_Valid,
			}, nil
		}).MinTimes(1)

		rr := &pb.RpcNameServiceResolveNameRequest{NsName: "something", NsNameType: 0}
		fx.ns.EXPECT().NameServiceResolveName(ctx, rr).Return(&pb.RpcNameServiceResolveNameResponse{
			Error: &pb.RpcNameServiceResolveNameResponseError{
				Code: pb.RpcNameServiceResolveNameResponseError_NULL,
			},
			Available: false,
		}, nil)

		req := pb.RpcMembershipIsNameValidRequest{
			RequestedTier: 4,
			NsName:        "something",
			NsNameType:    model.NameserviceNameType_AnyName,
		}
		_, err := fx.IsNameValid(ctx, &req)
		assert.Error(t, err)
	})

	t.Run("success if name is empty", func(t *testing.T) {
		fx := newFixture(t)

		fx.ppclient.EXPECT().IsNameValid(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.IsNameValidResponse, error) {
			return &psp.IsNameValidResponse{
				Code: psp.IsNameValidResponse_Valid,
			}, nil
		}).MinTimes(1)

		req := pb.RpcMembershipIsNameValidRequest{
			RequestedTier: 4,
			NsName:        "",
			NsNameType:    model.NameserviceNameType_AnyName,
		}
		resp, err := fx.IsNameValid(ctx, &req)
		assert.NoError(t, err)
		assert.Equal(t, pb.RpcMembershipIsNameValidResponseErrorCode(0), resp.Error.Code)
	})

	t.Run("success if name is available", func(t *testing.T) {
		fx := newFixture(t)

		fx.ppclient.EXPECT().IsNameValid(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.IsNameValidResponse, error) {
			return &psp.IsNameValidResponse{
				Code: psp.IsNameValidResponse_Valid,
			}, nil
		}).MinTimes(1)

		rr := &pb.RpcNameServiceResolveNameRequest{NsName: "something", NsNameType: 0}
		fx.ns.EXPECT().NameServiceResolveName(ctx, rr).Return(&pb.RpcNameServiceResolveNameResponse{
			Error: &pb.RpcNameServiceResolveNameResponseError{
				Code: pb.RpcNameServiceResolveNameResponseError_NULL,
			},
			Available: true,
		}, nil)

		req := pb.RpcMembershipIsNameValidRequest{
			RequestedTier: 4,
			NsName:        "something",
			NsNameType:    model.NameserviceNameType_AnyName,
		}
		resp, err := fx.IsNameValid(ctx, &req)
		assert.NoError(t, err)
		assert.Equal(t, pb.RpcMembershipIsNameValidResponseErrorCode(0), resp.Error.Code)
	})
}

func TestVerifyAppStoreReceipt(t *testing.T) {
	t.Run("fail if VerifyAppStoreReceipt fails", func(t *testing.T) {
		// given
		fx := newFixture(t)

		fx.ppclient.EXPECT().VerifyAppStoreReceipt(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.VerifyAppStoreReceiptResponse, error) {
			return nil, psp.ErrUnknown
		}).MinTimes(1)

		req := &pb.RpcMembershipVerifyAppStoreReceiptRequest{
			Receipt: "sjakflkajsfh.kajsflksadjflas.oicpvoxvpovi",
		}

		// when
		resp, err := fx.VerifyAppStoreReceipt(ctx, req)

		// then
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("success if VerifyAppStoreReceipt successes", func(t *testing.T) {
		// given
		fx := newFixture(t)

		fx.ppclient.EXPECT().VerifyAppStoreReceipt(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx interface{}, in interface{}) (*psp.VerifyAppStoreReceiptResponse, error) {
			return &psp.VerifyAppStoreReceiptResponse{}, nil
		}).MinTimes(1)
		// the forced window it opens polls in the background
		refreshed := expectBackgroundRefresh(fx)

		req := &pb.RpcMembershipVerifyAppStoreReceiptRequest{
			Receipt: "sjakflkajsfh.kajsflksadjflas.oicpvoxvpovi",
		}

		// when
		resp, err := fx.VerifyAppStoreReceipt(ctx, req)

		// then
		assert.NoError(t, err)
		waitForcedRefresh(t, refreshed)
		fx.finish(t)
		assert.Equal(t, pb.RpcMembershipVerifyAppStoreReceiptResponseErrorCode(0), resp.Error.Code)
	})
}

func TestCodeGetInfo(t *testing.T) {
	t.Run("should get code info successfully", func(t *testing.T) {
		// Given
		fx := newFixture(t)
		defer fx.finish(t)
		refreshIntervalSecs = 0

		code := "TEST-CODE-123"
		expectedTier := uint32(psp.SubscriptionTier_TierBuilder1Year)

		// Mock PP client response for CodeGetInfo
		fx.ppclient.EXPECT().
			CodeGetInfo(gomock.Any(), gomock.Any()).
			Return(&psp.CodeGetInfoResponse{
				Tier: expectedTier,
			}, nil)

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90")).Once()

		// CodeGetInfo internally calls GetSubscriptionStatus which is now cache-only
		// It will just return from cache or empty status (no network call)
		fx.cache.EXPECT().CacheGet().Return(nil, nil, time.Time{}, cache.ErrCacheDbError)

		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(nil, nil)
		// When
		resp, err := fx.CodeGetInfo(context.Background(), &pb.RpcMembershipCodeGetInfoRequest{
			Code: code,
		})

		// Then
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, expectedTier, resp.RequestedTier)
		assert.Equal(t, pb.RpcMembershipCodeGetInfoResponseError_NULL, resp.Error.Code)
	})

	t.Run("should return error if code is not found", func(t *testing.T) {
		// Given
		fx := newFixture(t)
		defer fx.finish(t)

		code := "TEST-CODE-123"

		// Mock PP client response
		fx.ppclient.EXPECT().
			CodeGetInfo(gomock.Any(), gomock.Any()).
			Return(&psp.CodeGetInfoResponse{
				Tier: 0,
			}, psp.ErrCodeNotFound)

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90")).Once()

		// When
		resp, err := fx.CodeGetInfo(context.Background(), &pb.RpcMembershipCodeGetInfoRequest{
			Code: code,
		})

		// Then
		require.Equal(t, psp.ErrCodeNotFound, err)
		require.Nil(t, resp)
	})
}

func TestCodeRedeemUpdatesGlobalNameOnlyWhenNsNameProvided(t *testing.T) {
	t.Run("updates global name when nsName is provided", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		code := "TEST-CODE-123"
		nsName := "alice"

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90"))
		fx.ppclient.EXPECT().CodeRedeem(gomock.Any(), gomock.Any()).Return(&psp.CodeRedeemResponse{
			Success: true,
		}, nil)

		// background forceRefresh started by CodeRedeem
		fx.cache.EXPECT().CacheGet().Return(&model.Membership{}, []*model.MembershipTierData{{}}, time.Now().Add(time.Hour), nil)
		fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(&psp.GetTiersResponse{Tiers: []*psp.TierData{{}}}, nil)
		refreshed := expectForcedRefresh(fx)

		// no extra expectations on cache/ppclient for background refresh; those calls are guarded by goroutines

		resp, err := fx.CodeRedeem(ctx, &pb.RpcMembershipCodeRedeemRequest{
			Code:       code,
			NsName:     nsName,
			NsNameType: model.NameserviceNameType_AnyName,
		})

		require.NoError(t, err)
		require.NotNil(t, resp)
		waitForcedRefresh(t, refreshed)
		assert.Equal(t, 1, fx.identitiesUpdater.callCount)
		assert.NotEmpty(t, fx.identitiesUpdater.lastGlobalName)
	})

	t.Run("does not update global name when nsName is empty", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)

		code := "TEST-CODE-123"

		fx.wallet.EXPECT().GetAccountEthAddress().Return(common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90"))
		fx.ppclient.EXPECT().CodeRedeem(gomock.Any(), gomock.Any()).Return(&psp.CodeRedeemResponse{
			Success: true,
		}, nil)

		// background forceRefresh started by CodeRedeem
		fx.cache.EXPECT().CacheGet().Return(&model.Membership{}, []*model.MembershipTierData{{}}, time.Now().Add(time.Hour), nil)
		fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(&psp.GetTiersResponse{Tiers: []*psp.TierData{{}}}, nil)
		refreshed := expectForcedRefresh(fx)

		resp, err := fx.CodeRedeem(ctx, &pb.RpcMembershipCodeRedeemRequest{
			Code:       code,
			NsName:     "",
			NsNameType: model.NameserviceNameType_AnyName,
		})

		require.NoError(t, err)
		require.NotNil(t, resp)
		waitForcedRefresh(t, refreshed)
		assert.Equal(t, 0, fx.identitiesUpdater.callCount)
	})
}

func TestRefreshControllerForceStopsAfterChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu        sync.Mutex
		callCount int
	)
	firstCall := make(chan struct{})
	forceDone := make(chan struct{})
	var (
		firstOnce sync.Once
		doneOnce  sync.Once
	)

	fetch := func(context.Context, bool) (bool, error) {
		mu.Lock()
		callCount++
		current := callCount
		mu.Unlock()

		firstOnce.Do(func() { close(firstCall) })

		if current == 3 {
			doneOnce.Do(func() { close(forceDone) })
			return true, nil
		}
		return false, nil
	}

	rc := newRefreshController(ctx, fetch, 50*time.Millisecond, 5*time.Millisecond)
	rc.interval = 200 * time.Millisecond
	rc.forceInterval = 5 * time.Millisecond
	rc.Start()
	defer rc.Stop()

	select {
	case <-firstCall:
	case <-time.After(time.Second):
		t.Fatal("initial periodic fetch was not triggered")
	}

	rc.Force(200 * time.Millisecond)

	select {
	case <-forceDone:
	case <-time.After(time.Second):
		t.Fatal("forced refresh did not finish with membership change")
	}

	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	total := callCount
	mu.Unlock()

	require.LessOrEqual(t, total, 3)
}
