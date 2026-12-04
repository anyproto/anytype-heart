//go:build !windows

package runstore

import (
	"errors"
	"os"
	"path/filepath"
)

func renameDurable(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return syncRenameDirs(from, to)
}

func syncRenameDirs(from, to string) error {
	for _, path := range []string{filepath.Dir(to), filepath.Dir(from)} {
		dir, err := os.Open(path)
		if err != nil {
			return err
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return err
		}
	}
	return nil
}
