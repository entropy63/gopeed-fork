package download

// Added in this fork of Gopeed (25 December 2026).

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// completeTorrent writes a small file and its torrent into dir, so that downloading the
// torrent there finishes at once and it can seed.
func completeTorrent(t *testing.T, dir string) string {
	t.Helper()
	data := filepath.Join(dir, "seed-me.bin")
	if err := os.WriteFile(data, bytes.Repeat([]byte("gopeed"), 20000), 0o644); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: 32 * 1024}
	if err := info.BuildFromFilePath(data); err != nil {
		t.Fatal(err)
	}
	raw, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "seed-me.torrent")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := (&metainfo.MetaInfo{InfoBytes: raw}).Write(file); err != nil {
		t.Fatal(err)
	}
	return path
}

func openSeedDownloader(t *testing.T, storageDir string) *Downloader {
	t.Helper()
	d := NewDownloader(&DownloaderConfig{Storage: NewBoltStorage(storageDir), StorageDir: storageDir})
	if err := d.Setup(); err != nil {
		t.Fatal(err)
	}
	return d
}

// setTorrentSettings saves bt settings the way the settings page does.
func setTorrentSettings(t *testing.T, d *Downloader, seedOff bool) {
	t.Helper()
	cfg, err := d.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProtocolConfig["bt"] = map[string]any{
		"seedKeep": true, "seedOff": seedOff,
		"disableDht": true, "disablePex": true, "autoUpdateTrackers": false,
	}
	if err := d.PutConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func finishSeedTorrent(t *testing.T, d *Downloader) *Task {
	t.Helper()
	dir := t.TempDir()
	id, err := d.CreateDirect(&base.Request{URL: completeTorrent(t, dir)}, &base.Options{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	task := d.GetTask(id)
	waitFor(t, "the torrent to finish", func() bool { return d.taskStatus(task) == base.DownloadStatusDone })
	return task
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 1000; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// stillSeeding says whether the torrent is still in the client, seeding.
func stillSeeding(task *Task) bool {
	// Longer than the one second in which a torrent would act on its own limits.
	time.Sleep(1500 * time.Millisecond)
	return task.isUploading()
}

func TestSeedingOffStopsAFinishedTorrent(t *testing.T) {
	d := openSeedDownloader(t, t.TempDir())
	defer func() { _ = d.Clear() }()
	setTorrentSettings(t, d, true)
	task := finishSeedTorrent(t, d)
	waitFor(t, "seeding to stop", func() bool { return !task.isUploading() })
}

func TestSeedingOffStopsTorrentsThatAreSeeding(t *testing.T) {
	d := openSeedDownloader(t, t.TempDir())
	defer func() { _ = d.Clear() }()
	setTorrentSettings(t, d, false)
	task := finishSeedTorrent(t, d)
	if !stillSeeding(task) {
		t.Fatal("the torrent should seed while the switch is off")
	}
	setTorrentSettings(t, d, true)
	waitFor(t, "seeding to stop", func() bool { return !task.isUploading() })
}

func TestSeedingOffAfterRestart(t *testing.T) {
	storageDir := t.TempDir()
	d := openSeedDownloader(t, storageDir)
	setTorrentSettings(t, d, false)
	task := finishSeedTorrent(t, d)
	if !stillSeeding(task) {
		t.Fatal("the torrent should seed while the switch is off")
	}
	// Switch it on without stopping the torrent first, so that only the restart can.
	d.cfg.ProtocolConfig["bt"] = map[string]any{"seedOff": true, "seedKeep": true, "disableDht": true, "autoUpdateTrackers": false}
	if err := d.storage.Put(bucketConfig, "config", d.cfg.DownloaderStoreConfig); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d = openSeedDownloader(t, storageDir)
	defer func() { _ = d.Clear() }()
	restored := d.GetTask(task.ID)
	if restored == nil {
		t.Fatal("task was lost")
	}
	waitFor(t, "the restored task not to seed", func() bool { return !restored.isUploading() })
	restored.lock.Lock()
	defer restored.lock.Unlock()
	if restored.fetcher != nil {
		t.Fatal("the torrent was started again")
	}
}
