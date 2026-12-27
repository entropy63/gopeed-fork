//go:build windows && (amd64 || arm64)

package download

// Added in this fork of Gopeed (25 December 2026).

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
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

// platformBinTakes says why the Recycle Bin of the drive that path is on would not keep this
// many bytes. Windows would offer to delete them for good instead.
func platformBinTakes(path string, size int64) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// Another drive can be mounted in a folder of this one, with a bin of its own or none.
	var root [windows.MAX_PATH + 1]uint16
	rootName := &root[0]
	if err := windows.GetVolumePathName(name, rootName, uint32(len(root))); err != nil {
		return errNoBin
	}
	// Network and removable drives have no Recycle Bin: Windows would delete for good there.
	if windows.GetDriveType(rootName) != windows.DRIVE_FIXED {
		return errNoBin
	}
	const policies = `Software\Microsoft\Windows\CurrentVersion\Policies\Explorer`
	for _, hive := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		if off, ok := registryNumber(hive, policies, "NoRecycleFiles"); ok && off != 0 {
			return errNoBin
		}
	}
	// The settings of the bin are kept by the drive's own name, \\?\Volume{...}\.
	var volume [windows.MAX_PATH]uint16
	if err := windows.GetVolumeNameForVolumeMountPoint(rootName, &volume[0], uint32(len(volume))); err == nil {
		volumeName := windows.UTF16ToString(volume[:])
		if start, end := strings.Index(volumeName, "{"), strings.Index(volumeName, "}"); start >= 0 && end > start {
			key := `Software\Microsoft\Windows\CurrentVersion\Explorer\BitBucket\Volume\` + volumeName[start:end+1]
			if off, ok := registryNumber(registry.CURRENT_USER, key, "NukeOnDelete"); ok && off != 0 {
				return errNoBin
			}
			if megabytes, ok := registryNumber(registry.CURRENT_USER, key, "MaxCapacity"); ok {
				return binRoom(int64(megabytes)<<20, size)
			}
		}
	}
	// Never opened or changed: Windows takes a tenth of the first 40 GB and a twentieth of the rest.
	var free, total, all uint64
	if err := windows.GetDiskFreeSpaceEx(rootName, &free, &total, &all); err != nil {
		return err
	}
	const first = 40 << 30
	room := int64(min(total, first) / 10)
	if total > first {
		room += int64((total - first) / 20)
	}
	return binRoom(room, size)
}

func binRoom(room, size int64) error {
	if size > room {
		return errBinSmall
	}
	return nil
}

func registryNumber(hive registry.Key, path, name string) (uint64, bool) {
	key, err := registry.OpenKey(hive, path, registry.QUERY_VALUE)
	if err != nil {
		return 0, false
	}
	defer key.Close()
	value, _, err := key.GetIntegerValue(name)
	return value, err == nil
}

// platformRecycle moves one file, or one folder with all that is in it, to the Recycle Bin,
// and leaves it where it is if it cannot.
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
	var size int64
	if err := filepath.WalkDir(full, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() {
			size += info.Size()
		}
		return err
	}); err != nil {
		return err
	}
	if err := platformBinTakes(full, size); err != nil {
		return err
	}
	from, err := windows.UTF16FromString(full)
	if err != nil {
		return err
	}
	if len(from) >= windows.MAX_PATH {
		return errLongPath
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
