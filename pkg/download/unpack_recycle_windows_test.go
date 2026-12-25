//go:build windows && (amd64 || arm64)

package download

// Added in this fork of Gopeed (25 December 2026).

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The real Recycle Bin: the file has to leave its folder and still exist in the bin.
func TestRecycleKeepsTheFile(t *testing.T) {
	mark := "gopeed fork recycle test " + time.Now().String()
	path := filepath.Join(t.TempDir(), "recycle-me.txt")
	if err := os.WriteFile(path, []byte(mark), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := platformRecycle(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("still in its folder: %v", err)
	}
	found := false
	bin := filepath.VolumeName(path) + `\$Recycle.Bin`
	filepath.WalkDir(bin, func(p string, entry fs.DirEntry, err error) error {
		// Other users' bins can't be read; carry on past them.
		if err != nil || entry.IsDir() || !strings.HasPrefix(entry.Name(), "$R") {
			return nil
		}
		if data, err := os.ReadFile(p); err == nil && string(data) == mark {
			found = true
			os.Remove(p)
		}
		return nil
	})
	if !found {
		t.Fatalf("not found in %s: it was deleted for good", bin)
	}
}
