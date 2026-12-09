//go:build !windows

package privatefile

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenDoesNotWaitOnAFIFO(t *testing.T) {
	// given: a FIFO with no writer where the file should be
	path := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, syscall.Mkfifo(path, 0600))
	type opened struct {
		regular bool
		err     error
	}
	done := make(chan opened, 1)

	// when
	go func() {
		f, err := Open(path)
		if err != nil {
			done <- opened{err: err}
			return
		}
		defer f.Close()
		info, err := f.Stat()
		done <- opened{regular: err == nil && info.Mode().IsRegular(), err: err}
	}()

	// then: the open returns, and the handle shows that it is no file
	select {
	case got := <-done:
		require.NoError(t, got.err)
		assert.False(t, got.regular)
	case <-time.After(5 * time.Second):
		t.Fatal("the open waits for a writer")
	}
}

func TestOpenDoesNotFollowALink(t *testing.T) {
	// given
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, []byte("data"), 0600))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(target, link))

	// when
	f, err := Open(link)
	if err == nil {
		_ = f.Close()
	}

	// then
	require.Error(t, err)
}

func TestFilePermissions(t *testing.T) {
	for name, tc := range map[string]struct {
		mode             os.FileMode
		wantPrivate      bool
		wantUserWritable bool
	}{
		"only the user":            {0600, true, true},
		"readable by others":       {0644, false, true},
		"writable by the group":    {0660, false, false},
		"writable by everybody":    {0666, false, false},
		"group-writable, no other": {0620, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			// given
			path := filepath.Join(t.TempDir(), "file")
			require.NoError(t, os.WriteFile(path, []byte("data"), 0600))
			require.NoError(t, os.Chmod(path, tc.mode))
			f, err := Open(path)
			require.NoError(t, err)
			defer f.Close()
			info, err := f.Stat()
			require.NoError(t, err)

			// when / then
			assert.Equal(t, tc.wantPrivate, IsPrivate(f, info))
			assert.Equal(t, tc.wantUserWritable, IsOnlyUserWritable(f, info))
		})
	}
}
