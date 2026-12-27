package util

// Added in this fork of Gopeed (27 December 2026).

import (
	"regexp"
	"slices"
	"strings"
)

var windowsDeviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9¹²³]|lpt[0-9¹²³]|conin\$|conout\$)$`)

// LeavesFolder reports whether a name or relative path that came from outside could mean
// something else than an entry inside the folder it is joined to. Both kinds of slashes
// separate, and Windows drops trailing dots and spaces, so ".. " and "..." count as well.
// An empty name is not judged: it means that there is none.
func LeavesFolder(name string) bool {
	if name == "" {
		return false
	}
	if strings.ContainsRune(name, 0) {
		return true
	}
	named := false
	for _, part := range strings.FieldsFunc(name, isSlash) {
		if part == "." {
			continue
		}
		if strings.Trim(part, ". ") == "" {
			return true
		}
		named = true
	}
	return !named
}

// IsWindowsDevice reports whether Windows opens a device under this name, not a file.
func IsWindowsDevice(name string) bool {
	stem, _, _ := strings.Cut(name, ".")
	return windowsDeviceName.MatchString(strings.TrimRight(stem, " "))
}

// WindowsMisreads reports whether Windows would not make an ordinary file of this name: it
// opens a device, or takes what follows a colon for a hidden part of another file.
func WindowsMisreads(name string) bool {
	return strings.ContainsRune(name, ':') ||
		slices.ContainsFunc(strings.FieldsFunc(name, isSlash), IsWindowsDevice)
}

func isSlash(r rune) bool { return r == '/' || r == '\\' }

// notSpecial changes a name that is the folder itself, its parent or a Windows device.
func notSpecial(name string) string {
	if strings.Trim(name, ". ") == "" {
		return strings.Repeat("_", len(name))
	}
	if IsWindowsDevice(name) {
		return "_" + name
	}
	return name
}
