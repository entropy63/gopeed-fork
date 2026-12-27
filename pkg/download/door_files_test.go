package download

// Added in this fork of Gopeed (27 December 2026).

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
)

// fakeBin stands in for the Recycle Bin: a folder that everything recycled is moved into.
func fakeBin(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	recycleFile = func(path string) error { return os.Rename(path, filepath.Join(bin, filepath.Base(path))) }
	binTakes = func(string, int64) error { return nil }
	t.Cleanup(func() { recycleFile, binTakes = platformRecycle, platformBinTakes })
	return bin
}

func writeFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("content of "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// torrentTask puts a torrent into the list. The files are given as "folder/name".
func torrentTask(d *Downloader, id, dir, name string, selected []int, files ...string) *Task {
	task := doneTask(d, id, dir, name, selected)
	task.Protocol = "bt"
	for _, file := range files {
		folder := filepath.ToSlash(filepath.Dir(file))
		if folder == "." {
			folder = ""
		}
		task.Meta.Res.Files = append(task.Meta.Res.Files, &base.FileInfo{Name: filepath.Base(file), Path: folder})
	}
	return task
}

func TestDoorRemovesASingleFile(t *testing.T) {
	bin := fakeBin(t)
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	writeFiles(t, dir, "فيلم عربي.mkv", "mine.txt")
	doneTask(d, "one", dir, "", nil, "فيلم عربي.mkv")

	if _, err := d.RemoveWithFiles("one", false); !errors.Is(err, ErrWrongState) {
		t.Fatalf("cancelling a finished download: %v", err)
	}
	removed, err := d.RemoveWithFiles("one", true)
	if err != nil || *removed != (Removed{Binned: 1}) {
		t.Fatalf("%+v, %v", removed, err)
	}
	wantTree(t, dir, "mine.txt")
	wantTree(t, bin, "فيلم عربي.mkv")
	if _, there := d.View("one"); there {
		t.Fatal("still in the list")
	}
	if _, err := d.RemoveWithFiles("one", true); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("a second time: %v", err)
	}
}

func TestDoorCancelledTorrentLeavesOtherFiles(t *testing.T) {
	bin := fakeBin(t)
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	writeFiles(t, dir, "Pack/a.mkv.part", "Pack/sub/b.srt", "Pack/sub/deep/c.nfo", "Pack/skipped.iso.part",
		"Pack/skipped.iso", "Pack/sub/mine.txt", "beside.txt")
	task := torrentTask(d, "bt", dir, "Pack", []int{0, 1, 2}, "a.mkv", "sub/b.srt", "sub/deep/c.nfo", "skipped.iso")
	task.Status = base.DownloadStatusPause
	task.Meta.Opts.Name = "beside.txt" // a torrent does not use it

	removed, err := d.RemoveWithFiles("bt", false)
	if err != nil {
		t.Fatal(err)
	}
	if *removed != (Removed{Binned: 4, FolderStayed: true}) {
		t.Fatalf("%+v", removed)
	}
	wantTree(t, dir, "Pack/", "Pack/skipped.iso", "Pack/sub/", "Pack/sub/mine.txt", "beside.txt")
	wantTree(t, bin, "a.mkv.part", "b.srt", "c.nfo", "skipped.iso.part")
}

func TestDoorRemovesATorrentsFolderAsOne(t *testing.T) {
	bin := fakeBin(t)
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	writeFiles(t, dir, "Pack/a.mkv", "Pack/sub/b.srt", "beside.txt")
	torrentTask(d, "bt", dir, "Pack", nil, "a.mkv", "sub/b.srt")
	removed, err := d.RemoveWithFiles("bt", true)
	if err != nil || *removed != (Removed{Binned: 2}) {
		t.Fatalf("%+v, %v", removed, err)
	}
	wantTree(t, dir, "beside.txt")
	wantTree(t, bin, "Pack/", "Pack/a.mkv", "Pack/sub/", "Pack/sub/b.srt")
}

func TestDoorAnEmptyFolderOfSomebodyElseStays(t *testing.T) {
	fakeBin(t)
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	writeFiles(t, dir, "Pack/a.mkv")
	if err := os.Mkdir(filepath.Join(dir, "Pack", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	torrentTask(d, "bt", dir, "Pack", nil, "a.mkv")
	removed, err := d.RemoveWithFiles("bt", true)
	if err != nil || *removed != (Removed{Binned: 1, FolderStayed: true}) {
		t.Fatalf("%+v, %v", removed, err)
	}
	wantTree(t, dir, "Pack/", "Pack/empty/")
}

func TestDoorFilesStayWithoutABin(t *testing.T) {
	for name, c := range map[string]struct {
		takes, recycle error
		want           StayCode
	}{
		"no bin":  {errNoBin, nil, StayNoBin},
		"too big": {errBinSmall, nil, StayTooBig},
		"in use":  {nil, errors.New("Windows could not move it"), StayInUse},
	} {
		t.Run(name, func(t *testing.T) {
			fakeBin(t)
			binTakes = func(string, int64) error { return c.takes }
			recycleFile = func(string) error {
				if c.takes != nil {
					t.Error("tried although the bin does not take it")
				}
				return c.recycle
			}
			d := newUnpackTestDownloader(t)
			dir := t.TempDir()
			writeFiles(t, dir, "Pack/a.mkv", "Pack/b.mkv")
			torrentTask(d, "bt", dir, "Pack", nil, "a.mkv", "b.mkv")
			removed, err := d.RemoveWithFiles("bt", true)
			if err != nil || removed.Binned != 0 || removed.Stayed != 2 || removed.Why != c.want {
				t.Fatalf("%+v, %v", removed, err)
			}
			wantTree(t, dir, "Pack/", "Pack/a.mkv", "Pack/b.mkv")
		})
	}
}

func TestDoorAFileOfTwoDownloadsStays(t *testing.T) {
	fakeBin(t)
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	writeFiles(t, dir, "Pack/a.mkv", "Pack/b.mkv")
	torrentTask(d, "first", dir, "Pack", nil, "a.mkv", "b.mkv")
	torrentTask(d, "second", dir, "Pack", nil, "a.mkv")
	removed, err := d.RemoveWithFiles("first", true)
	if err != nil || *removed != (Removed{Binned: 1, Stayed: 1, Why: StayShared, FolderStayed: true}) {
		t.Fatalf("%+v, %v", removed, err)
	}
	wantTree(t, dir, "Pack/", "Pack/a.mkv")
}

func TestDoorWhatNeverStartedHasNoFiles(t *testing.T) {
	fakeBin(t)
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	writeFiles(t, dir, "a.bin") // somebody else's
	task := doneTask(d, "one", dir, "", nil, "a.bin")
	task.Status = base.DownloadStatusWait
	task.NeedsPreparation = true
	removed, err := d.RemoveWithFiles("one", false)
	if err != nil || *removed != (Removed{}) {
		t.Fatalf("%+v, %v", removed, err)
	}
	wantTree(t, dir, "a.bin")
}

func TestDoorHostileNamesTouchNothing(t *testing.T) {
	fakeBin(t)
	for name, set := range map[string]func(*fetcher.FetcherMeta){
		"folder":      func(m *fetcher.FetcherMeta) { m.Res.Name = ".." },
		"file":        func(m *fetcher.FetcherMeta) { m.Res.Files[0].Name = `..\..\outside.txt` },
		"file's path": func(m *fetcher.FetcherMeta) { m.Res.Files[0].Path = "../.." },
		"own name":    func(m *fetcher.FetcherMeta) { m.Opts.Name = ".." },
		"itself":      func(m *fetcher.FetcherMeta) { m.Res.Name = "." },
	} {
		for _, forGood := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				d := newUnpackTestDownloader(t)
				top := t.TempDir()
				writeFiles(t, top, "outside.txt", "dir/inside.txt", "dir/downloads/other.txt")
				task := doneTask(d, "bad", filepath.Join(top, "dir", "downloads"), "Pack", nil, "outside.txt")
				set(task.Meta)
				if forGood { // Gopeed's own way
					if err := d.Delete(&TaskFilter{IDs: []string{"bad"}}, true); err != nil {
						t.Fatal(err)
					}
				} else if removed, err := d.RemoveWithFiles("bad", true); err != nil || removed.Binned != 0 || removed.Why != StayUnsafe {
					t.Fatalf("%+v, %v", removed, err)
				}
				wantTree(t, top, "outside.txt", "dir/", "dir/inside.txt", "dir/downloads/", "dir/downloads/other.txt")
			})
		}
	}
}

func TestDoorHostileNameIsRefusedBeforeItStarts(t *testing.T) {
	manager := &generationTestManager{}
	d := NewDownloader(&DownloaderConfig{StorageDir: t.TempDir(), TempDir: t.TempDir(), FetchManagers: []fetcher.FetcherManager{manager}})
	if err := d.Setup(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	id, err := d.CreateDirect(&base.Request{URL: "generation://x"}, &base.Options{Path: t.TempDir(), Name: ".."})
	if err != nil {
		t.Fatal(err)
	}
	if view := waitForStatus(t, d, id, base.DownloadStatusError); view.Fail != FailUnsafeName {
		t.Fatalf("why %q", view.Fail)
	}
	if n := manager.starts.Load(); n != 0 {
		t.Fatalf("it was started %d times", n)
	}
}

func TestDoorPathKey(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows has several names for one file")
	}
	if a, b := pathKey(`C:\Dl\What...\A.TXT`), pathKey(`c:\dl\what\a.txt. `); a != b {
		t.Fatalf("%q and %q", a, b)
	}
}

func TestDoorViewHoldsNoPathOrAddress(t *testing.T) {
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	task := doneTask(d, "one", dir, "", nil, "ملف مضغوط.zip")
	task.Meta.Req = &base.Request{URL: "https://user:secret@example.com/x?token=1"}
	view, ok := d.View("one")
	if !ok || view.Name != "ملف مضغوط.zip" || !view.CanUnpack || view.Files != 1 {
		t.Fatalf("%+v", view)
	}
	task.Meta.Opts.Name = `C:\Users\somebody\file.txt`
	if view, _ = d.View("one"); strings.ContainsAny(view.Name, `\/`) {
		t.Fatalf("a path as the name: %q", view.Name)
	}
	if _, ok := d.View(""); ok {
		t.Fatal("an empty ID is a download")
	}
}

func TestDoorFolders(t *testing.T) {
	d := newUnpackTestDownloader(t)
	top := t.TempDir()
	cfg, err := d.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DownloadDir = filepath.Join(top, "standard")
	if err := d.PutConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"oldest", "b", "c", "standard", "d", "e", "f", "f"} {
		doneTask(d, dir, filepath.Join(top, dir), "", nil, "x")
	}
	var names []string
	for _, dir := range d.DownloadFolders() {
		names = append(names, filepath.Base(dir))
	}
	if !slices.Equal(names, []string{"standard", "f", "e", "d", "c", "b"}) {
		t.Fatalf("%q", names)
	}
}
