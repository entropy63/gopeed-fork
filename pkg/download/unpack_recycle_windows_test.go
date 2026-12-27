//go:build windows && (amd64 || arm64)

package download

// Added in this fork of Gopeed (25 December 2026).

import (
	"errors"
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

// A torrent's folder has to arrive in the bin whole.
func TestDoorRealBinKeepsAFolder(t *testing.T) {
	mark := "gopeed fork folder test " + time.Now().String()
	dir := t.TempDir()
	folder := filepath.Join(dir, "مسلسل")
	writeFiles(t, folder, "a.txt", "sub/b.txt")
	if err := os.WriteFile(filepath.Join(folder, "sub", "mark.txt"), []byte(mark), 0o644); err != nil {
		t.Fatal(err)
	}
	d := newUnpackTestDownloader(t)
	torrentTask(d, "bt", dir, "مسلسل", nil, "a.txt", "sub/b.txt", "sub/mark.txt")
	removed, err := d.RemoveWithFiles("bt", true)
	if err != nil || *removed != (Removed{Binned: 3}) {
		t.Fatalf("%+v, %v", removed, err)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatalf("still there: %v", err)
	}
	found := ""
	filepath.WalkDir(filepath.VolumeName(dir)+`\$Recycle.Bin`, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() != "mark.txt" {
			return nil
		}
		if data, err := os.ReadFile(p); err == nil && string(data) == mark {
			found = filepath.Dir(filepath.Dir(p))
		}
		return nil
	})
	if found == "" {
		t.Fatal("not found in the bin: it was deleted for good")
	}
	os.RemoveAll(found)
}

func TestDoorBinRefusesWhatItWouldNotKeep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	if err := platformBinTakes(path, 1); err != nil {
		t.Fatalf("one byte: %v", err)
	}
	if err := platformBinTakes(path, 1<<60); !errors.Is(err, errBinSmall) {
		t.Fatalf("far too much: %v", err)
	}
	if err := platformBinTakes(`\\127.0.0.1\share\x`, 1); !errors.Is(err, errNoBin) {
		t.Fatalf("a network drive: %v", err)
	}
}
