package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAccountCreationMarker(t *testing.T) {
	t.Setenv("ANY_SYNC_NETWORK", "")
	t.Run("the marker survives a restart on the same repository", func(t *testing.T) {
		// given
		repo := t.TempDir()
		c := New()
		require.NoError(t, c.initFromFileAndEnv(repo))
		require.False(t, c.AccountCreationInProgress())

		// when
		require.NoError(t, c.SetAccountCreationInProgress(true))
		restarted := New()
		require.NoError(t, restarted.initFromFileAndEnv(repo))

		// then
		assert.True(t, restarted.AccountCreationInProgress())

		// when
		require.NoError(t, restarted.SetAccountCreationInProgress(false))
		again := New()
		require.NoError(t, again.initFromFileAndEnv(repo))

		// then
		assert.False(t, again.AccountCreationInProgress())
	})
	t.Run("another device of the account has no marker", func(t *testing.T) {
		// given: the creating device
		creating := New()
		require.NoError(t, creating.initFromFileAndEnv(t.TempDir()))
		require.NoError(t, creating.SetAccountCreationInProgress(true))

		// when: the same account on a device with its own repository
		other := New()
		require.NoError(t, other.initFromFileAndEnv(t.TempDir()))

		// then
		assert.False(t, other.AccountCreationInProgress())
	})
	t.Run("without a config file the marker is kept in memory", func(t *testing.T) {
		// given
		c := New(DisableFileConfig(true))
		require.NoError(t, c.initFromFileAndEnv(t.TempDir()))

		// when
		require.NoError(t, c.SetAccountCreationInProgress(true))

		// then
		assert.True(t, c.AccountCreationInProgress())
	})
}
