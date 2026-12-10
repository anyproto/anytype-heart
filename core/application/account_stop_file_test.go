package application

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAccountSelect_RemovesLeftoverAccountStopFile(t *testing.T) {
	t.Run("a select removes the account_stop.json an older version left", func(t *testing.T) {
		// given
		fx := newStartFixture(t)
		accountDir := filepath.Join(fx.rootPath, fx.accountId)
		require.NoError(t, os.MkdirAll(accountDir, 0700))
		leftover := filepath.Join(accountDir, accountStopFile)
		require.NoError(t, os.WriteFile(leftover, []byte(`{"method_name":"AccountStop"}`), 0600))
		selected := make(chan error, 1)

		// when: the select reaches app.Start
		go func() {
			_, err := fx.AccountSelect(context.Background(), fx.selectRequest())
			selected <- err
		}()
		<-fx.entered

		// then
		_, err := os.Stat(leftover)
		assert.ErrorIs(t, err, os.ErrNotExist)
		errInit := errors.New("init gave up")
		fx.release <- errInit
		require.ErrorIs(t, <-selected, errInit)
	})

	t.Run("no leftover file and no account directory are fine", func(t *testing.T) {
		// given
		rootPath := t.TempDir()

		// when
		removeLeftoverAccountStopFile(rootPath, "missing account")

		// then
		_, err := os.Stat(filepath.Join(rootPath, "missing account"))
		assert.ErrorIs(t, err, os.ErrNotExist, "nothing is created")
	})
}
