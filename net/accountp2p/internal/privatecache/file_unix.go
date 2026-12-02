//go:build !windows

package privatecache

import "os"

func Create(dir string) (*os.File, error) { return os.CreateTemp(dir, ".account-devices-*") }

func IsPrivate(f *os.File, info os.FileInfo) bool { return info.Mode().Perm()&0077 == 0 }
