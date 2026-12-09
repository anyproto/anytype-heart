package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pb"
)

func TestAccountCreationMarker(t *testing.T) {
	t.Setenv("ANY_SYNC_NETWORK", "")
	t.Run("the marker survives a restart on the same repository", func(t *testing.T) {
		// given
		repo := t.TempDir()
		c := New()
		require.NoError(t, c.initFromFileAndEnv(repo))
		require.False(t, c.AccountCreationInProgress("account"))

		// when
		require.NoError(t, c.SetAccountCreationInProgress("account", true))
		restarted := New()
		require.NoError(t, restarted.initFromFileAndEnv(repo))

		// then
		assert.True(t, restarted.AccountCreationInProgress("account"))

		// when
		require.NoError(t, restarted.SetAccountCreationInProgress("account", false))
		again := New()
		require.NoError(t, again.initFromFileAndEnv(repo))

		// then
		assert.False(t, again.AccountCreationInProgress("account"))
	})
	t.Run("another device of the account has no marker", func(t *testing.T) {
		// given: the creating device
		creating := New()
		require.NoError(t, creating.initFromFileAndEnv(t.TempDir()))
		require.NoError(t, creating.SetAccountCreationInProgress("account", true))

		// when: the same account on a device with its own repository
		other := New()
		require.NoError(t, other.initFromFileAndEnv(t.TempDir()))

		// then
		assert.False(t, other.AccountCreationInProgress("account"))
	})
	t.Run("without a config file the marker is kept in memory", func(t *testing.T) {
		// given
		c := New(DisableFileConfig(true))
		require.NoError(t, c.initFromFileAndEnv(t.TempDir()))

		// when
		require.NoError(t, c.SetAccountCreationInProgress("account", true))

		// then
		assert.True(t, c.AccountCreationInProgress("account"))
	})
}

func TestAccountCreationMarkerAuthorizesOnlyWhenValid(t *testing.T) {
	t.Setenv("ANY_SYNC_NETWORK", "")
	newConfig := func(t *testing.T) (*Config, string) {
		repo := t.TempDir()
		c := New()
		require.NoError(t, c.initFromFileAndEnv(repo))
		return c, filepath.Join(repo, accountCreationFile)
	}
	t.Run("the marker written at repository creation is accepted", func(t *testing.T) {
		// given
		c, path := newConfig(t)

		// when
		require.NoError(t, WriteAccountCreationMarker(filepath.Dir(path), "account"))

		// then
		assert.True(t, c.AccountCreationInProgress("account"))
		info, err := os.Stat(path)
		require.NoError(t, err)
		if runtime.GOOS != "windows" {
			assert.Zero(t, info.Mode().Perm()&0077, "the marker is private")
		}
	})
	for name, content := range map[string]string{
		"junk":                     "junk",
		"an empty file":            "",
		"another account's marker": `{"version":1,"accountId":"other"}`,
		"an unknown version":       `{"version":2,"accountId":"account"}`,
		"no account":               `{"version":1}`,
	} {
		t.Run(name+" authorizes nothing", func(t *testing.T) {
			// given
			c, path := newConfig(t)
			require.NoError(t, os.WriteFile(path, []byte(content), 0600))

			// when / then
			assert.False(t, c.AccountCreationInProgress("account"))
		})
	}
	t.Run("a link at the marker's path authorizes nothing and is not written through", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("needs symlinks")
		}
		// given: a link to a file that would be a valid marker
		c, path := newConfig(t)
		target := filepath.Join(t.TempDir(), "target")
		require.NoError(t, os.WriteFile(target, []byte(`{"version":1,"accountId":"account"}`), 0600))
		require.NoError(t, os.Symlink(target, path))

		// when / then
		assert.False(t, c.AccountCreationInProgress("account"))

		// and writing the marker replaces the link, it does not follow it
		require.NoError(t, c.SetAccountCreationInProgress("other", true))
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, `{"version":1,"accountId":"account"}`, string(data))
		assert.True(t, c.AccountCreationInProgress("other"))
	})
}

func TestAccountCreationMarkerSomebodyElseCanWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes")
	}
	t.Setenv("ANY_SYNC_NETWORK", "")
	valid := []byte(`{"version":1,"accountId":"account"}`)
	for name, tc := range map[string]struct {
		mode os.FileMode
		want bool
	}{
		"private":               {0600, true},
		"readable by others":    {0644, true},
		"writable by the group": {0660, false},
		"writable by everybody": {0666, false},
	} {
		t.Run(name, func(t *testing.T) {
			// given: a marker as a restore may have left it
			repo := t.TempDir()
			c := New()
			require.NoError(t, c.initFromFileAndEnv(repo))
			path := filepath.Join(repo, accountCreationFile)
			require.NoError(t, os.WriteFile(path, valid, 0600))
			require.NoError(t, os.Chmod(path, tc.mode))

			// when / then: what somebody else can write authorizes nothing
			assert.Equal(t, tc.want, c.AccountCreationInProgress("account"))
		})
	}
}

func TestOptOutFileIsNotReadThroughALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symlinks")
	}
	t.Setenv("ANY_SYNC_NETWORK", "")
	// given: the opt-out is a link that leads nowhere
	dir := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, globalP2POptOutFile)))
	c := newCustomNetworkConfig(t, enabledNetwork, pb.RpcAccount_GlobalP2PUseSaved)

	// when
	require.NoError(t, c.initFromFileAndEnv(dir))

	// then: what cannot be read does not switch global P2P on
	assert.True(t, c.GlobalP2POptedOut())

	// and switching it on removes the link itself
	require.NoError(t, c.SetGlobalP2POptOut(false))
	_, err := os.Lstat(filepath.Join(dir, globalP2POptOutFile))
	assert.True(t, os.IsNotExist(err))
}
