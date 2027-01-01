package download

// Added in this fork of Gopeed (1 January 2027): an unfinished download goes off the list, and
// what it has written stays. All servers here are pretend ones on 127.0.0.1.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
)

// wantForgotten checks that nothing in the list or in the storage knows the download.
func wantForgotten(t *testing.T, d *Downloader, id string) {
	t.Helper()
	if _, there := d.View(id); there {
		t.Fatal("still in the list")
	}
	for _, bucket := range []string{bucketTask, bucketSave, bucketTaskStats} {
		var value any
		if there, err := d.storage.Get(bucket, id, &value); err != nil || there {
			t.Fatalf("still stored in %s, %v", bucket, err)
		}
	}
}

// contents reads all files below dir.
func contents(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// wantLeftAlone checks that nobody has the files open, and that after later nothing is written to
// them or beside them. Windows does not rename a file that is open.
func wantLeftAlone(t *testing.T, dir string, later func()) {
	t.Helper()
	before := contents(t, dir)
	for path := range before {
		if err := os.Rename(path, path+".moved"); err != nil {
			t.Fatalf("still in use: %v", err)
		}
		if err := os.Rename(path+".moved", path); err != nil {
			t.Fatal(err)
		}
	}
	later()
	time.Sleep(300 * time.Millisecond)
	after := contents(t, dir)
	if len(after) != len(before) {
		t.Fatalf("%d files became %d", len(before), len(after))
	}
	for path, data := range before {
		if !bytes.Equal(after[path], data) {
			t.Fatalf("%s has changed", filepath.Base(path))
		}
	}
}

// firstPiece lets one piece of every answer through, and the rest when the gate opens.
type firstPiece struct {
	http.ResponseWriter
	r    *http.Request
	gate chan struct{}
	sent bool
}

func (w *firstPiece) Write(data []byte) (int, error) {
	if w.sent {
		select {
		case <-w.gate:
		case <-w.r.Context().Done():
			return 0, w.r.Context().Err()
		}
	}
	w.sent = true
	n, err := w.ResponseWriter.Write(data)
	w.ResponseWriter.(http.Flusher).Flush()
	return n, err
}

func TestDoorKeepsAnUnfinishedFile(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	for _, state := range []base.Status{
		base.DownloadStatusRunning, base.DownloadStatusPause, base.DownloadStatusWait, base.DownloadStatusError,
	} {
		t.Run(string(state), func(t *testing.T) {
			gate := make(chan struct{})
			open := sync.OnceFunc(func() { close(gate) })
			var broken atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if broken.Load() {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				http.ServeContent(&firstPiece{ResponseWriter: w, r: r, gate: gate}, r, "film.bin", time.Unix(1, 0), bytes.NewReader(content))
			}))
			defer server.Close()
			defer server.CloseClientConnections()
			defer open()

			temp, dir := t.TempDir(), t.TempDir()
			d := NewDownloader(&DownloaderConfig{Storage: NewMemStorage(), StorageDir: t.TempDir(), TempDir: temp})
			if err := d.Setup(); err != nil {
				t.Fatal(err)
			}
			defer d.Clear()
			cfg, err := d.GetConfig()
			if err != nil {
				t.Fatal(err)
			}
			cfg.MaxRunning = 1
			cfg.ProtocolConfig["http"] = map[string]any{"connections": 1, "maxRetries": 0}
			if err := d.PutConfig(cfg); err != nil {
				t.Fatal(err)
			}
			add := func(dir string) string {
				t.Helper()
				id, err := d.CreateDirect(&base.Request{URL: server.URL + "/film.bin"}, &base.Options{Path: dir, Name: "film.bin"})
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			id := add(dir)
			file := filepath.Join(dir, "film.bin")
			begun := content[:16<<10]
			for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
				if data, _ := os.ReadFile(file); bytes.HasPrefix(data, begun) {
					break
				}
				if time.Since(start) > 20*time.Second {
					t.Fatal("nothing was downloaded")
				}
			}
			switch state {
			case base.DownloadStatusPause:
				if err := d.Pause(&TaskFilter{IDs: []string{id}}); err != nil {
					t.Fatal(err)
				}
			case base.DownloadStatusWait:
				if err := d.GoOn(add(t.TempDir())); err != nil {
					t.Fatal(err)
				}
			case base.DownloadStatusError:
				broken.Store(true)
				server.CloseClientConnections()
			}
			waitForStatus(t, d, id, state)

			if err := d.RemoveKeepingFiles(id); err != nil {
				t.Fatal(err)
			}
			wantForgotten(t, d, id)
			wantTree(t, dir, "film.bin")
			data, err := os.ReadFile(file)
			if err != nil || len(data) != len(content) || !bytes.HasPrefix(data, begun) || bytes.Equal(data, content) {
				t.Fatalf("%d bytes of %d, %v", len(data), len(content), err)
			}
			wantLeftAlone(t, dir, open)
			if state == base.DownloadStatusWait {
				return // the other one may still be fetching
			}
			for path := range contents(t, temp) {
				if name := filepath.Base(path); strings.HasPrefix(name, "gopeed-prefetch-") {
					t.Errorf("left behind: %s", name)
				}
			}
		})
	}
}

// heldStream is a video stream of six parts. Only the first two are sent before the gate opens.
func heldStream(t *testing.T) (url string, broken *atomic.Bool, open func()) {
	t.Helper()
	gate := make(chan struct{})
	open = sync.OnceFunc(func() { close(gate) })
	broken = &atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/film.m3u8" {
			var list strings.Builder
			list.WriteString("#EXTM3U\n")
			for i := range 6 {
				fmt.Fprintf(&list, "#EXTINF:4,\n%d.ts\n", i)
			}
			list.WriteString("#EXT-X-ENDLIST\n")
			w.Write([]byte(list.String()))
			return
		}
		if r.URL.Path != "/0.ts" && r.URL.Path != "/1.ts" {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			if broken.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		w.Write([]byte("part " + r.URL.Path))
	}))
	t.Cleanup(func() {
		open()
		server.CloseClientConnections()
		server.Close()
	})
	return server.URL + "/film.m3u8", broken, open
}

// The parts of a video stream are what was downloaded of it. Gopeed's own window deletes them.
func TestDoorKeepsThePartsOfAVideoStream(t *testing.T) {
	for _, how := range []string{"running", "paused", "failed", "after a restart", "with its files"} {
		t.Run(how, func(t *testing.T) {
			fakeBin(t)
			url, broken, open := heldStream(t)
			storageDir, dir := t.TempDir(), t.TempDir()
			start := func() *Downloader {
				t.Helper()
				d := NewDownloader(&DownloaderConfig{Storage: NewBoltStorage(storageDir), StorageDir: storageDir, TempDir: t.TempDir()})
				if err := d.Setup(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { d.Close() })
				return d
			}
			d := start()
			cfg, err := d.GetConfig()
			if err != nil {
				t.Fatal(err)
			}
			cfg.ProtocolConfig["hls"] = map[string]any{"segmentConnections": 1, "maxRetries": 0, "prefetchContentLength": false}
			if err := d.PutConfig(cfg); err != nil {
				t.Fatal(err)
			}
			id, err := d.CreateDirect(&base.Request{URL: url}, &base.Options{Path: dir, Name: "film.ts"})
			if err != nil {
				t.Fatal(err)
			}
			var folder string
			for begun := time.Now(); folder == ""; time.Sleep(20 * time.Millisecond) {
				if found, _ := filepath.Glob(filepath.Join(dir, ".gopeed-hls-*", "seg-1")); len(found) == 1 {
					folder = filepath.Base(filepath.Dir(found[0]))
				}
				if time.Since(begun) > 20*time.Second {
					t.Fatal("no part was downloaded")
				}
			}
			switch how {
			case "paused", "after a restart":
				if err := d.Pause(&TaskFilter{IDs: []string{id}}); err != nil {
					t.Fatal(err)
				}
			case "failed":
				broken.Store(true)
				open()
				waitForStatus(t, d, id, base.DownloadStatusError)
			}
			if how == "after a restart" {
				if err := d.Close(); err != nil {
					t.Fatal(err)
				}
				d = start()
			}
			if how == "with its files" { // as before
				if removed, err := d.RemoveWithFiles(id, false); err != nil || *removed != (Removed{}) {
					t.Fatalf("%+v, %v", removed, err)
				}
				wantForgotten(t, d, id)
				wantTree(t, dir)
				return
			}

			if err := d.RemoveKeepingFiles(id); err != nil {
				t.Fatal(err)
			}
			wantForgotten(t, d, id)
			wantTree(t, dir, folder+"/", folder+"/seg-0", folder+"/seg-1")
			for i := range 2 {
				data, err := os.ReadFile(filepath.Join(dir, folder, fmt.Sprint("seg-", i)))
				if want := fmt.Sprintf("part /%d.ts", i); err != nil || string(data) != want {
					t.Fatalf("part %d holds %q, %v", i, data, err)
				}
			}
			wantLeftAlone(t, dir, open)
		})
	}
}

func TestDoorKeepsAllFilesOfATorrent(t *testing.T) {
	bin := fakeBin(t)
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	names := []string{"Pack/a.mkv", "Pack/b.mkv.part", "Pack/sub/c.srt.part", "Pack/skipped.iso.part", "Pack/mine.txt"}
	writeFiles(t, dir, names...)
	task := torrentTask(d, "bt", dir, "Pack", []int{0, 1, 2}, "a.mkv", "b.mkv", "sub/c.srt", "skipped.iso")
	if err := d.RemoveKeepingFiles("bt"); !errors.Is(err, ErrWrongState) {
		t.Fatalf("a finished one: %v", err)
	}
	changeTask(task, func() { task.Status = base.DownloadStatusPause })
	if err := d.RemoveKeepingFiles("bt"); err != nil {
		t.Fatal(err)
	}
	wantForgotten(t, d, "bt")
	wantTree(t, dir, append(names, "Pack/", "Pack/sub/")...)
	wantTree(t, bin)
	for path, data := range contents(t, dir) {
		name, _ := filepath.Rel(dir, path)
		if string(data) != "content of "+filepath.ToSlash(name) {
			t.Errorf("%s holds %q", name, data)
		}
	}
	if err := d.RemoveKeepingFiles("bt"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("a second time: %v", err)
	}
}

// One phone keeps the file, the other deletes it: one of them gets the download, and with it the say.
func TestDoorKeptAndDeletedAtOnce(t *testing.T) {
	fakeBin(t)
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	for i := range 30 {
		name := fmt.Sprintf("%d.bin", i)
		writeFiles(t, dir, name)
		task := newUnpackTestTask(name, dir, "", nil, name)
		task.Status = base.DownloadStatusPause
		addToList(d, task)
		kept, deleted := make(chan error, 1), make(chan error, 1)
		go func() { kept <- d.RemoveKeepingFiles(name) }()
		go func() {
			_, err := d.RemoveWithFiles(name, false)
			deleted <- err
		}()
		keepErr, deleteErr := <-kept, <-deleted
		if (keepErr == nil) == (deleteErr == nil) || !errors.Is(errors.Join(keepErr, deleteErr), ErrTaskNotFound) {
			t.Fatalf("%v and %v", keepErr, deleteErr)
		}
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != (keepErr == nil) {
			t.Fatalf("kept: %v, the file: %v", keepErr, err)
		}
	}
}
