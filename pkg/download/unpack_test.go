package download

// Added in this fork of Gopeed (25 December 2026).

import (
	"archive/zip"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
)

// tree lists the files under dir, with forward slashes.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if entry.IsDir() {
			rel += "/"
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func makeZip(t *testing.T, path string, entries ...string) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	w := zip.NewWriter(file)
	for _, name := range entries {
		f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("content of " + name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func copyFixtures(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join("testdata", "unpack", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func wantTree(t *testing.T, dir string, want ...string) {
	t.Helper()
	got := tree(t, dir)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("folder holds %q, want %q", got, want)
	}
}

func TestUnpackNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	makeZip(t, filepath.Join(dir, "pack.zip"), "pack/a.txt")
	if err := os.MkdirAll(filepath.Join(dir, "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(dir, "pack", "a.txt")
	if err := os.WriteFile(mine, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := unpackArchive(filepath.Join(dir, "pack.zip"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Output != filepath.Join(dir, "pack (2)") || result.KeepReason != "" {
		t.Fatalf("got %+v", result)
	}
	if data, _ := os.ReadFile(mine); string(data) != "mine" {
		t.Fatalf("the existing file changed: %q", data)
	}
	wantTree(t, dir, "pack.zip", "pack/", "pack/a.txt", "pack (2)/", "pack (2)/a.txt")
}

func TestUnpackPlacement(t *testing.T) {
	dir := t.TempDir()
	makeZip(t, filepath.Join(dir, "two.zip"), "a.txt", "b.txt")
	makeZip(t, filepath.Join(dir, "one.zip"), "only.txt")
	for _, name := range []string{"two.zip", "one.zip", "one.zip"} {
		if _, err := unpackArchive(filepath.Join(dir, name), "", nil); err != nil {
			t.Fatal(err)
		}
	}
	wantTree(t, dir, "two.zip", "one.zip", "two/", "two/a.txt", "two/b.txt", "only.txt", "only (2).txt")
}

func TestUnpackRefusesEntriesThatLeaveTheFolder(t *testing.T) {
	for _, entry := range []string{"../evil.txt", `..\evil.txt`, "a/../../evil.txt", "/evil.txt", `C:\evil.txt`, ".. /evil.txt"} {
		dir := filepath.Join(t.TempDir(), "inside")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		makeZip(t, filepath.Join(dir, "bad.zip"), "good.txt", entry)
		if _, err := unpackArchive(filepath.Join(dir, "bad.zip"), "", nil); err == nil {
			t.Fatalf("%q was accepted", entry)
		}
		wantTree(t, filepath.Dir(dir), "inside/", "inside/bad.zip")
	}
}

func TestUnpackDamagedLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "broken.zip")
	makeZip(t, path, "a.txt", "b.txt")
	data, _ := os.ReadFile(path)
	// Change one byte of the second file's content, so its checksum no longer fits.
	i := strings.Index(string(data), "content of b.txt")
	data[i] = 'C'
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := unpackArchive(path, "", nil); err == nil {
		t.Fatal("damaged archive was accepted")
	}
	wantTree(t, dir, "broken.zip")
}

func TestUnpackPasswords(t *testing.T) {
	for _, name := range []string{"zipcrypto.zip", "aes.zip", "password.7z", "password-names.7z"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			copyFixtures(t, dir, name)
			path := filepath.Join(dir, name)
			if err := checkPassword(path, ""); !errors.Is(err, ErrUnpackPasswordNeeded) {
				t.Fatalf("no password: %v", err)
			}
			if err := checkPassword(path, "wrong"); !errors.Is(err, ErrUnpackWrongPassword) {
				t.Fatalf("wrong password: %v", err)
			}
			if _, err := unpackArchive(path, "wrong", nil); err == nil {
				t.Fatal("wrong password was accepted")
			}
			wantTree(t, dir, name)
			if err := checkPassword(path, "secret"); err != nil {
				t.Fatalf("right password: %v", err)
			}
			result, err := unpackArchive(path, "secret", nil)
			if err != nil {
				t.Fatal(err)
			}
			wantTree(t, dir, name, "pack/", "pack/a.txt", "pack/b.bin")
			if data, _ := os.ReadFile(filepath.Join(result.Output, "a.txt")); string(data) != "hello from the archive\n" {
				t.Fatalf("content %q", data)
			}
		})
	}
}

func TestUnpackSplitArchives(t *testing.T) {
	for first, parts := range map[string][]string{
		"split.7z.001":    {"split.7z.001", "split.7z.002", "split.7z.003", "split.7z.004"},
		"test.part01.rar": {"test.part01.rar", "test.part02.rar"},
	} {
		t.Run(first, func(t *testing.T) {
			dir := t.TempDir()
			copyFixtures(t, dir, parts...)
			if got, _ := firstVolume(filepath.Join(dir, parts[1])); got != filepath.Join(dir, first) {
				t.Fatalf("first volume of %s is %s", parts[1], got)
			}
			result, err := unpackArchive(filepath.Join(dir, first), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Volumes) != len(parts) || result.KeepReason != "" {
				t.Fatalf("got %+v", result)
			}
			if len(tree(t, dir)) <= len(parts) {
				t.Fatalf("nothing was unpacked: %q", tree(t, dir))
			}
		})
	}
}

func TestSafeNames(t *testing.T) {
	for name, want := range map[string]string{
		"a/b.txt":       "a/b.txt",
		"./a//b.":       "a/b",
		"CON.txt":       "_CON.txt",
		"a:stream":      "",
		"what?.txt":     "what_.txt",
		"..":            "",
		"dir/x|y<z>.sh": "dir/x_y_z_.sh",
	} {
		got, ok := safeRelative(name)
		// "a:stream" looks like a drive letter and is refused outright.
		if want == "" && ok || want != "" && filepath.ToSlash(got) != want {
			t.Errorf("safeRelative(%q) = %q, %v", name, got, ok)
		}
	}
}

// doneTask puts a finished download with these files into the downloader.
func doneTask(d *Downloader, id, folder, name string, selected []int, files ...string) *Task {
	task := newUnpackTestTask(id, folder, name, selected, files...)
	task.Status = base.DownloadStatusDone
	addToList(d, task)
	return task
}

// addToList shows a task to the engine, whose goroutines go through the list all the time.
// From here on it may only be changed with changeTask.
func addToList(d *Downloader, task *Task) {
	task.known = task.look()
	d.lock.Lock()
	defer d.lock.Unlock()
	d.tasks = append(d.tasks, task)
}

// changeTask changes a task that is in the list already, under the locks the engine uses.
func changeTask(task *Task, change func()) {
	task.lock.Lock()
	defer task.lock.Unlock()
	task.statusLock.Lock()
	defer task.statusLock.Unlock()
	change()
	task.known = task.look()
}

func TestUnpackAndDeleteTorrentSelection(t *testing.T) {
	var recycled []string
	recycleFile = func(path string) error {
		recycled = append(recycled, filepath.Base(path))
		return os.Remove(path)
	}
	defer func() { recycleFile = platformRecycle }()

	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	folder := filepath.Join(dir, "Pack")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	makeZip(t, filepath.Join(folder, "picked.zip"), "picked.txt")
	makeZip(t, filepath.Join(folder, "skipped.zip"), "skipped.txt")
	task := doneTask(d, "bt", dir, "Pack", []int{0}, "picked.zip", "skipped.zip")

	count, err := d.Unpack(&UnpackRequest{IDs: []string{"bt"}, Delete: true})
	if err != nil || count != 1 {
		t.Fatalf("count %d, err %v", count, err)
	}
	waitForUnpack(t, task)
	if task.Progress.ExtractStatus != ExtractStatusDone || task.Progress.ExtractMessage != "" {
		t.Fatalf("status %q, message %q", task.Progress.ExtractStatus, task.Progress.ExtractMessage)
	}
	if !slices.Equal(recycled, []string{"picked.zip"}) {
		t.Fatalf("recycled %q", recycled)
	}
	wantTree(t, folder, "picked.txt", "skipped.zip")
}

func TestUnpackKeepsTheArchiveWithoutARecycleBin(t *testing.T) {
	// Stand in for a drive with no Recycle Bin, so that this runs the same on Windows.
	recycleFile = func(string) error { return errors.New("this drive has no Recycle Bin") }
	defer func() { recycleFile = platformRecycle }()

	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	makeZip(t, filepath.Join(dir, "a.zip"), "a.txt")
	task := doneTask(d, "one", dir, "", nil, "a.zip")
	if _, err := d.Unpack(&UnpackRequest{IDs: []string{"one"}, Delete: true}); err != nil {
		t.Fatal(err)
	}
	waitForUnpack(t, task)
	if !strings.Contains(task.Progress.ExtractMessage, "was kept") {
		t.Fatalf("message %q", task.Progress.ExtractMessage)
	}
	wantTree(t, dir, "a.zip", "a.txt")
}

func TestUnpackRefusals(t *testing.T) {
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	doneTask(d, "text", dir, "", nil, "notes.txt")
	running := doneTask(d, "running", dir, "", nil, "half.zip")
	changeTask(running, func() { running.Status = base.DownloadStatusRunning })
	copyFixtures(t, dir, "aes.zip")
	doneTask(d, "locked", dir, "", nil, "aes.zip")

	for id, want := range map[string]error{
		"text":    ErrUnpackNoArchive,
		"missing": ErrTaskNotFound,
		"locked":  ErrUnpackPasswordNeeded,
	} {
		if _, err := d.Unpack(&UnpackRequest{IDs: []string{id}}); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", id, err, want)
		}
	}
	if _, err := d.Unpack(&UnpackRequest{IDs: []string{"running"}}); err == nil || !strings.Contains(err.Error(), "finished") {
		t.Errorf("running: %v", err)
	}
}

func newUnpackTestDownloader(t *testing.T) *Downloader {
	t.Helper()
	d := NewDownloader(&DownloaderConfig{StorageDir: t.TempDir(), TempDir: t.TempDir()})
	if err := d.Setup(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Clear() })
	return d
}

func newUnpackTestTask(id, folder, name string, selected []int, files ...string) *Task {
	task := &Task{
		ID: id,
		Meta: &fetcher.FetcherMeta{
			Req:  &base.Request{},
			Opts: &base.Options{Path: folder, SelectFiles: selected},
			Res:  &base.Resource{Name: name},
		},
		Progress: &Progress{},
	}
	for _, file := range files {
		task.Meta.Res.Files = append(task.Meta.Res.Files, &base.FileInfo{Name: file})
	}
	initTask(task)
	return task
}

func waitForUnpack(t *testing.T, task *Task) {
	t.Helper()
	var status ExtractStatus
	for i := 0; i < 500; i++ {
		changeTask(task, func() { status = task.Progress.ExtractStatus })
		if status == ExtractStatusDone || status == ExtractStatusError {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("unpack did not finish, status %q", status)
}
