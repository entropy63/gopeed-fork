//go:build !(windows && (amd64 || arm64))

package download

// Added in this fork of Gopeed (25 December 2026).

// platformRecycle keeps the file: deleting for good is never an option here.
func platformRecycle(string) error { return errNoBin }

func platformBinTakes(string, int64) error { return errNoBin }
