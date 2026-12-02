package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/anyproto/anytype-heart/pb"
	"github.com/stretchr/testify/require"
)

const enabledNetwork = "networkId: custom\np2p:\n  global:\n    enabled: true\n    relayUrls: [https://relay.example]\n    pkarrRelayUrls: [https://pkarr.example]\n"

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
		{"missing endpoints", "p2p: {global: {enabled: true}}", pb.RpcAccount_CustomConfig, false, false, true},
		{"http", "p2p: {global: {enabled: true, relayUrls: [http://127.0.0.1], pkarrRelayUrls: [https://p]}}", pb.RpcAccount_CustomConfig, false, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.mode == pb.RpcAccount_LocalOnly {
				t.Setenv("ANYTYPE_NETWORKMODE", "0")
			}
			path := writeNetwork(t, tt.data)
			c := New(DisableFileConfig(true), WithDisabledLocalNetworkSync())
			c.NetworkMode, c.RequestedGlobalP2P = tt.mode, pb.RpcAccount_GlobalP2PEnabled
			if tt.env {
				t.Setenv("ANY_SYNC_NETWORK", path)
			} else {
				c.NetworkCustomConfigFilePath = path
			}
			err := c.initFromFileAndEnv(t.TempDir())
			if tt.invalid {
				require.ErrorIs(t, err, ErrNetworkFileFailedToRead)
				return
			}
			require.NoError(t, err)
			g := c.GlobalP2PConfig()
			require.Equal(t, tt.enabled, g.Enabled)
			require.False(t, g.AllowsRelay("https://relay-fr-1.anytype.io/"))
			require.Equal(t, tt.enabled, g.AllowsRelay("https://relay.example/"))
		})
	}
	t.Run("embedded configuration", func(t *testing.T) {
		c := New(DisableFileConfig(true))
		c.RequestedGlobalP2P = pb.RpcAccount_GlobalP2PEnabled
		require.NoError(t, c.initFromFileAndEnv(t.TempDir()))
		require.Equal(t, embeddedProduction, c.GlobalP2PConfig().AllowsRelay("https://relay-fr-1.anytype.io"))
	})
}

func TestGlobalP2PPreferencePersistence(t *testing.T) {
	dir := t.TempDir()
	path := writeNetwork(t, enabledNetwork)
	t.Setenv("ANY_SYNC_NETWORK", "")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ConfigFileName), []byte(`{"HostAddr":"/ip4/0.0.0.0/tcp/0"}`), 0600))
	for _, tc := range []struct {
		pref    pb.RpcAccountGlobalP2PPreference
		enabled bool
	}{
		{pb.RpcAccount_GlobalP2PUseSaved, true}, {pb.RpcAccount_GlobalP2PDisabled, false},
		{pb.RpcAccount_GlobalP2PUseSaved, false}, {pb.RpcAccount_GlobalP2PEnabled, true},
	} {
		c := New()
		c.NetworkMode, c.NetworkCustomConfigFilePath = pb.RpcAccount_CustomConfig, path
		c.RequestedGlobalP2P = tc.pref
		require.NoError(t, c.initFromFileAndEnv(dir))
		require.Equal(t, tc.enabled, c.GlobalP2PConfig().Enabled)
		require.False(t, c.ChangesGlobalP2PPreference(tc.pref))
	}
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
