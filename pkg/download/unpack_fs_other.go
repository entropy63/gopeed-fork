//go:build !windows

package download

// Added in this fork of Gopeed (25 December 2026).

import (
	"io/fs"
	"os"
)

// renameNoReplace fails instead of replacing what is already at to.
func renameNoReplace(from, to string) error {
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if info.Mode().IsRegular() {
		if err := os.Link(from, to); err == nil {
			return os.Remove(from)
		} else if os.IsExist(err) {
			return err
		}
	}
	if pathTaken(to) {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: fs.ErrExist}
	}
	return os.Rename(from, to)
}

func markFromInternet(string, map[string]int64) {}
