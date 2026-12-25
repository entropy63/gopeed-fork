//go:build !(windows && (amd64 || arm64))

package download

// Added in this fork of Gopeed (25 December 2026).

import "errors"

// platformRecycle keeps the file: deleting for good is never an option here.
func platformRecycle(string) error {
	return errors.New("this system has no Recycle Bin that Gopeed can use")
}
