package application

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
)

// writeLeftover writes the account_stop.json an older version left in the
// fixture's account directory and returns its path.
func (fx *startFixture) writeLeftover(t *testing.T) string {
	t.Helper()
	accountDir := filepath.Join(fx.rootPath, fx.accountId)
	require.NoError(t, os.MkdirAll(accountDir, 0700))
	leftover := filepath.Join(accountDir, accountStopFile)
	require.NoError(t, os.WriteFile(leftover, []byte(`{"method_name":"AccountStop"}`), 0600))
	return leftover
}

// finishSelect lets a select still in flight end, wherever it is.
func (fx *startFixture) finishSelect(t *testing.T, selected <-chan error) {
	t.Helper()
	select {
	case <-selected:
	case <-fx.entered:
		fx.release <- errors.New("init gave up")
		<-selected
	case <-time.After(10 * time.Second):
		t.Fatal("the select did not finish")
	}
}

func TestAccountSelect_RemovesLeftoverAccountStopFile(t *testing.T) {
	t.Run("a select removes the account_stop.json an older version left", func(t *testing.T) {
		// given
		fx := newStartFixture(t)
		leftover := fx.writeLeftover(t)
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
		fx.finishSelect(t, selected)
	})

	t.Run("a stop during a stalled cleanup still reaches the select", func(t *testing.T) {
		// given: the removal fails and its log line stalls, as a stuck
		// filesystem or log sink would
		fx := newStartFixture(t)
		fx.writeLeftover(t)
		accountDir := filepath.Join(fx.rootPath, fx.accountId)
		require.NoError(t, os.Chmod(accountDir, 0500))
		t.Cleanup(func() { _ = os.Chmod(accountDir, 0700) })
		reached := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		original := log
		log = &logging.Sugared{SugaredLogger: zap.New(probeCore{
			LevelEnabler: zapcore.DebugLevel,
			probe: func(msg string) {
				if msg == "remove leftover account_stop.json" {
					once.Do(func() { close(reached) })
					<-release
				}
			},
		}).Sugar()}
		t.Cleanup(func() { log = original })
		selected := make(chan error, 1)
		go func() {
			_, err := fx.AccountSelect(context.Background(), fx.selectRequest())
			selected <- err
		}()
		select {
		case <-reached:
		case <-time.After(10 * time.Second):
			t.Fatal("the select never reached the cleanup")
		}

		// when
		err := fx.stop(t)
		close(release)

		// then: the stop found the start and cancelled it
		require.NoError(t, err, "the stop must reach the select, not report nothing running")
		fx.finishSelect(t, selected)
	})

	t.Run("a select with no root touches nothing relative to the working directory", func(t *testing.T) {
		// given: an account_stop.json where an empty root would point
		fx := newStartFixture(t)
		workDir := t.TempDir()
		t.Chdir(workDir)
		relative := filepath.Join(workDir, fx.accountId, accountStopFile)
		require.NoError(t, os.MkdirAll(filepath.Dir(relative), 0700))
		require.NoError(t, os.WriteFile(relative, []byte("{}"), 0600))

		// when
		_, err := fx.AccountSelect(context.Background(), &pb.RpcAccountSelectRequest{Id: fx.accountId})

		// then
		require.Error(t, err, "an empty root is rejected")
		_, statErr := os.Stat(relative)
		assert.NoError(t, statErr, "the file relative to the working directory is kept")
	})
}

func TestRemoveLeftoverAccountStopFile(t *testing.T) {
	t.Run("a directory of that name is left alone", func(t *testing.T) {
		// given
		accountDir := t.TempDir()
		dir := filepath.Join(accountDir, accountStopFile)
		require.NoError(t, os.Mkdir(dir, 0700))

		// when
		removeLeftoverAccountStopFile(accountDir)

		// then
		_, err := os.Stat(dir)
		assert.NoError(t, err)
	})

	t.Run("a link of that name is left alone, and so is its target", func(t *testing.T) {
		// given
		accountDir := t.TempDir()
		target := filepath.Join(t.TempDir(), "elsewhere.json")
		require.NoError(t, os.WriteFile(target, []byte("{}"), 0600))
		link := filepath.Join(accountDir, accountStopFile)
		require.NoError(t, os.Symlink(target, link))

		// when
		removeLeftoverAccountStopFile(accountDir)

		// then
		_, linkErr := os.Lstat(link)
		_, targetErr := os.Stat(target)
		assert.NoError(t, linkErr)
		assert.NoError(t, targetErr)
	})

	t.Run("a relative path is ignored", func(t *testing.T) {
		// given
		workDir := t.TempDir()
		t.Chdir(workDir)
		require.NoError(t, os.Mkdir("account", 0700))
		relative := filepath.Join("account", accountStopFile)
		require.NoError(t, os.WriteFile(relative, []byte("{}"), 0600))

		// when
		removeLeftoverAccountStopFile("account")

		// then
		_, err := os.Stat(relative)
		assert.NoError(t, err)
	})
}
