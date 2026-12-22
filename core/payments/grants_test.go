package payments

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/auth/authproto"
	psp "github.com/anyproto/any-sync/paymentservice/paymentserviceproto"

	"github.com/anyproto/anytype-heart/core/payments/cache"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// countingGrants is the syncgrants component of the fixture: it counts ExpectGrants.
type countingGrants struct {
	syncgrants.Nop
	expected atomic.Int32
}

func (g *countingGrants) ExpectGrants() { g.expected.Add(1) }

// withSyncGrants registers the real syncgrants service of grants in place of the counting stub.
func withSyncGrants(grants *syncgrantstest.Fixture) fixtureOption {
	return func(c *fixtureConfig) { c.syncGrants = grants }
}

// refusedGrants is syncgrants for an account the nodes refuse both kinds of writes of.
func refusedGrants(t *testing.T) *syncgrantstest.Fixture {
	grants := syncgrantstest.New(t)
	grants.SetWritable(authproto.Permission_SyncWrite, "", false)
	grants.SetWritable(authproto.Permission_FileWrite, "", false)
	require.Equal(t, syncgrants.Account{}, grants.Account())
	return grants
}

func TestExpectGrants_EnforcedWithoutGrant(t *testing.T) {
	t.Run("V1: a grant-relevant change reaches the receipt client", func(t *testing.T) {
		// given
		grants := refusedGrants(t)
		fx := newFixture(t, withSyncGrants(grants))
		defer fx.finish(t)
		fetched := v1Status()
		fetched.Tier = uint32(psp.SubscriptionTier_TierExplorer)
		grants.Client.EXPECT().ExpectGrants().Times(1)

		// when
		fx.pollV1(t, convertMembershipData(v1Status()), fetched)
	})
	t.Run("V1: a change that is not grant-relevant asks for nothing", func(t *testing.T) {
		// given: no ExpectGrants is expected
		grants := refusedGrants(t)
		fx := newFixture(t, withSyncGrants(grants))
		defer fx.finish(t)
		fetched := v1Status()
		fetched.UserEmail = "bob@example.com"

		// when
		fx.pollV1(t, convertMembershipData(v1Status()), fetched)
	})
	t.Run("V2: a grant-relevant change reaches the receipt client", func(t *testing.T) {
		// given
		grants := refusedGrants(t)
		fx := newFixture(t, withV2(), withRealCache(t.TempDir()), withSyncGrants(grants))
		defer fx.finish(t)
		fx.commitStatus(v2Data())
		grants.Client.EXPECT().ExpectGrants().Times(1)

		// when
		fx.commitStatus(v2Data(owned("p1")))
	})
	t.Run("finalize: once on success", func(t *testing.T) {
		// given
		grants := refusedGrants(t)
		fx := newFixture(t, withSyncGrants(grants))
		fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress)
		fx.ppclient.EXPECT().FinalizeSubscription(gomock.Any(), gomock.Any()).Return(&psp.FinalizeSubscriptionResponse{}, nil)
		refreshed := expectBackgroundRefresh(fx)
		grants.Client.EXPECT().ExpectGrants().Times(1)

		// when
		_, err := fx.FinalizeSubscription(ctx, &pb.RpcMembershipFinalizeRequest{})

		// then
		require.NoError(t, err)
		waitForcedRefresh(t, refreshed)
		fx.finish(t)
	})
	t.Run("finalize: not on error", func(t *testing.T) {
		// given: no ExpectGrants is expected
		grants := refusedGrants(t)
		fx := newFixture(t, withSyncGrants(grants))
		defer fx.finish(t)
		fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress)
		fx.ppclient.EXPECT().FinalizeSubscription(gomock.Any(), gomock.Any()).Return(nil, errors.New("bad error"))

		// when
		_, err := fx.FinalizeSubscription(ctx, &pb.RpcMembershipFinalizeRequest{})

		// then
		require.Error(t, err)
	})
	t.Run("App Store verify: once on success", func(t *testing.T) {
		// given
		grants := refusedGrants(t)
		fx := newFixture(t, withSyncGrants(grants))
		fx.ppclient.EXPECT().VerifyAppStoreReceipt(gomock.Any(), gomock.Any()).Return(&psp.VerifyAppStoreReceiptResponse{}, nil)
		refreshed := expectBackgroundRefresh(fx)
		grants.Client.EXPECT().ExpectGrants().Times(1)

		// when
		_, err := fx.VerifyAppStoreReceipt(ctx, &pb.RpcMembershipVerifyAppStoreReceiptRequest{Receipt: "receipt"})

		// then
		require.NoError(t, err)
		waitForcedRefresh(t, refreshed)
		fx.finish(t)
	})
	t.Run("App Store verify: not on error", func(t *testing.T) {
		// given: no ExpectGrants is expected
		grants := refusedGrants(t)
		fx := newFixture(t, withSyncGrants(grants))
		defer fx.finish(t)
		fx.ppclient.EXPECT().VerifyAppStoreReceipt(gomock.Any(), gomock.Any()).Return(nil, psp.ErrUnknown)

		// when
		_, err := fx.VerifyAppStoreReceipt(ctx, &pb.RpcMembershipVerifyAppStoreReceiptRequest{Receipt: "receipt"})

		// then
		require.Error(t, err)
	})
	t.Run("a redeemed code reaches the receipt client", func(t *testing.T) {
		// given
		grants := refusedGrants(t)
		fx := newFixture(t, withSyncGrants(grants))
		fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress)
		fx.ppclient.EXPECT().CodeRedeem(gomock.Any(), gomock.Any()).Return(&psp.CodeRedeemResponse{Success: true}, nil)
		refreshed := expectBackgroundRefresh(fx)
		grants.Client.EXPECT().ExpectGrants().Times(1)

		// when
		_, err := fx.CodeRedeem(ctx, &pb.RpcMembershipCodeRedeemRequest{Code: "CODE"})

		// then
		require.NoError(t, err)
		waitForcedRefresh(t, refreshed)
		fx.finish(t)
	})
}

var testEthAddress = common.HexToAddress("0x55DCad916750C19C4Ec69D65Ff0317767B36cE90")

// expectBackgroundRefresh expects the forced refresh that finalize, App Store verify and code redeem start. Its cached
// membership is a first fill, so the refresh itself expects no grants.
func expectBackgroundRefresh(fx *fixture) chan struct{} {
	fx.cache.EXPECT().CacheGet().Return(&model.Membership{}, []*model.MembershipTierData{{}}, time.Now().Add(time.Hour), nil)
	fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(&psp.GetTiersResponse{Tiers: []*psp.TierData{{}}}, nil)
	return expectForcedRefresh(fx)
}

func TestExpectGrants_DirectCalls(t *testing.T) {
	t.Run("finalize: once on success", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress)
		fx.ppclient.EXPECT().FinalizeSubscription(gomock.Any(), gomock.Any()).Return(&psp.FinalizeSubscriptionResponse{}, nil)
		refreshed := expectBackgroundRefresh(fx)

		// when
		_, err := fx.FinalizeSubscription(ctx, &pb.RpcMembershipFinalizeRequest{})

		// then
		require.NoError(t, err)
		waitForcedRefresh(t, refreshed)
		fx.finish(t)
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("finalize: not on error", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress)
		fx.ppclient.EXPECT().FinalizeSubscription(gomock.Any(), gomock.Any()).Return(nil, errors.New("bad error"))

		// when
		_, err := fx.FinalizeSubscription(ctx, &pb.RpcMembershipFinalizeRequest{})

		// then
		require.Error(t, err)
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("App Store verify: once on success", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.ppclient.EXPECT().VerifyAppStoreReceipt(gomock.Any(), gomock.Any()).Return(&psp.VerifyAppStoreReceiptResponse{}, nil)
		refreshed := expectBackgroundRefresh(fx)

		// when
		_, err := fx.VerifyAppStoreReceipt(ctx, &pb.RpcMembershipVerifyAppStoreReceiptRequest{Receipt: "receipt"})

		// then
		require.NoError(t, err)
		waitForcedRefresh(t, refreshed)
		fx.finish(t)
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("App Store verify: not on error", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.ppclient.EXPECT().VerifyAppStoreReceipt(gomock.Any(), gomock.Any()).Return(nil, psp.ErrUnknown)

		// when
		_, err := fx.VerifyAppStoreReceipt(ctx, &pb.RpcMembershipVerifyAppStoreReceiptRequest{Receipt: "receipt"})

		// then
		require.Error(t, err)
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("code redeem: once on success", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress)
		fx.ppclient.EXPECT().CodeRedeem(gomock.Any(), gomock.Any()).Return(&psp.CodeRedeemResponse{Success: true}, nil)
		refreshed := expectBackgroundRefresh(fx)

		// when
		_, err := fx.CodeRedeem(ctx, &pb.RpcMembershipCodeRedeemRequest{Code: "CODE"})

		// then
		require.NoError(t, err)
		waitForcedRefresh(t, refreshed)
		fx.finish(t)
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("code redeem: not on error", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress)
		fx.ppclient.EXPECT().CodeRedeem(gomock.Any(), gomock.Any()).Return(nil, errors.New("bad error"))

		// when
		_, err := fx.CodeRedeem(ctx, &pb.RpcMembershipCodeRedeemRequest{Code: "CODE"})

		// then
		require.Error(t, err)
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("code redeem: not when the code is refused", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress)
		fx.ppclient.EXPECT().CodeRedeem(gomock.Any(), gomock.Any()).Return(&psp.CodeRedeemResponse{Success: false}, nil)

		// when
		_, err := fx.CodeRedeem(ctx, &pb.RpcMembershipCodeRedeemRequest{Code: "CODE"})

		// then
		require.Error(t, err)
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
}

func TestExpectGrants_V2PortalLink(t *testing.T) {
	t.Run("the link itself asks for nothing: the forced poll that sees a change does, once", func(t *testing.T) {
		// given: a known status, and a node that holds the poll's status call
		fx := newV2Fixture(t)
		fx.commitStatus(v2Data(owned("p1")))
		changed := statusResponse("p1", "p2")
		pollAsked := make(chan struct{})
		releasePoll := make(chan struct{})
		var asked sync.Once
		fx.ppclient2.EXPECT().WebAuth(gomock.Any(), gomock.Any()).Return(&psp.MembershipV2_WebAuthResponse{Url: "https://example.com"}, nil)
		fx.ppclient2.EXPECT().GetProducts(gomock.Any(), gomock.Any()).Return(productsResponse("p1"), nil).AnyTimes()
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
				asked.Do(func() { close(pollAsked) })
				<-releasePoll
				return changed, nil
			}).MinTimes(1)

		// when: the link is returned while the poll it started waits
		resp, err := fx.V2GetPortalLink(ctx, &pb.RpcMembershipV2GetPortalLinkRequest{})
		require.NoError(t, err)
		assert.Equal(t, "https://example.com", resp.Url)
		select {
		case <-pollAsked:
		case <-time.After(10 * time.Second):
			t.Fatal("the forced poll did not ask for the status")
		}
		direct := fx.grants.expected.Load()
		close(releasePoll)

		// then: nothing from the call itself, one from the poll's paired commit
		assert.Equal(t, int32(0), direct)
		require.Eventually(t, func() bool { return fx.grants.expected.Load() == 1 }, 10*time.Second, 5*time.Millisecond)
		fx.finish(t)
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
}

// v1Status is the membership the V1 tests start from.
func v1Status() *psp.GetSubscriptionResponse {
	return &psp.GetSubscriptionResponse{
		Tier:             uint32(psp.SubscriptionTier_TierBuilder1Year),
		Status:           psp.SubscriptionStatus_StatusActive,
		DateStarted:      uint64(timeNow.Unix()),
		DateEnds:         uint64(subsExpire.Unix()),
		IsAutoRenew:      true,
		PaymentMethod:    psp.PaymentMethod_MethodCrypto,
		RequestedAnyName: "alice.any",
		UserEmail:        "alice@example.com",
	}
}

// pollV1 runs one membership poll that finds cached in the cache and fetched on the node.
func (fx *fixture) pollV1(t *testing.T, cached *model.Membership, fetched *psp.GetSubscriptionResponse) {
	fx.cache.EXPECT().CacheGet().Return(cached, nil, time.Time{}, nil)
	fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(fetched, nil)
	fx.cache.EXPECT().CacheSet(mock.Anything, mock.Anything).Return(nil).Maybe()
	_, _, _, err := fx.service.fetchAndUpdate(ctx, true, false, true)
	require.NoError(t, err)
}

func TestExpectGrants_V1Poll(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*psp.GetSubscriptionResponse)
		want   int32
	}{
		{name: "a grant-relevant change calls it once: tier", change: func(r *psp.GetSubscriptionResponse) { r.Tier = uint32(psp.SubscriptionTier_TierExplorer) }, want: 1},
		{name: "a grant-relevant change calls it once: status", change: func(r *psp.GetSubscriptionResponse) { r.Status = psp.SubscriptionStatus_StatusPending }, want: 1},
		{name: "a grant-relevant change calls it once: end date", change: func(r *psp.GetSubscriptionResponse) { r.DateEnds++ }, want: 1},
		{name: "an email change does not", change: func(r *psp.GetSubscriptionResponse) { r.UserEmail = "bob@example.com" }},
		{name: "a newsletter change does not", change: func(r *psp.GetSubscriptionResponse) { r.SubscribeToNewsletter = true }},
		{name: "a name change does not", change: func(r *psp.GetSubscriptionResponse) { r.RequestedAnyName = "bob.any" }},
		{name: "a payment method change does not", change: func(r *psp.GetSubscriptionResponse) { r.PaymentMethod = psp.PaymentMethod_MethodCard }},
		{name: "an auto-renew change does not", change: func(r *psp.GetSubscriptionResponse) { r.IsAutoRenew = false }},
		{name: "a start date change does not", change: func(r *psp.GetSubscriptionResponse) { r.DateStarted++ }},
		{name: "no change does not", change: func(*psp.GetSubscriptionResponse) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newFixture(t)
			defer fx.finish(t)
			cached := convertMembershipData(v1Status())
			fetched := v1Status()
			tc.change(fetched)

			// when
			fx.pollV1(t, cached, fetched)

			// then
			assert.Equal(t, tc.want, fx.grants.expected.Load())
		})
	}
	t.Run("first fill: no call with an empty cache", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)

		// when
		fx.pollV1(t, nil, v1Status())

		// then
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("first fill: no call over a cleared cache", func(t *testing.T) {
		// given: a cleared cache holds a zero membership
		fx := newFixture(t)
		defer fx.finish(t)

		// when
		fx.pollV1(t, &model.Membership{}, v1Status())

		// then
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("a tiers-only change does not", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		cached := convertMembershipData(v1Status())
		fx.cache.EXPECT().CacheGet().Return(cached, []*model.MembershipTierData{{Id: 1}}, time.Time{}, nil)
		fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(&psp.GetTiersResponse{Tiers: []*psp.TierData{{Id: 2}}}, nil)
		fx.cache.EXPECT().CacheSet(mock.Anything, mock.Anything).Return(nil).Once()

		// when
		changed, _, _, err := fx.service.fetchAndUpdate(ctx, true, true, false)

		// then
		require.NoError(t, err)
		require.True(t, changed)
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("a tiers-only fetch first, then the first membership: no call", func(t *testing.T) {
		// given: the real cache, which keeps a zero membership next to the tiers
		fx := newFixture(t, withRealCache(t.TempDir()))
		defer fx.finish(t)
		fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(&psp.GetTiersResponse{Tiers: []*psp.TierData{{Id: 2}}}, nil)
		_, _, _, err := fx.service.fetchAndUpdate(ctx, true, true, false)
		require.NoError(t, err)

		// when
		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(v1Status(), nil)
		changed, _, _, err := fx.service.fetchAndUpdate(ctx, true, false, true)

		// then
		require.NoError(t, err)
		require.True(t, changed)
		assert.Equal(t, int32(0), fx.grants.expected.Load())

		// and the next grant-relevant change is seen against the stored membership
		next := v1Status()
		next.Tier = uint32(psp.SubscriptionTier_TierExplorer)
		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(next, nil)
		_, _, _, err = fx.service.fetchAndUpdate(ctx, true, false, true)
		require.NoError(t, err)
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("overlapping refreshes: the later one is compared with what the earlier one stored", func(t *testing.T) {
		// given: a refresh of tiers and membership has read the empty cache and waits for the tiers
		fx := newFixture(t, withRealCache(t.TempDir()))
		defer fx.finish(t)
		first := v1Status()
		second := v1Status()
		second.Tier = uint32(psp.SubscriptionTier_TierExplorer)
		tiersAsked := make(chan struct{})
		releaseTiers := make(chan struct{})
		fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, *psp.GetTiersRequestSigned) (*psp.GetTiersResponse, error) {
				close(tiersAsked)
				<-releaseTiers
				return &psp.GetTiersResponse{Tiers: []*psp.TierData{{Id: 2}}}, nil
			})
		gomock.InOrder(
			fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(first, nil),
			fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(second, nil),
		)
		slowDone := make(chan error, 1)
		go func() {
			_, _, _, err := fx.service.fetchAndUpdate(ctx, true, true, true)
			slowDone <- err
		}()
		select {
		case <-tiersAsked:
		case <-time.After(10 * time.Second):
			t.Fatal("the tiers were not asked for")
		}

		// when: another refresh stores the first membership, then the waiting one gets a changed one
		_, _, _, err := fx.service.fetchAndUpdate(ctx, true, false, true)
		require.NoError(t, err)
		afterFirst := fx.grants.expected.Load()
		close(releaseTiers)
		select {
		case err := <-slowDone:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("the waiting refresh did not end")
		}

		// then: the first membership was a first fill, the changed one is a change
		assert.Equal(t, int32(0), afterFirst)
		assert.Equal(t, int32(1), fx.grants.expected.Load())
		stored, _, _, err := fx.service.cache.CacheGet()
		require.NoError(t, err)
		assert.Equal(t, second.Tier, stored.Tier)
	})
	t.Run("overlapping tiers refreshes: an unchanged answer restores nothing", func(t *testing.T) {
		// given: the cache holds tiers A, and a poll that read them waits for the node
		fx := newFixture(t, withRealCache(t.TempDir()))
		defer fx.finish(t)
		tiersA := &psp.GetTiersResponse{Tiers: []*psp.TierData{{Id: 1}}}
		tiersB := &psp.GetTiersResponse{Tiers: []*psp.TierData{{Id: 2}}}
		pollAsked := make(chan struct{})
		releasePoll := make(chan struct{})
		gomock.InOrder(
			fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(tiersA, nil),
			fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).DoAndReturn(
				func(context.Context, *psp.GetTiersRequestSigned) (*psp.GetTiersResponse, error) {
					close(pollAsked)
					<-releasePoll
					return tiersA, nil
				}),
			fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).Return(tiersB, nil),
		)
		_, _, _, err := fx.service.fetchAndUpdate(ctx, true, true, false)
		require.NoError(t, err)
		type pollResult struct {
			changed bool
			err     error
		}
		pollDone := make(chan pollResult, 1)
		go func() {
			changed, _, _, err := fx.service.fetchAndUpdate(ctx, true, true, false)
			pollDone <- pollResult{changed: changed, err: err}
		}()
		select {
		case <-pollAsked:
		case <-time.After(10 * time.Second):
			t.Fatal("the poll did not ask for the tiers")
		}

		// when: another refresh stores tiers B, then the poll gets the tiers it began with
		_, _, _, err = fx.service.fetchAndUpdate(ctx, true, true, false)
		require.NoError(t, err)
		eventsBefore := len(fx.events.all())
		close(releasePoll)
		var poll pollResult
		select {
		case poll = <-pollDone:
		case <-time.After(10 * time.Second):
			t.Fatal("the poll did not end")
		}

		// then: the poll saw no change, so a forced poll goes on, and B stays
		require.NoError(t, poll.err)
		assert.False(t, poll.changed)
		assert.Len(t, fx.events.all(), eventsBefore)
		_, stored, _, err := fx.service.cache.CacheGet()
		require.NoError(t, err)
		require.Len(t, stored, 1)
		assert.Equal(t, uint32(2), stored[0].Id)
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("a refresh reads the cache once", func(t *testing.T) {
		// given: a second read would fail the mock
		fx := newFixture(t)
		defer fx.finish(t)
		fetched := v1Status()
		fetched.Tier = uint32(psp.SubscriptionTier_TierExplorer)
		fx.cache.EXPECT().CacheGet().Return(convertMembershipData(v1Status()), nil, time.Time{}, nil).Once()
		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(fetched, nil)
		fx.cache.EXPECT().CacheSet(mock.Anything, mock.Anything).Return(nil).Once()

		// when
		_, _, _, err := fx.service.fetchAndUpdate(ctx, true, false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("a cache that takes no writes: one call, not one per refresh", func(t *testing.T) {
		// given: the cache keeps the old membership whatever is written
		fx := newFixture(t)
		defer fx.finish(t)
		fetched := v1Status()
		fetched.Tier = uint32(psp.SubscriptionTier_TierExplorer)
		fx.cache.EXPECT().CacheGet().Return(convertMembershipData(v1Status()), nil, time.Time{}, nil)
		fx.cache.EXPECT().CacheSet(mock.Anything, mock.Anything).Return(errors.New("disk is full"))
		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(fetched, nil).Times(3)

		// when
		for range 3 {
			changed, _, _, err := fx.service.fetchAndUpdate(ctx, true, false, true)
			require.NoError(t, err)
			// the cache still differs: the refresh reports a change, as before
			require.True(t, changed)
		}

		// then
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("a cache that takes no writes: a change back to the cached membership is a change", func(t *testing.T) {
		// given: the cache keeps the old membership, and one refresh has fetched a changed one
		fx := newFixture(t)
		defer fx.finish(t)
		changedTier := v1Status()
		changedTier.Tier = uint32(psp.SubscriptionTier_TierExplorer)
		fx.cache.EXPECT().CacheGet().Return(convertMembershipData(v1Status()), nil, time.Time{}, nil)
		fx.cache.EXPECT().CacheSet(mock.Anything, mock.Anything).Return(errors.New("disk is full")).Maybe()
		gomock.InOrder(
			fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(changedTier, nil),
			fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(v1Status(), nil),
		)
		_, _, _, err := fx.service.fetchAndUpdate(ctx, true, false, true)
		require.NoError(t, err)
		require.Equal(t, int32(1), fx.grants.expected.Load())

		// when: the node answers with what the cache still holds
		changed, _, _, err := fx.service.fetchAndUpdate(ctx, true, false, true)

		// then: nothing changed for the cache, and the grant may have
		require.NoError(t, err)
		assert.False(t, changed)
		assert.Equal(t, int32(2), fx.grants.expected.Load())
	})
	t.Run("a change back is a change again", func(t *testing.T) {
		// given
		fx := newFixture(t, withRealCache(t.TempDir()))
		defer fx.finish(t)
		changedTier := v1Status()
		changedTier.Tier = uint32(psp.SubscriptionTier_TierExplorer)
		gomock.InOrder(
			fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(v1Status(), nil),
			fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(changedTier, nil),
			fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(changedTier, nil),
			fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(v1Status(), nil),
		)
		var got []int32

		// when
		for range 4 {
			_, _, _, err := fx.service.fetchAndUpdate(ctx, true, false, true)
			require.NoError(t, err)
			got = append(got, fx.grants.expected.Load())
		}

		// then: first fill, change, no change, change
		assert.Equal(t, []int32{0, 1, 1, 2}, got)
	})
	t.Run("a refresh canceled at shutdown publishes nothing", func(t *testing.T) {
		// given: the cache is closed and the calls to the node are canceled
		fx := newFixture(t)
		defer fx.finish(t)
		fx.cache.EXPECT().CacheGet().Return(nil, nil, time.Time{}, cache.ErrCacheDbError)
		fx.ppclient.EXPECT().GetAllTiers(gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, _ *psp.GetTiersRequestSigned) (*psp.GetTiersResponse, error) {
				return nil, ctx.Err()
			}).MaxTimes(1)
		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, _ *psp.GetSubscriptionRequestSigned) (*psp.GetSubscriptionResponse, error) {
				return nil, ctx.Err()
			}).MaxTimes(1)
		canceled, cancel := context.WithCancel(ctx)
		cancel()

		// when
		changed, _, _, err := fx.service.fetchAndUpdate(canceled, true, true, true)

		// then: no event, no cache write (the mock expects none), no call
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, changed)
		assert.Empty(t, fx.events.all())
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("a failed fetch does not", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.cache.EXPECT().CacheGet().Return(convertMembershipData(v1Status()), nil, time.Time{}, nil)
		fx.ppclient.EXPECT().GetSubscriptionStatus(gomock.Any(), gomock.Any()).Return(nil, errors.New("network error"))

		// when
		_, _, _, err := fx.service.fetchAndUpdate(ctx, true, false, true)

		// then
		require.Error(t, err)
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
}

// owned is a product of the account as the V2 status lists it.
func owned(id string) *model.MembershipV2PurchasedProduct {
	return &model.MembershipV2PurchasedProduct{
		Product:       &model.MembershipV2Product{Id: id, Name: "name of " + id},
		PurchaseInfo:  &model.MembershipV2PurchaseInfo{DateStarted: 100, DateEnds: 200, IsAutoRenew: true, Period: model.MembershipV2_Yearly},
		ProductStatus: &model.MembershipV2ProductStatus{Status: model.MembershipV2ProductStatus_StatusActive},
	}
}

func v2Data(products ...*model.MembershipV2PurchasedProduct) *model.MembershipV2Data {
	return &model.MembershipV2Data{Products: products}
}

// commitStatus commits one fetched V2 status, as the background loop does.
func (fx *fixture) commitStatus(data *model.MembershipV2Data) {
	seq := fx.v2AllocSeq(v2Status)
	fx.commitV2(ctx, []v2Result{{res: v2Status, seq: seq, status: data}}, false, false)
}

func TestExpectGrants_V2Poll(t *testing.T) {
	for _, tc := range []struct {
		name string
		next func() *model.MembershipV2Data
		want int32
	}{
		{name: "a grant-relevant change calls it once: a new product id", next: func() *model.MembershipV2Data { return v2Data(owned("p1"), owned("p2")) }, want: 1},
		{name: "a grant-relevant change calls it once: another product id", next: func() *model.MembershipV2Data { return v2Data(owned("p2")) }, want: 1},
		{name: "a grant-relevant change calls it once: no product left", next: func() *model.MembershipV2Data { return v2Data() }, want: 1},
		{name: "a grant-relevant change calls it once: a changed ProductStatus", next: func() *model.MembershipV2Data {
			p := owned("p1")
			p.ProductStatus.Status = model.MembershipV2ProductStatus_StatusPending
			return v2Data(p)
		}, want: 1},
		{name: "a grant-relevant change calls it once: a changed end date", next: func() *model.MembershipV2Data {
			p := owned("p1")
			p.PurchaseInfo.DateEnds++
			return v2Data(p)
		}, want: 1},
		{name: "a grant-relevant change calls it once: a changed start date", next: func() *model.MembershipV2Data {
			p := owned("p1")
			p.PurchaseInfo.DateStarted++
			return v2Data(p)
		}, want: 1},
		{name: "a grant-relevant change calls it once: a changed auto-renew", next: func() *model.MembershipV2Data {
			p := owned("p1")
			p.PurchaseInfo.IsAutoRenew = false
			return v2Data(p)
		}, want: 1},
		{name: "a grant-relevant change calls it once: a changed period", next: func() *model.MembershipV2Data {
			p := owned("p1")
			p.PurchaseInfo.Period = model.MembershipV2_Monthly
			return v2Data(p)
		}, want: 1},
		{name: "a grant-relevant change calls it once: one product more of the same kind", next: func() *model.MembershipV2Data { return v2Data(owned("p1"), owned("p1")) }, want: 1},
		{name: "a catalog-only change does not", next: func() *model.MembershipV2Data {
			p := owned("p1")
			p.Product.Name = "renamed"
			p.Product.Description = "described"
			p.Product.ColorStr = "red"
			p.Product.Offer = "offer"
			p.Product.IsUpgradeable = true
			p.Product.Features = &model.MembershipV2Features{StorageBytes: 1}
			p.Product.PricesYearly = []*model.MembershipV2Amount{{Currency: "USD", AmountCents: 100}}
			return v2Data(p)
		}},
		{name: "a change outside the owned products does not", next: func() *model.MembershipV2Data {
			d := v2Data(owned("p1"))
			d.TeamOwnerID = "team"
			d.NextInvoice = &model.MembershipV2Invoice{Date: 1}
			return d
		}},
		{name: "no change does not", next: func() *model.MembershipV2Data { return v2Data(owned("p1")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newV2Fixture(t)
			defer fx.finish(t)
			fx.commitStatus(v2Data(owned("p1")))
			require.Equal(t, int32(0), fx.grants.expected.Load())

			// when
			fx.commitStatus(tc.next())

			// then
			assert.Equal(t, tc.want, fx.grants.expected.Load())
		})
	}
	t.Run("a reorder alone does not", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)
		later := owned("p2")
		later.PurchaseInfo.DateEnds = 300
		fx.commitStatus(v2Data(owned("p1"), later, owned("p3")))

		// when
		fx.commitStatus(v2Data(owned("p3"), owned("p1"), later))

		// then
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("one product fewer of the same kind calls it once", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)
		fx.commitStatus(v2Data(owned("p1"), owned("p1"), owned("p2")))

		// when: the same set of kinds, another count
		fx.commitStatus(v2Data(owned("p2"), owned("p1")))

		// then
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("the same count with the kinds swapped calls it once", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)
		fx.commitStatus(v2Data(owned("p1"), owned("p1"), owned("p2")))

		// when
		fx.commitStatus(v2Data(owned("p1"), owned("p2"), owned("p2")))

		// then
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("first fill: no call", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)

		// when
		fx.commitStatus(v2Data(owned("p1")))

		// then
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("fetched with no products, then a first product: one call", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)
		fx.commitStatus(v2Data())
		require.Equal(t, int32(0), fx.grants.expected.Load())

		// when
		fx.commitStatus(v2Data(owned("p1")))

		// then
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("a products-only change does not", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)
		fx.commitStatus(v2Data(owned("p1")))
		commitProducts := func(ids ...string) {
			var products []*model.MembershipV2Product
			for _, id := range ids {
				products = append(products, &model.MembershipV2Product{Id: id})
			}
			seq := fx.v2AllocSeq(v2Products)
			fx.commitV2(ctx, []v2Result{{res: v2Products, seq: seq, products: products}}, false, false)
		}
		commitProducts("p1")

		// when
		commitProducts("p1", "p2")

		// then
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("a superseded response: no call", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)
		fx.commitStatus(v2Data(owned("p1")))
		older := fx.v2AllocSeq(v2Status)
		fx.commitStatus(v2Data(owned("p1")))

		// when: an older fetch answers late with other products
		fx.commitV2(ctx, []v2Result{{res: v2Status, seq: older, status: v2Data(owned("p2"))}}, false, false)

		// then
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("a failed fetch does not", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)
		fx.commitStatus(v2Data(owned("p1")))

		// when
		seq := fx.v2AllocSeq(v2Status)
		fx.commitV2(ctx, []v2Result{{res: v2Status, seq: seq, err: errors.New("network error")}}, false, false)

		// then
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
	t.Run("after a restart the stored status is the one compared with", func(t *testing.T) {
		// given
		dir := t.TempDir()
		fx := newFixture(t, withV2(), withRealCache(dir))
		fx.commitStatus(v2Data(owned("p1")))
		fx.finish(t)

		// when: the first answer after reopening differs from what was saved
		fx = newFixture(t, withV2(), withRealCache(dir))
		defer fx.finish(t)
		fx.commitStatus(v2Data(owned("p1"), owned("p2")))
		afterChange := fx.grants.expected.Load()
		fx.commitStatus(v2Data(owned("p1"), owned("p2")))

		// then
		assert.Equal(t, int32(1), afterChange)
		assert.Equal(t, int32(1), fx.grants.expected.Load())
	})
	t.Run("after a restart an unchanged status asks for nothing", func(t *testing.T) {
		// given
		dir := t.TempDir()
		fx := newFixture(t, withV2(), withRealCache(dir))
		fx.commitStatus(v2Data(owned("p1")))
		fx.finish(t)

		// when
		fx = newFixture(t, withV2(), withRealCache(dir))
		defer fx.finish(t)
		fx.commitStatus(v2Data(owned("p1")))

		// then
		assert.Equal(t, int32(0), fx.grants.expected.Load())
	})
}
