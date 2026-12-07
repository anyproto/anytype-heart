package runstore

import "golang.org/x/sys/windows"

func renameDurable(from, to string) error {
	oldPath, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	newPath, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(oldPath, newPath, windows.MOVEFILE_WRITE_THROUGH)
}

// MoveFileEx waits for the move to reach disk before it returns.
func syncRenameDirs(_, _ string) error { return nil }
