package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/anyproto/anytype-heart/util/privatefile"
)

// The marker files of the account repository (the global P2P opt-out, the
// account creation marker) are small files whose presence or content decides
// something. They are written the same way:
//   - to a private temporary file created exclusively next to the target,
//     synced, then renamed over it: the target is replaced as a directory
//     entry, never opened, so a link at its path is not followed and a
//     half-written marker is never seen. Private means that only the user
//     who runs the app can open it: mode 0600, and on Windows an owner-only
//     DACL instead of the one inherited from the directory;
//   - the directory is synced after a rename or a removal, so an acknowledged
//     change survives a power loss where the filesystem allows it.

// maxMarkerSize bounds a marker, for the reader and the writer alike: what
// is written can always be read back. A marker that cannot be read counts as
// "published everywhere", so one that outgrew its reader would turn a
// withdrawal on one relay set into one on every set. 64 KiB holds the
// publication marker of several hundred relay sets.
const maxMarkerSize = 64 * 1024

var errMarkerTooLarge = errors.New("marker is too large to be read back")

func writeMarkerFile(path string, data []byte) error {
	if len(data) > maxMarkerSize {
		return fmt.Errorf("write marker %s: %w", filepath.Base(path), errMarkerTooLarge)
	}
	dir := filepath.Dir(path)
	tmp, err := privatefile.Create(dir, "."+filepath.Base(path)+".")
	if err != nil {
		return fmt.Errorf("create temporary marker: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write marker: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sync marker: %w", err)
	}
	if err = tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close marker: %w", err)
	}
	if err = os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("replace marker: %w", err)
	}
	syncDir(dir)
	return nil
}

func removeMarkerFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove marker: %w", err)
	}
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir makes a rename or a removal in dir durable. Best effort: not every
// platform can sync a directory.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// markerEntryExists reports whether anything is at path, without following a
// link: a link, also a dangling one, is something.
func markerEntryExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// readMarkerFile reads a marker whose content authorizes something. Every
// check is made on the handle that is then read, so nothing can be swapped
// in between a check and the read: the marker must be a regular file of a
// sane size, owned by the user who runs the app, that nobody else can write.
// A link at the path is not followed, and a FIFO does not hold the open.
func readMarkerFile(path string) ([]byte, error) {
	f, err := privatefile.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("open marker %s: %w", filepath.Base(path), err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat marker %s: %w", filepath.Base(path), err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("marker %s is not a regular file", filepath.Base(path))
	}
	if info.Size() > maxMarkerSize {
		return nil, fmt.Errorf("marker %s is too large", filepath.Base(path))
	}
	if !privatefile.IsOnlyUserWritable(f, info) {
		return nil, fmt.Errorf("marker %s can be written by somebody else", filepath.Base(path))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMarkerSize))
	if err != nil {
		return nil, fmt.Errorf("read marker %s: %w", filepath.Base(path), err)
	}
	return data, nil
}
