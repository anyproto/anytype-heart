package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pb"
)

const enabledNetwork = "networkId: custom\np2p:\n  global:\n    enabled: true\n    relayUrls: [https://relay.example]\n    pkarrRelayUrls: [https://pkarr.example]\n"

const invalidGlobalNetwork = "networkId: custom\np2p: {global: {enabled: true}}\n"

func writeNetwork(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "network.yml")
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	return path
}

func TestGlobalP2PNetwork(t *testing.T) {
	t.Setenv("ANY_SYNC_NETWORK", "")
	for _, tt := range []struct {
		name, data            string
		mode                  pb.RpcAccountNetworkMode
		env, enabled, invalid bool
	}{
		{"custom explicitly enabled", enabledNetwork, pb.RpcAccount_CustomConfig, false, true, false},
		{"custom omitted", "networkId: custom", pb.RpcAccount_CustomConfig, false, false, false},
		{"environment is custom", "networkId: custom", pb.RpcAccount_DefaultConfig, true, false, false},
		{"environment endpoints", enabledNetwork, pb.RpcAccount_DefaultConfig, true, true, false},
		{"local only", enabledNetwork, pb.RpcAccount_LocalOnly, true, false, false},
		{"missing endpoints", invalidGlobalNetwork, pb.RpcAccount_CustomConfig, false, false, true},
		{"http", "p2p: {global: {enabled: true, relayUrls: [http://127.0.0.1], pkarrRelayUrls: [https://p]}}", pb.RpcAccount_CustomConfig, false, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// given
			if tt.mode == pb.RpcAccount_LocalOnly {
				t.Setenv("ANYTYPE_NETWORKMODE", "0")
			}
			path := writeNetwork(t, tt.data)
			c := New(DisableFileConfig(true), WithDisabledLocalNetworkSync())
			c.NetworkMode = tt.mode
			if tt.env {
				t.Setenv("ANY_SYNC_NETWORK", path)
			} else {
				c.NetworkCustomConfigFilePath = path
			}

			// when
			err := c.initFromFileAndEnv(t.TempDir())

			// then
			if tt.invalid {
				require.ErrorIs(t, err, ErrNetworkFileFailedToRead)
				return
			}
			require.NoError(t, err)
			g := c.GlobalP2PConfig()
			assert.Equal(t, tt.enabled, g.Enabled)
			assert.False(t, g.AllowsRelay("https://relay-fr-1.anytype.io/"))
			assert.Equal(t, tt.enabled, g.AllowsRelay("https://relay.example/"))
			assert.False(t, c.GlobalP2POptedOut(), "on by default")
		})
	}
	t.Run("the embedded production network offers it to everybody", func(t *testing.T) {
		// given
		c := New(DisableFileConfig(true))

		// when
		require.NoError(t, c.initFromFileAndEnv(t.TempDir()))

		// then
		assert.Equal(t, embeddedProduction, c.GlobalP2PConfig().Enabled)
		assert.Equal(t, embeddedProduction, c.GlobalP2PConfig().AllowsRelay("https://relay-fr-1.anytype.io"))
		assert.False(t, c.GlobalP2POptedOut())
	})
}

func newCustomNetworkConfig(t *testing.T, network string, pref pb.RpcAccountGlobalP2PPreference) *Config {
	t.Helper()
	c := New()
	c.NetworkMode, c.NetworkCustomConfigFilePath = pb.RpcAccount_CustomConfig, writeNetwork(t, network)
	c.RequestedGlobalP2P = pref
	return c
}

func TestGlobalP2POptOut(t *testing.T) {
	t.Setenv("ANY_SYNC_NETWORK", "")
	t.Run("the requested preference is persisted and UseSaved keeps it", func(t *testing.T) {
		// given
		dir := t.TempDir()
		for _, tc := range []struct {
			pref     pb.RpcAccountGlobalP2PPreference
			optedOut bool
		}{
			{pb.RpcAccount_GlobalP2PUseSaved, false},
			{pb.RpcAccount_GlobalP2PDisabled, true},
			{pb.RpcAccount_GlobalP2PUseSaved, true},
			{pb.RpcAccount_GlobalP2PEnabled, false},
			{pb.RpcAccount_GlobalP2PUseSaved, false},
		} {
			c := newCustomNetworkConfig(t, enabledNetwork, tc.pref)

			// when
			require.NoError(t, c.initFromFileAndEnv(dir))

			// then
			assert.Equal(t, tc.optedOut, c.GlobalP2POptedOut())
			assert.True(t, c.GlobalP2PConfig().Enabled, "the opt-out does not change what the network offers")
		}
	})
	t.Run("the runtime setter is persisted", func(t *testing.T) {
		// given
		dir := t.TempDir()
		c := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PUseSaved)
		require.NoError(t, c.initFromFileAndEnv(dir))

		// when
		require.NoError(t, c.SetGlobalP2POptOut(true))
		restarted := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PUseSaved)
		require.NoError(t, restarted.initFromFileAndEnv(dir))

		// then
		assert.True(t, restarted.GlobalP2POptedOut())

		// when
		require.NoError(t, restarted.SetGlobalP2POptOut(false))
		again := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PUseSaved)
		require.NoError(t, again.initFromFileAndEnv(dir))

		// then
		assert.False(t, again.GlobalP2POptedOut())
	})
	t.Run("a corrupted config.json does not clear the opt-out", func(t *testing.T) {
		// given
		dir := t.TempDir()
		c := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PDisabled)
		require.NoError(t, c.initFromFileAndEnv(dir))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ConfigFileName), []byte("{corrupt"), 0600))

		// when
		restarted := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PUseSaved)
		require.NoError(t, restarted.initFromFileAndEnv(dir))

		// then
		assert.True(t, restarted.GlobalP2POptedOut())
	})
	t.Run("an invalid p2p.global block stops a device that would use it", func(t *testing.T) {
		// given
		c := newCustomNetworkConfig(t, invalidGlobalNetwork, pb.RpcAccount_GlobalP2PUseSaved)

		// when
		err := c.initFromFileAndEnv(t.TempDir())

		// then
		require.ErrorIs(t, err, ErrNetworkFileFailedToRead)
	})
	t.Run("an invalid p2p.global block does not stop a device that opted out", func(t *testing.T) {
		// given
		dir := t.TempDir()
		first := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PDisabled)
		require.NoError(t, first.initFromFileAndEnv(dir))
		c := newCustomNetworkConfig(t, invalidGlobalNetwork, pb.RpcAccount_GlobalP2PUseSaved)

		// when
		err := c.initFromFileAndEnv(dir)

		// then
		require.NoError(t, err)
		assert.False(t, c.GlobalP2PConfig().Enabled)
		assert.Equal(t, "custom", c.GetNodeConf().NetworkId)
	})
	t.Run("a block that does not even parse does not stop a device that opted out", func(t *testing.T) {
		// given: a type error in the block, and valid nodes around it
		malformed := "networkId: custom\np2p:\n  global:\n    enabled: true\n    relayUrls: 42\n"
		dir := t.TempDir()
		first := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PDisabled)
		require.NoError(t, first.initFromFileAndEnv(dir))
		c := newCustomNetworkConfig(t, malformed, pb.RpcAccount_GlobalP2PUseSaved)

		// when
		err := c.initFromFileAndEnv(dir)

		// then
		require.NoError(t, err)
		assert.Equal(t, "custom", c.GetNodeConf().NetworkId)
		assert.False(t, c.GlobalP2PConfig().Enabled)
		assert.Error(t, c.GlobalP2PConfigError())

		// and it stops a device that would use it
		other := newCustomNetworkConfig(t, malformed, pb.RpcAccount_GlobalP2PUseSaved)
		require.ErrorIs(t, other.initFromFileAndEnv(t.TempDir()), ErrNetworkFileFailedToRead)
	})
	t.Run("asking to enable an unusable block fails and keeps the saved opt-out", func(t *testing.T) {
		// given
		dir := t.TempDir()
		first := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PDisabled)
		require.NoError(t, first.initFromFileAndEnv(dir))
		c := newCustomNetworkConfig(t, invalidGlobalNetwork, pb.RpcAccount_GlobalP2PEnabled)

		// when
		err := c.initFromFileAndEnv(dir)

		// then
		require.ErrorIs(t, err, ErrNetworkFileFailedToRead)
		again := newCustomNetworkConfig(t, invalidGlobalNetwork, pb.RpcAccount_GlobalP2PUseSaved)
		require.NoError(t, again.initFromFileAndEnv(dir))
		assert.True(t, again.GlobalP2POptedOut())
	})
	t.Run("an unknown preference is refused", func(t *testing.T) {
		// given
		c := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccountGlobalP2PPreference(7))

		// when
		err := c.initFromFileAndEnv(t.TempDir())

		// then
		require.ErrorIs(t, err, ErrNetworkFileFailedToRead)
	})
}

func TestActiveProfileUsesSelectedNetworkID(t *testing.T) {
	c := New(DisableFileConfig(true))
	c.DisableNetworkIdCheck = true
	c.persisted.NetworkId = "previous"
	c.NetworkMode, c.NetworkCustomConfigFilePath = pb.RpcAccount_CustomConfig, writeNetwork(t, enabledNetwork)
	require.NoError(t, c.initFromFileAndEnv(t.TempDir()))
	require.Equal(t, "previous", c.NetworkId())
	require.Equal(t, "custom", c.GetNodeConf().NetworkId)
}

func TestGlobalP2PTestRelay(t *testing.T) {
	g := GlobalP2P{Enabled: true, allowLoopbackHTTP: true, RelayURLs: []string{"http://127.0.0.1:8080/"}, PkarrRelayURLs: []string{"http://[::1]:8080/"}}
	require.NoError(t, g.validate())
	require.True(t, g.AllowsRelay("http://127.0.0.1:8080/"))
	for _, raw := range []string{"http://relay.example", "https://127.0.0.1:8080", "http://127.0.0.1:8081/", "http://user@127.0.0.1:8080"} {
		require.False(t, g.AllowsRelay(raw))
	}
}

// go-iroh joins its relay path onto the path of a relay URL: a relay
// configured as https://host/relay would be dialed at /relay/relay. Such a
// URL is refused rather than reinterpreted.
func TestGlobalP2PRelayURLWithAPathIsRefused(t *testing.T) {
	for _, tt := range []struct {
		name, relay, pkarr string
		wantErr            bool
	}{
		{name: "a relay without a path", relay: "https://relay.example", pkarr: "https://pkarr.example"},
		{name: "a relay with the root path", relay: "https://relay.example/", pkarr: "https://pkarr.example"},
		{name: "a relay with a path", relay: "https://relay.example/relay", pkarr: "https://pkarr.example", wantErr: true},
		{name: "a relay with an escaped path", relay: "https://relay.example/%2F", pkarr: "https://pkarr.example", wantErr: true},
		{name: "a pkarr relay with a path", relay: "https://relay.example", pkarr: "https://pkarr.example/pkarr"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// given
			g := GlobalP2P{Enabled: true, RelayURLs: []string{tt.relay}, PkarrRelayURLs: []string{tt.pkarr}}

			// when
			err := g.validate()

			// then
			if tt.wantErr {
				require.ErrorContains(t, err, "path")
				return
			}
			require.NoError(t, err)
		})
	}
	t.Run("a network file with such a relay is refused", func(t *testing.T) {
		// given
		t.Setenv("ANY_SYNC_NETWORK", "")
		network := "networkId: n\np2p: {global: {enabled: true, relayUrls: [https://relay.example/relay], pkarrRelayUrls: [https://pkarr.example]}}\n"

		// when
		err := New().ValidateNetworkGlobalP2P(pb.RpcAccount_CustomConfig, writeNetwork(t, network))

		// then
		require.ErrorIs(t, err, ErrNetworkFileFailedToRead)
	})
}

func TestGlobalP2PPublishedIsKeptPerRelaySet(t *testing.T) {
	t.Setenv("ANY_SYNC_NETWORK", "")
	repo := t.TempDir()
	start := func(t *testing.T) *Config {
		c := New()
		require.NoError(t, c.initFromFileAndEnv(repo))
		return c
	}

	t.Run("a device that never published owes nothing", func(t *testing.T) {
		assert.False(t, start(t).GlobalP2PPublishedOn("set-a"))
	})
	t.Run("what was published survives a restart, per relay set", func(t *testing.T) {
		// given: published on two relay sets, then opted out
		c := start(t)
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-a", true))
		require.NoError(t, c.SetGlobalP2PPublishedOn("set-b", true))
		require.NoError(t, c.SetGlobalP2POptOut(true))

		// when: restarted, and the entry on set b is withdrawn
		restarted := start(t)
		require.True(t, restarted.GlobalP2PPublishedOn("set-a"))
		require.True(t, restarted.GlobalP2PPublishedOn("set-b"))
		require.NoError(t, restarted.SetGlobalP2PPublishedOn("set-b", false))

		// then: set a is still owed its withdrawal
		again := start(t)
		assert.True(t, again.GlobalP2PPublishedOn("set-a"), "a withdrawal on another relay set settled this one")
		assert.False(t, again.GlobalP2PPublishedOn("set-b"))
		assert.False(t, again.GlobalP2PPublishedOn("set-c"))

		// and once that one is withdrawn too, nothing is
		require.NoError(t, again.SetGlobalP2PPublishedOn("set-a", false))
		assert.False(t, start(t).GlobalP2PPublishedOn("set-a"))
	})
}

func TestGlobalP2PPublishedForgetsNothingItOwes(t *testing.T) {
	t.Setenv("ANY_SYNC_NETWORK", "")
	newRepo := func(t *testing.T) (string, func(t *testing.T) *Config) {
		repo := t.TempDir()
		return repo, func(t *testing.T) *Config {
			c := New()
			require.NoError(t, c.initFromFileAndEnv(repo))
			return c
		}
	}

	t.Run("no relay set is dropped to make room for another", func(t *testing.T) {
		// given: the device published on many relay sets over time
		_, start := newRepo(t)
		c := start(t)
		const sets = 40
		for i := 0; i < sets; i++ {
			require.NoError(t, c.SetGlobalP2PPublishedOn(fmt.Sprintf("%064d", i), true))
		}

		// when
		restarted := start(t)

		// then: the first one is still owed
		for i := 0; i < sets; i++ {
			assert.True(t, restarted.GlobalP2PPublishedOn(fmt.Sprintf("%064d", i)), "set %d was forgotten", i)
		}
	})
	for name, content := range map[string]string{
		"the plain format before this one": "this device is in the account record\n",
		"a file that is not the file":      "{not json",
	} {
		t.Run(name+" is owed everywhere, and publishing elsewhere does not reset it", func(t *testing.T) {
			// given: the marker of relay set A in a form that names no set
			repo, start := newRepo(t)
			require.NoError(t, os.WriteFile(filepath.Join(repo, globalP2PPublishedFile), []byte(content), 0600))
			c := start(t)
			require.True(t, c.GlobalP2PPublishedOn("set-a"))

			// when: the device publishes on set B, and restarts
			require.NoError(t, c.SetGlobalP2PPublishedOn("set-b", true))
			restarted := start(t)

			// then: set A is still owed its withdrawal
			assert.True(t, restarted.GlobalP2PPublishedOn("set-a"), "publishing on another set reset the marker")
			assert.True(t, restarted.GlobalP2PPublishedOn("set-b"))

			// and a withdrawal settles the set it was made on, and no other
			require.NoError(t, restarted.SetGlobalP2PPublishedOn("set-a", false))
			again := start(t)
			assert.False(t, again.GlobalP2PPublishedOn("set-a"))
			assert.True(t, again.GlobalP2PPublishedOn("set-b"))
			assert.True(t, again.GlobalP2PPublishedOn("set-c"), "a set that was never asked about is still owed")
		})
	}
}

func TestValidateNetworkGlobalP2P(t *testing.T) {
	const invalid = "networkId: n\np2p:\n  global:\n    enabled: true\n"
	const valid = "networkId: n\np2p:\n  global:\n    enabled: false\n"
	write := func(t *testing.T, content string) string {
		path := filepath.Join(t.TempDir(), "network.yml")
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))
		return path
	}

	t.Run("a custom file with a block that is not valid is refused", func(t *testing.T) {
		// given
		t.Setenv("ANY_SYNC_NETWORK", "")
		c := New()

		// when
		err := c.ValidateNetworkGlobalP2P(pb.RpcAccount_CustomConfig, write(t, invalid))

		// then
		require.ErrorIs(t, err, ErrNetworkFileFailedToRead)
	})
	t.Run("a custom file with a valid block passes", func(t *testing.T) {
		// given
		t.Setenv("ANY_SYNC_NETWORK", "")
		c := New()

		// when / then
		require.NoError(t, c.ValidateNetworkGlobalP2P(pb.RpcAccount_CustomConfig, write(t, valid)))
	})
	t.Run("the configuration the environment names is the one that is checked", func(t *testing.T) {
		// given: the start will read the file ANY_SYNC_NETWORK names, not
		// the bundled configuration
		t.Setenv("ANY_SYNC_NETWORK", write(t, invalid))
		c := New()

		// when
		err := c.ValidateNetworkGlobalP2P(pb.RpcAccount_DefaultConfig, "")

		// then
		require.ErrorIs(t, err, ErrNetworkFileFailedToRead)
	})
	t.Run("the bundled configuration passes", func(t *testing.T) {
		// given
		t.Setenv("ANY_SYNC_NETWORK", "")
		c := New()

		// when / then
		require.NoError(t, c.ValidateNetworkGlobalP2P(pb.RpcAccount_DefaultConfig, ""))
	})
	t.Run("local only reads no configuration", func(t *testing.T) {
		// given
		t.Setenv("ANY_SYNC_NETWORK", write(t, invalid))
		c := New()

		// when / then
		require.NoError(t, c.ValidateNetworkGlobalP2P(pb.RpcAccount_LocalOnly, ""))
	})
}
