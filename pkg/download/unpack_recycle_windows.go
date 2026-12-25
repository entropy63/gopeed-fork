//go:build windows && (amd64 || arm64)

package download

// Added in this fork of Gopeed (25 December 2026).

import (
	"errors"
	"fmt"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procFileOperation = windows.NewLazySystemDLL("shell32.dll").NewProc("SHFileOperationW")

// SHFILEOPSTRUCTW as laid out on 64-bit Windows.
type fileOperation struct {
	window        uintptr
	function      uint32
	from          *uint16
	to            *uint16
	flags         uint16
	aborted       int32
	nameMappings  uintptr
	progressTitle *uint16
}

// platformRecycle moves one file to the Recycle Bin, and leaves it where it is if it cannot.
func platformRecycle(path string) error {
	const (
		foDelete           = 3
		fofSilent          = 0x0004
		fofNoConfirmation  = 0x0010
		fofAllowUndo       = 0x0040
		fofNoErrorUI       = 0x0400
		fofWantNukeWarning = 0x4000 // ask, never silently delete for good
	)
	full, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	root, err := windows.UTF16PtrFromString(filepath.VolumeName(full) + `\`)
	if err != nil {
		return err
	}
	// Network and removable drives have no Recycle Bin: Windows would delete for good there.
	if windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return errors.New("this drive has no Recycle Bin")
	}
	from, err := windows.UTF16FromString(full)
	if err != nil {
		return err
	}
	if len(from) >= windows.MAX_PATH {
		return errors.New("its path is too long for the Recycle Bin")
	}
	from = append(from, 0) // the list of paths ends with an empty one
	operation := fileOperation{
		function: foDelete,
		from:     &from[0],
		flags:    fofSilent | fofNoConfirmation | fofAllowUndo | fofNoErrorUI | fofWantNukeWarning,
	}
	code, _, _ := procFileOperation.Call(uintptr(unsafe.Pointer(&operation)))
	if code != 0 || operation.aborted != 0 {
		return fmt.Errorf("Windows could not move it to the Recycle Bin (code %d)", code)
	}
	if pathTaken(full) {
		return errors.New("Windows could not move it to the Recycle Bin")
	}
	return nil
}
