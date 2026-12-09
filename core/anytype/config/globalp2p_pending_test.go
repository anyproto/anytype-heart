package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pb"
)

// clockAt sets the clock of the withdrawal stamps.
func clockAt(t *testing.T, at time.Time) {
	t.Helper()
	before := globalP2PNow
	t.Cleanup(func() { globalP2PNow = before })
	globalP2PNow = func() time.Time { return at }
}

type pendingWant struct {
	Since time.Time
	Owed  bool
}

func pendingOf(c *Config) pendingWant {
	since, owed := c.GlobalP2PWithdrawalPendingSince()
	return pendingWant{since, owed}
}

func TestGlobalP2PWithdrawalPendingSince(t *testing.T) {
	t.Setenv("ANY_SYNC_NETWORK", "")
	day1 := time.Unix(1_800_000_000, 0)
	day2 := day1.Add(24 * time.Hour)
	day3 := day2.Add(24 * time.Hour)
	newRepo := func(t *testing.T) (string, func(t *testing.T, pref pb.RpcAccountGlobalP2PPreference) *Config) {
		repo := t.TempDir()
		return repo, func(t *testing.T, pref pb.RpcAccountGlobalP2PPreference) *Config {
			c := New()
			c.RequestedGlobalP2P = pref
			require.NoError(t, c.initFromFileAndEnv(repo))
			return c
		}
	}

	t.Run("a device that is published and did not opt out owes nothing", func(t *testing.T) {
		// given
		_, start := newRepo(t)
		clockAt(t, day1)
		c := start(t, pb.RpcAccount_GlobalP2PUseSaved)
		want := pendingWant{}

		// when
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-a", true))

		// then
		assert.Equal(t, want, pendingOf(c))
	})
	t.Run("an opt-out at runtime makes the withdrawal owed from then on, across restarts", func(t *testing.T) {
		// given: published on day 1
		_, start := newRepo(t)
		clockAt(t, day1)
		c := start(t, pb.RpcAccount_GlobalP2PUseSaved)
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-a", true))
		want := pendingWant{Since: day2, Owed: true}

		// when: opted out on day 2, restarted on day 3
		clockAt(t, day2)
		require.NoError(t, c.SetGlobalP2POptOut(true))
		got := pendingOf(c)
		clockAt(t, day3)
		restarted := start(t, pb.RpcAccount_GlobalP2PUseSaved)

		// then: the debt keeps the day it arose
		assert.Equal(t, want, got)
		assert.Equal(t, want, pendingOf(restarted))
	})
	t.Run("a start that opts out makes it owed from that start", func(t *testing.T) {
		// given
		_, start := newRepo(t)
		clockAt(t, day1)
		require.NoError(t, start(t, pb.RpcAccount_GlobalP2PUseSaved).SetGlobalP2PPublishedOn("set-a", true))
		want := pendingWant{Since: day2, Owed: true}

		// when
		clockAt(t, day2)
		c := start(t, pb.RpcAccount_GlobalP2PDisabled)

		// then
		assert.Equal(t, want, pendingOf(c))
	})
	t.Run("a marker without stamps is owed from the first start that sees it", func(t *testing.T) {
		// given: an opted-out device whose marker was written before the stamps
		repo, start := newRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(repo, globalP2POptOutFile), []byte("off\n"), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(repo, globalP2PPublishedFile), []byte(`{"version":1,"relaySets":["set-a"]}`), 0600))
		want := pendingWant{Since: day2, Owed: true}

		// when: first seen on day 2, started again on day 3
		clockAt(t, day2)
		first := pendingOf(start(t, pb.RpcAccount_GlobalP2PUseSaved))
		clockAt(t, day3)
		second := pendingOf(start(t, pb.RpcAccount_GlobalP2PUseSaved))

		// then
		assert.Equal(t, want, first)
		assert.Equal(t, want, second, "the age started over at the second start")
	})
	t.Run("a marker in the plain format is owed everywhere from the first start that sees it", func(t *testing.T) {
		// given
		repo, start := newRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(repo, globalP2POptOutFile), []byte("off\n"), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(repo, globalP2PPublishedFile), []byte("this device is in the account record\n"), 0600))
		want := pendingWant{Since: day1, Owed: true}

		// when
		clockAt(t, day1)
		first := pendingOf(start(t, pb.RpcAccount_GlobalP2PUseSaved))
		clockAt(t, day3)
		second := pendingOf(start(t, pb.RpcAccount_GlobalP2PUseSaved))

		// then
		assert.Equal(t, want, first)
		assert.Equal(t, want, second)
	})
	t.Run("settling a set clears its stamp and leaves the others", func(t *testing.T) {
		// given: set a owed since day 1, set b since day 2
		_, start := newRepo(t)
		clockAt(t, day1)
		c := start(t, pb.RpcAccount_GlobalP2PUseSaved)
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-a", true))
		require.NoError(t, c.SetGlobalP2POptOut(true))
		clockAt(t, day2)
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-b", true))
		require.Equal(t, pendingWant{Since: day1, Owed: true}, pendingOf(c))
		want := pendingWant{Since: day2, Owed: true}

		// when: the older one is withdrawn
		clockAt(t, day3)
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-a", false))
		got := pendingOf(c)
		restarted := start(t, pb.RpcAccount_GlobalP2PUseSaved)

		// then: the oldest debt is the other one's
		assert.Equal(t, want, got)
		assert.Equal(t, want, pendingOf(restarted))

		// and when that one is settled too, nothing is owed
		require.NoError(t, restarted.SetGlobalP2PPublishedOn("set-b", false))
		assert.Equal(t, pendingWant{}, pendingOf(restarted))
	})
	t.Run("opting in again clears what was owed, and a later opt-out starts over", func(t *testing.T) {
		// given
		_, start := newRepo(t)
		clockAt(t, day1)
		c := start(t, pb.RpcAccount_GlobalP2PUseSaved)
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-a", true))
		require.NoError(t, c.SetGlobalP2POptOut(true))
		want := pendingWant{Since: day3, Owed: true}

		// when
		clockAt(t, day2)
		require.NoError(t, c.SetGlobalP2POptOut(false))
		cleared := pendingOf(c)
		clearedAfterRestart := pendingOf(start(t, pb.RpcAccount_GlobalP2PUseSaved))
		clockAt(t, day3)
		require.NoError(t, c.SetGlobalP2POptOut(true))

		// then
		assert.Equal(t, pendingWant{}, cleared)
		assert.Equal(t, pendingWant{}, clearedAfterRestart)
		assert.Equal(t, want, pendingOf(c))
		assert.True(t, c.GlobalP2PPublishedOn("set-a"), "the stamps must not change what is owed")
	})
}

func TestGlobalP2PPackaged(t *testing.T) {
	t.Run("the network packaged with the app", func(t *testing.T) {
		// given
		t.Setenv("ANY_SYNC_NETWORK", "")
		c := New()

		// when
		require.NoError(t, c.initFromFileAndEnv(t.TempDir()))

		// then
		assert.True(t, c.GlobalP2PPackaged())
	})
	t.Run("a network from a file", func(t *testing.T) {
		// given
		t.Setenv("ANY_SYNC_NETWORK", "")
		c := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PUseSaved)

		// when
		require.NoError(t, c.initFromFileAndEnv(t.TempDir()))

		// then
		assert.False(t, c.GlobalP2PPackaged())
	})
	t.Run("the default mode with a file named by the environment", func(t *testing.T) {
		// given
		t.Setenv("ANY_SYNC_NETWORK", writeNetwork(t, enabledNetwork))
		c := New()
		c.DisableNetworkIdCheck = true

		// when
		require.NoError(t, c.initFromFileAndEnv(t.TempDir()))

		// then
		assert.False(t, c.GlobalP2PPackaged())
	})
}

func TestPackagedGlobalP2PRelays(t *testing.T) {
	// given: the network packaged with the app, read the way a start reads it
	t.Setenv("ANY_SYNC_NETWORK", "")
	c := New()
	require.NoError(t, c.initFromFileAndEnv(t.TempDir()))
	want := len(c.GlobalP2PConfig().PkarrRelayURLs)
	require.Positive(t, want)

	// when
	got := PackagedGlobalP2PRelays()

	// then: one per relay of the packaged list
	assert.Equal(t, want, got)
}
