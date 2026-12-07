package runstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const discardPrefix = ".discard-"

// ErrDiscarded means a run has been marked for deletion.
var ErrDiscarded = errors.New("run directory discarded")

func discardDir(dir string) string {
	dir = filepath.Clean(dir)
	return filepath.Join(filepath.Dir(dir), discardPrefix+filepath.Base(dir))
}

func discardPending(dir string) (bool, error) {
	info, err := os.Lstat(discardDir(dir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("invalid discard directory for %s", dir)
	}
	return true, nil
}

func checkNotDiscarded(dir string) error {
	pending, err := discardPending(dir)
	if pending {
		return ErrDiscarded
	}
	return err
}

// Publish an empty sibling directory before closing. A crash before publication
// leaves only an empty temporary directory inside the still-recoverable run.
func markDiscard(dir string) (bool, error) {
	if pending, err := discardPending(dir); pending || err != nil {
		return pending, err
	}
	tmp, err := os.MkdirTemp(dir, ".discard-")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // already removed
	}
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp)
	err = renameDurable(tmp, discardDir(dir))
	return err == nil, err
}

// Move the closed run below its marker before recursively unlinking anything.
// Even if removal stops halfway, no ledger is visible at the original path.
func finishDiscard(dir string) error {
	marker := discardDir(dir)
	moved := filepath.Join(marker, "run")
	_, err := os.Lstat(dir)
	switch {
	case err == nil:
		err = renameDurable(dir, moved)
	case errors.Is(err, os.ErrNotExist):
		// On retry the rename may already have succeeded before its sync failed.
		err = syncRenameDirs(dir, moved)
	}
	if err != nil {
		return fmt.Errorf("detach discarded run: %w", err)
	}
	return os.RemoveAll(marker)
}
