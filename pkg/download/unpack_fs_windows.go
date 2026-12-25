//go:build windows

package download

// Added in this fork of Gopeed (25 December 2026).

import (
	"os"

	"golang.org/x/sys/windows"
)

// renameNoReplace fails instead of replacing what is already at to (os.Rename replaces files).
func renameNoReplace(from, to string) error {
	source, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFile(source, target)
}

// markFromInternet copies Windows' "this came from the internet" note from the archive to the
// unpacked files, so Windows still warns before running one of them.
func markFromInternet(archive string, files map[string]int64) {
	mark, err := os.ReadFile(archive + ":Zone.Identifier")
	if err != nil {
		return
	}
	for path := range files {
		_ = os.WriteFile(path+":Zone.Identifier", mark, 0o644)
	}
}
