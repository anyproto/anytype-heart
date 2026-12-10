package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pb"
)

type owedWant struct {
	RelaySets int
	Owed      bool
}

func owedOf(c *Config) owedWant {
	relaySets, owed := c.GlobalP2PWithdrawalOwed()
	return owedWant{relaySets, owed}
}

func TestGlobalP2PWithdrawalOwed(t *testing.T) {
	t.Setenv("ANY_SYNC_NETWORK", "")
	start := func(t *testing.T, repo string) *Config {
		c := New()
		require.NoError(t, c.initFromFileAndEnv(repo))
		return c
	}
	published := func(t *testing.T, c *Config, scopes ...string) {
		for _, scope := range scopes {
			require.NoError(t, c.SetGlobalP2PPublishedOn(scope, true))
		}
	}

	t.Run("a published device that did not opt out owes nothing", func(t *testing.T) {
		// given
		c := start(t, t.TempDir())

		// when
		published(t, c, "set-a")

		// then
		assert.Equal(t, owedWant{}, owedOf(c))
	})
	t.Run("an opted-out device owes every set it is published on, across a restart", func(t *testing.T) {
		// given
		repo := t.TempDir()
		c := start(t, repo)
		published(t, c, "set-a", "set-b")
		want := owedWant{RelaySets: 2, Owed: true}

		// when
		require.NoError(t, c.SetGlobalP2POptOut(true))

		// then
		assert.Equal(t, want, owedOf(c))
		assert.Equal(t, want, owedOf(start(t, repo)))
	})
	t.Run("a withdrawal settles its own set", func(t *testing.T) {
		// given
		c := start(t, t.TempDir())
		published(t, c, "set-a", "set-b")
		require.NoError(t, c.SetGlobalP2POptOut(true))

		// when / then
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-a", false))
		assert.Equal(t, owedWant{RelaySets: 1, Owed: true}, owedOf(c))
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-b", false))
		assert.Equal(t, owedWant{}, owedOf(c))
	})
	t.Run("an opt-in owes nothing", func(t *testing.T) {
		// given
		c := start(t, t.TempDir())
		published(t, c, "set-a")
		require.NoError(t, c.SetGlobalP2POptOut(true))

		// when
		require.NoError(t, c.SetGlobalP2POptOut(false))

		// then
		assert.Equal(t, owedWant{}, owedOf(c))
	})
	t.Run("a publication file that cannot be read is owed everywhere, on no named set", func(t *testing.T) {
		// given
		repo := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(repo, globalP2PPublishedFile), []byte("not json"), 0600))
		c := New()
		c.RequestedGlobalP2P = pb.RpcAccount_GlobalP2PDisabled

		// when
		require.NoError(t, c.initFromFileAndEnv(repo))

		// then
		assert.Equal(t, owedWant{Owed: true}, owedOf(c))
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

	// then: one per relay of the packaged list, read from the file once
	assert.Equal(t, want, got)
	assert.Zero(t, testing.AllocsPerRun(10, func() { _ = PackagedGlobalP2PRelays() }), "the packaged file is read again")
}

func TestCustomNetworkBuiltIntoTheBinaryIsNotThePackagedOne(t *testing.T) {
	network := []byte("p2p:\n  global:\n    enabled: true\n    relayUrls: [https://r.example]\n    pkarrRelayUrls: [https://a.example, https://b.example]\n")
	assert.Equal(t, 2, packagedRelayCount(network, false))
	assert.Equal(t, 0, packagedRelayCount(network, true), "a custom build counts its relays as the production list's")
}
