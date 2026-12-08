package core

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWalletInitNewAccountRepo(t *testing.T) {
	newAccount := func(t *testing.T) (crypto.PrivKey, string, string) {
		key, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		root := t.TempDir()
		return key, root, filepath.Join(root, key.GetPublic().Account())
	}
	t.Run("the repository appears with the device key and what prepare wrote", func(t *testing.T) {
		// given
		key, root, repo := newAccount(t)

		// when
		err := WalletInitNewAccountRepo(root, key, func(dir string) error {
			// the repository is not there under its name yet
			_, statErr := os.Stat(repo)
			require.True(t, os.IsNotExist(statErr))
			return os.WriteFile(filepath.Join(dir, "marker"), []byte("x"), 0600)
		})

		// then
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(repo, "device.key"))
		assert.FileExists(t, filepath.Join(repo, "marker"))
	})
	t.Run("a failure leaves no repository behind", func(t *testing.T) {
		// given
		key, root, repo := newAccount(t)
		failed := errors.New("disk full")

		// when
		err := WalletInitNewAccountRepo(root, key, func(string) error { return failed })

		// then
		require.ErrorIs(t, err, failed)
		assert.NoDirExists(t, repo)
		entries, readErr := os.ReadDir(root)
		require.NoError(t, readErr)
		assert.Empty(t, entries, "the temporary repository was left behind")
	})
	t.Run("an existing repository is not touched", func(t *testing.T) {
		// given
		key, root, repo := newAccount(t)
		require.NoError(t, WalletInitRepo(root, key))

		// when
		err := WalletInitNewAccountRepo(root, key, nil)

		// then
		require.ErrorIs(t, err, ErrRepoExists)
		assert.FileExists(t, filepath.Join(repo, "device.key"))
	})
}
