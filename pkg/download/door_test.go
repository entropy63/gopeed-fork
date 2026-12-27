package download

// Added in this fork of Gopeed (27 December 2026).

import (
	"errors"
	"testing"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/util"
)

// A download that is moved up from the queue must not stay in it: it would start once more
// after a later pause.
func TestDoorGoOnTakesItOutOfTheQueue(t *testing.T) {
	d := NewDownloader(&DownloaderConfig{
		StorageDir: t.TempDir(), TempDir: t.TempDir(),
		FetchManagers: []fetcher.FetcherManager{&generationTestManager{holdOpen: true}},
	})
	if err := d.Setup(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	cfg, err := d.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxRunning = 1
	if err := d.PutConfig(cfg); err != nil {
		t.Fatal(err)
	}
	add := func(url string) string {
		t.Helper()
		id, err := d.CreateDirect(&base.Request{URL: url}, &base.Options{Path: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := add("generation://first")
	waitForStatus(t, d, first, base.DownloadStatusRunning)
	second := add("generation://second")
	waitForStatus(t, d, second, base.DownloadStatusWait)

	if err := d.GoOn(second); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, d, second, base.DownloadStatusRunning)
	waitForStatus(t, d, first, base.DownloadStatusWait)
	d.lock.Lock()
	defer d.lock.Unlock()
	if len(d.waitTasks) != 1 || d.waitTasks[0].ID != first {
		t.Fatalf("%d in the queue", len(d.waitTasks))
	}
}

func TestDoorStopUploading(t *testing.T) {
	d := newUnpackTestDownloader(t)
	task := torrentTask(d, "bt", t.TempDir(), "Pack", nil, "a.mkv")
	task.Uploading = true
	task.Progress.UploadSpeed = 5
	if view, _ := d.View("bt"); !view.Uploading || view.UpSpeed != 5 || !view.Torrent {
		t.Fatalf("%+v", view)
	}
	if err := d.StopUploading("bt"); err != nil {
		t.Fatal(err)
	}
	if view, _ := d.View("bt"); view.Uploading || view.UpSpeed != 0 || view.Status != base.DownloadStatusDone {
		t.Fatalf("%+v", view)
	}
	if err := d.StopUploading("nope"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatal(err)
	}
}

// Gopeed's window does not know the switch, so saving its settings must not turn it on again.
func TestDoorSwitchIsKept(t *testing.T) {
	d := newUnpackTestDownloader(t)
	if !d.DoorOn() {
		t.Fatal("off although nobody switched it off")
	}
	calls := 0
	d.OnDoorChange(func() { calls++ })
	for _, value := range []*bool{util.Ptr(false), nil} {
		cfg, err := d.GetConfig()
		if err != nil {
			t.Fatal(err)
		}
		cfg.TetherDoor = value
		if err := d.PutConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if d.DoorOn() {
			t.Fatal("on")
		}
	}
	if calls != 2 {
		t.Fatalf("told %d times", calls)
	}
}
