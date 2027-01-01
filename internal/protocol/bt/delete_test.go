package bt_test

// Added in this fork of Gopeed (27 December 2026).

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/internal/protocol/bt"
	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/download"
)

// "Delete with files" while a peer is downloading from the torrent. Windows does not delete a file
// that is still open for a peer; the task then came back with a part of its files gone.
func TestBTDeleteWithFilesWhileUploading(t *testing.T) {
	fixture := bt.NewBTFixture(t, map[string][]byte{
		"a.bin": bt.BTPayload(20*1024, "a"), "b.bin": bt.BTPayload(32<<20, "b"),
	}, 0)
	dir := t.TempDir()
	for name, data := range fixture.Files {
		name = filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	storageDir := t.TempDir()
	d := download.NewDownloader(&download.DownloaderConfig{Storage: download.NewBoltStorage(storageDir), StorageDir: storageDir})
	if err := d.Setup(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Clear() }()
	cfg, err := d.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProtocolConfig["bt"] = map[string]any{
		"seedKeep": true, "disableDht": true, "disablePex": true, "autoUpdateTrackers": false,
	}
	if err := d.PutConfig(cfg); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 1)
	d.Listener(func(event *download.Event) {
		if event.Key == download.EventKeyDone {
			select {
			case done <- struct{}{}:
			default:
			}
		}
	})
	id, err := d.CreateDirect(&base.Request{URL: fixture.TorrentFile}, &base.Options{Path: dir, SelectFiles: []int{1}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the torrent did not finish")
	}

	peer, _ := bt.BTPeer(t, fixture.MetaInfo, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: bt.ClientPort()})
	bt.BTEventually(t, "the upload to begin", func() bool { return peer.BytesCompleted() > 1<<20 })
	if err := d.Delete(&download.TaskFilter{IDs: []string{id}}, true); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d KB were not uploaded yet", peer.BytesMissing()>>10)
	if d.GetTask(id) != nil {
		t.Fatal("the task is still in the list")
	}
	if _, err := os.Stat(filepath.Join(dir, "bundle")); !os.IsNotExist(err) {
		t.Fatalf("files are left: %v", err)
	}
}

// A torrent that is still downloading goes off the list: its files stay as they are, nobody has them
// open any more, and nothing is written to them afterwards.
func TestDoorATorrentLeavesItsUnfinishedFiles(t *testing.T) {
	fixture := bt.NewBTFixture(t, map[string][]byte{
		"a.bin": bt.BTPayload(20*1024, "a"), "b.bin": bt.BTPayload(4<<20, "b"), "sub/c.bin": bt.BTPayload(4<<20, "c"),
	}, 512<<10)
	dir, storageDir := t.TempDir(), t.TempDir()
	d := download.NewDownloader(&download.DownloaderConfig{Storage: download.NewBoltStorage(storageDir), StorageDir: storageDir})
	if err := d.Setup(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Clear() }()
	cfg, err := d.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProtocolConfig["bt"] = map[string]any{"disableDht": true, "disablePex": true, "autoUpdateTrackers": false}
	if err := d.PutConfig(cfg); err != nil {
		t.Fatal(err)
	}
	id, err := d.CreateDirect(&base.Request{URL: fixture.TorrentFile}, &base.Options{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	var done int64
	bt.BTEventually(t, "a part of the files", func() bool {
		view, _ := d.View(id)
		done = view.Done
		return done >= 256<<10
	})
	if err := d.RemoveKeepingFiles(id); err != nil {
		t.Fatal(err)
	}
	if d.GetTask(id) != nil {
		t.Fatal("the task is still in the list")
	}

	read := func() map[string][]byte {
		t.Helper()
		files := map[string][]byte{}
		for name := range fixture.Files {
			for _, name := range []string{name, name + ".part"} {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err == nil {
					files[name] = data
				} else if !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
		}
		return files
	}
	before := read()
	var right int64
	for name, data := range before {
		want := fixture.Files[strings.TrimSuffix(name, ".part")]
		if len(data) > len(want) {
			t.Fatalf("%s has %d bytes of %d", name, len(data), len(want))
		}
		for i := range data {
			if data[i] == want[i] {
				right++
			}
		}
		t.Logf("%s: %d bytes of %d", name, len(data), len(want))
		path := filepath.Join(dir, name)
		if err := os.Rename(path, path+".moved"); err != nil { // Windows refuses this while it is open
			t.Fatalf("still in use: %v", err)
		}
		if err := os.Rename(path+".moved", path); err != nil {
			t.Fatal(err)
		}
	}
	if right < done {
		t.Fatalf("%d bytes are right, %d were downloaded", right, done)
	}
	time.Sleep(time.Second)
	after := read()
	if len(after) != len(before) {
		t.Fatalf("%d files became %d", len(before), len(after))
	}
	for name, data := range before {
		if !bytes.Equal(after[name], data) {
			t.Fatalf("%s was written to", name)
		}
	}
}
