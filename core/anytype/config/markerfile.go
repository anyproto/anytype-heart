package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// The marker files of the account repository (the global P2P opt-out, the
// account creation marker) are small files whose presence or content decides
// something. They are written the same way:
//   - to a private temporary file created exclusively next to the target,
//     synced, then renamed over it: the target is replaced as a directory
//     entry, never opened, so a link at its path is not followed and a
//     half-written marker is never seen;
//   - the directory is synced after a rename or a removal, so an acknowledged
//     change survives a power loss where the filesystem allows it.

// maxMarkerSize bounds what is read from a marker.
const maxMarkerSize = 4096

func writeMarkerFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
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

// readMarkerFile reads a marker that is a regular file of a sane size. A link
// or anything else at the path is not read.
func readMarkerFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("marker %s is not a regular file", filepath.Base(path))
	}
	if info.Size() > maxMarkerSize {
		return nil, fmt.Errorf("marker %s is too large", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxMarkerSize))
}
