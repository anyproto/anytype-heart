package runstore

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/stretchr/testify/require"
)

type observeDBClose struct {
	anystore.DB
	after func()
}

func (d observeDBClose) Close() error {
	err := d.DB.Close()
	d.after()
	return err
}

func TestDropSkipsFinalCheckpoint(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	s := createStore(t, dir)
	path := filepath.Join(dir, dbFileName)
	require.NoError(t, s.RecordCreated(context.Background(), "page", "object"))
	main, err := os.ReadFile(path)
	require.NoError(t, err)
	wal, err := os.ReadFile(path + "-wal")
	require.NoError(t, err)
	require.NotEmpty(t, wal)
	observed := false
	s.db = observeDBClose{s.db, func() {
		observed = true
		require.DirExists(t, discardDir(dir))
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, main, got)
		got, err = os.ReadFile(path + "-wal")
		require.NoError(t, err)
		require.Equal(t, wal, got)
	}}
	require.NoError(t, s.Drop())
	require.True(t, observed)
	require.NoDirExists(t, dir)
	require.NoDirExists(t, discardDir(dir))
	require.NoError(t, s.Drop())
}

func TestRetainedCloseCheckpointsLedger(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	s := createStore(t, dir)
	ctx := context.Background()
	require.NoError(t, s.RecordCreated(ctx, "page", "object"))
	require.NoError(t, s.Close())

	// A copy of the main file alone must contain the retained state.
	copyDir := t.TempDir()
	data, err := os.ReadFile(filepath.Join(dir, dbFileName))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(copyDir, dbFileName), data, 0600))
	reopened, err := Open(ctx, copyDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	scope, err := reopened.CompensationInputs(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"object"}, scope.Created)
}

func TestDropFailureKeepsLedger(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	s := createStore(t, dir)
	ctx := context.Background()
	require.NoError(t, s.RecordCreated(ctx, "page", "object"))
	// A file at the marker path prevents publishing the discard decision.
	require.NoError(t, os.WriteFile(discardDir(dir), nil, 0600))
	require.Error(t, s.Drop())
	require.False(t, IsActive(dir))
	require.NoError(t, os.Remove(discardDir(dir)))
	reopened, err := OpenExclusive(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	scope, err := reopened.CompensationInputs(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"object"}, scope.Created)
}
