//go:build !windows

// Package privatefile writes and reads small files of the account repository
// that only the user who runs the app may read or change: the cache of the
// account record, the markers that decide something by being there.
package privatefile

import (
	"fmt"
	"os"
	"syscall"
)

// Create makes a new file in dir that only the current user can open. Its
// name starts with prefix; the caller writes it and renames it into place.
func Create(dir, prefix string) (*os.File, error) {
	// os.CreateTemp creates with O_EXCL and mode 0600
	f, err := os.CreateTemp(dir, prefix+"*")
	if err != nil {
		return nil, fmt.Errorf("create private file: %w", err)
	}
	return f, nil
}

// Open opens path for reading without following a link at its last element
// and without waiting: a FIFO with no writer would otherwise block the open
// for ever, before the caller can see that it is no regular file. The caller
// checks the type on the handle it got.
func Open(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open private file: %w", err)
	}
	return f, nil
}

// IsPrivate reports whether the open file belongs to the current user and
// nobody else can read or write it.
func IsPrivate(f *os.File, info os.FileInfo) bool {
	return ownedByUser(info) && info.Mode().Perm()&0077 == 0
}

// IsOnlyUserWritable reports whether the open file belongs to the current
// user and nobody else can write it. It is the check for a file whose
// content authorizes something and holds no secret.
func IsOnlyUserWritable(f *os.File, info os.FileInfo) bool {
	return ownedByUser(info) && info.Mode().Perm()&0022 == 0
}

func ownedByUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
