package bt

// Added in this fork of Gopeed (27 December 2026).

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"github.com/rs/zerolog"
)

// btKeepSeeding must be called before the torrent is resolved, which reads the settings again.
func btKeepSeeding(f *btDownloadHarness) {
	read := f.ctl.GetConfig
	f.ctl.GetConfig = func(v any) {
		read(v)
		if c, ok := v.(**config); ok && *c != nil {
			(*c).SeedKeep = true
		}
	}
}

func btPeerConfig(t *testing.T, files storage.ClientImplCloser) *torrent.ClientConfig {
	t.Helper()
	c := torrent.TestingConfig(t)
	c.DefaultStorage = files
	c.DisableUTP = true
	c.DisableIPv6 = true
	c.DisableWebtorrent = true
	c.KeepAliveTimeout = time.Minute
	c.MaxAllocPeerRequestDataPerConn = 1 << 20
	return c
}

// btPeer is another client that downloads all it can get from the one at addr, into dir.
func btPeer(t *testing.T, mi *metainfo.MetaInfo, addr torrent.PeerRemoteAddr) (download *torrent.Torrent, dir string) {
	t.Helper()
	dir = t.TempDir()
	files := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: dir,
		DisableMmap:   true,
		// A test can end while this client is still marking a piece complete.
		PieceCompletion: lastingCompletion{storage.NewMapPieceCompletion()},
	})
	t.Cleanup(func() { files.Close() })
	peer, err := torrent.NewClient(btPeerConfig(t, files))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	download, _, err = peer.AddTorrentSpec(torrent.TorrentSpecFromMetaInfo(mi))
	if err != nil {
		t.Fatal(err)
	}
	download.AddPeers([]torrent.PeerInfo{{Addr: addr}})
	download.DownloadAll()
	return download, dir
}

func btEventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// btAssertFolder compares the names of all files below the torrent's folder.
func btAssertFolder(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "bundle"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("files in the folder: %v, want %v", got, want)
	}
}

func btFinishSelected(t *testing.T, fixture *btFixture, selected int) (*btDownloadHarness, string) {
	t.Helper()
	f := btDownloadFetcher(t, nil)
	btKeepSeeding(f)
	btResolve(t, f, fixture.Magnet)
	dir := t.TempDir()
	f.Meta().Opts = &base.Options{Path: dir}
	if err := f.Patch(nil, &base.Options{SelectFiles: []int{selected}}); err != nil {
		t.Fatal(err)
	}
	btStart(t, f)
	btAwaitDone(t, f)
	return f, dir
}

func TestBTPeerAsksForSharedPiece(t *testing.T) {
	// Piece 1 holds the end of a.bin and the beginning of b.bin.
	fixture := newBTFixture(t, map[string][]byte{
		"a.bin": btPayload(20*1024, "a"), "b.bin": btPayload(48*1024, "b"),
	}, 0)
	f, dir := btFinishSelected(t, fixture, 1)
	btAssertFolder(t, dir, "a.bin.part", "b.bin")

	peer, _ := btPeer(t, fixture.MetaInfo, client.ListenAddrs()[0])
	btEventually(t, "the peer to get the shared piece", func() bool { return peer.Piece(1).State().Complete })
	btAssertFolder(t, dir, "a.bin.part", "b.bin")

	// Even without the other file's part, the finished file keeps its name.
	if err := f.storage.alone(func() error { return os.Remove(filepath.Join(dir, "bundle", "a.bin.part")) }); err != nil {
		t.Fatal(err)
	}
	btPeer(t, fixture.MetaInfo, client.ListenAddrs()[0])
	btEventually(t, "a peer to ask for the lost piece", func() bool { return !f.torrent.Piece(1).State().Complete })
	btAssertFolder(t, dir, "b.bin")
	if !f.isDone() || f.Progress().TotalDownloaded() != 48*1024 {
		t.Fatalf("the download is no longer finished: %v", f.Progress())
	}

	// Choosing the other file as well downloads what is missing, without a second b.bin.
	if err := f.Patch(nil, &base.Options{SelectFiles: []int{0, 1}}); err != nil {
		t.Fatal(err)
	}
	if f.isDone() {
		t.Fatal("finished without the newly chosen file")
	}
	f.torrent.AddPeers([]torrent.PeerInfo{{Addr: fixture.Seeder.ListenAddrs()[0]}})
	btEventually(t, "the newly chosen file", f.isDone)
	btAssertFolder(t, dir, "a.bin", "b.bin")
	fixture.AssertFiles(t, dir)
}

func TestBTRestartWithSeeding(t *testing.T) {
	// Piece 0 holds all of a.bin and the beginning of b.bin, piece 3 the end of b.bin and the
	// beginning of z.bin.
	files := map[string][]byte{
		"a.bin": btPayload(4*1024, "a"), "b.bin": btPayload(48*1024, "b"),
		"empty.txt": {}, "z.bin": btPayload(40*1024, "z"),
	}
	for _, mode := range []string{"program closed", "parts lost", "files of the user"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newBTFixture(t, files, 0)
			f, dir := btFinishSelected(t, fixture, 1)
			btAssertFolder(t, dir, "a.bin.part", "b.bin", "z.bin.part")
			checkpoint := btStore(t, f)
			want, after := []string{"b.bin"}, []string{"b.bin"}
			if mode == "program closed" {
				// The program closes the client and not each torrent, so the parts are still there.
				if err := closeClient(); err != nil {
					t.Fatal(err)
				}
				want = []string{"a.bin.part", "b.bin", "z.bin.part"}
				btAssertFolder(t, dir, want...)
			} else {
				btCloseForRestart(t, f)
				btAssertFolder(t, dir, "b.bin")
			}
			if mode == "files of the user" {
				want = []string{"a.bin", "b.bin", "z.bin"}
				after = want
				for name, data := range map[string][]byte{"a.bin": files["a.bin"], "z.bin": []byte("something else")} {
					if err := os.WriteFile(filepath.Join(dir, "bundle", name), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}

			restored := btRestore(t, checkpoint)
			btKeepSeeding(restored)
			if err := restored.Upload(); err != nil {
				t.Fatal(err)
			}
			check := func() {
				t.Helper()
				btAssertFolder(t, dir, want...)
				if !restored.isDone() || restored.Progress().TotalDownloaded() != 48*1024 {
					t.Fatalf("the download is no longer finished: %v", restored.Progress())
				}
				if complete := restored.torrent.Piece(3).State().Complete; complete != (mode == "program closed") {
					t.Fatalf("the shared piece can be uploaded: %v", complete)
				}
			}
			check()
			peer, _ := btPeer(t, fixture.MetaInfo, client.ListenAddrs()[0])
			btEventually(t, "the peer to get the pieces of the finished file", func() bool {
				return peer.Piece(1).State().Complete && peer.Piece(2).State().Complete
			})
			check()
			if err := restored.Close(); err != nil {
				t.Fatal(err)
			}
			btAssertFolder(t, dir, after...)
			fixture.AssertFiles(t, dir, filepath.Join("bundle", "b.bin"))
			if mode == "files of the user" {
				data, err := os.ReadFile(filepath.Join(dir, "bundle", "z.bin"))
				if err != nil || string(data) != "something else" {
					t.Fatalf("the user's file changed: %q, %v", data, err)
				}
			}
		})
	}
}

// The seed limit can be reached before the download ends. The torrent then closes at once, and the
// part of the unselected file has to go all the same.
func TestBTSeedLimitReachedWhenTheDownloadEnds(t *testing.T) {
	fixture := newBTFixture(t, map[string][]byte{
		"a.bin": btPayload(20*1024, "a"), "b.bin": btPayload(48*1024, "b"),
	}, 0)
	f := btDownloadFetcher(t, nil)
	btResolve(t, f, fixture.Magnet)
	dir := t.TempDir()
	f.Meta().Opts = &base.Options{Path: dir}
	if err := f.Patch(nil, &base.Options{SelectFiles: []int{1}}); err != nil {
		t.Fatal(err)
	}
	f.data.SeedBytes = 1 << 20 // many times the size of b.bin
	btStart(t, f)
	// Nobody calls Wait here: it would hide the mistake whenever it is the first to see the end.
	closed := make(chan error, 1)
	go func() { closed <- f.WaitUpload() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the torrent goes on beyond its seed limit")
	}
	btAssertFolder(t, dir, "b.bin")
	fixture.AssertFiles(t, dir, filepath.Join("bundle", "b.bin"))
}

// Another choice for a finished torrent downloads again, without anybody calling Wait. It has to
// count as finished afterwards, and to leave alone what was downloaded before.
func TestBTAnotherChoiceIsFinishedOnce(t *testing.T) {
	for name, choice := range map[string][]int{"one more": {1, 2}, "another one": {2}} {
		t.Run(name, func(t *testing.T) {
			// b.bin shares a piece with both neighbours, c.bin with b.bin and d.bin.
			fixture := newBTFixture(t, map[string][]byte{
				"a.bin": btPayload(20*1024, "a"), "b.bin": btPayload(48*1024, "b"),
				"c.bin": btPayload(40*1024, "c"), "d.bin": btPayload(20*1024, "d"),
			}, 0)
			f, dir := btFinishSelected(t, fixture, 1)
			btAssertFolder(t, dir, "a.bin.part", "b.bin", "c.bin.part")
			if err := f.Patch(nil, &base.Options{SelectFiles: choice}); err != nil {
				t.Fatal(err)
			}
			finished := func() bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.finished && !f.data.Reselected
			}
			if finished() {
				t.Fatal("finished without the newly chosen file")
			}
			f.torrent.AddPeers([]torrent.PeerInfo{{Addr: fixture.Seeder.ListenAddrs()[0]}})
			btEventually(t, "the newly chosen file to be finished", finished)

			// After a restart it only uploads.
			checkpoint := btStore(t, f)
			btCloseForRestart(t, f)
			btAssertFolder(t, dir, "b.bin", "c.bin")
			restored := btRestore(t, checkpoint)
			btKeepSeeding(restored)
			if err := restored.Upload(); err != nil {
				t.Fatal(err)
			}
			if !restored.isDone() {
				t.Fatal("no longer finished after a restart")
			}
			if err := restored.Close(); err != nil {
				t.Fatal(err)
			}
			btAssertFolder(t, dir, "b.bin", "c.bin")
			fixture.AssertFiles(t, dir, filepath.Join("bundle", "b.bin"), filepath.Join("bundle", "c.bin"))
		})
	}
}

// Nothing downloads a finished file again, so the log has to tell when it is gone or damaged.
func TestBTLogsChangedFilesOfAFinishedTorrent(t *testing.T) {
	for name, test := range map[string]struct {
		change func(name string) error
		lines  int
	}{
		"as it was": {func(string) error { return nil }, 0},
		"gone":      {os.Remove, 1},
		"cut off": {func(name string) error {
			// The library leaves a finished file write-protected.
			if err := os.Chmod(name, 0644); err != nil {
				return err
			}
			return os.Truncate(name, 1000)
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newBTFixture(t, map[string][]byte{
				"a.bin": btPayload(20*1024, "a"), "b.bin": btPayload(48*1024, "b"),
			}, 0)
			f, dir := btFinishSelected(t, fixture, 1)
			checkpoint := btStore(t, f)
			btCloseForRestart(t, f)
			if err := test.change(filepath.Join(dir, "bundle", "b.bin")); err != nil {
				t.Fatal(err)
			}
			restored := btRestore(t, checkpoint)
			btKeepSeeding(restored)
			var written bytes.Buffer
			logger := zerolog.New(&written)
			restored.ctl.Logger = &logger
			if err := restored.Upload(); err != nil {
				t.Fatal(err)
			}
			// Nothing writes to the log any more after this.
			if err := restored.Close(); err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(written.String(), "1 of 1 files of a finished torrent"); got != test.lines {
				t.Fatalf("%d lines, want %d: %s", got, test.lines, written.String())
			}
		})
	}
}

// Four other torrents are checking large pieces. A torrent with nothing on the disk has nothing to
// check and must not wait for them.
func TestBTOnlyExistingFilesWaitForAPlaceToCheck(t *testing.T) {
	for _, exists := range []bool{false, true} {
		name := "new"
		if exists {
			name = "existing"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newBTFixture(t, map[string][]byte{"": btPayload(64*1024, "queue")}, 0)
			dir := t.TempDir()
			if exists {
				if err := os.WriteFile(filepath.Join(dir, "payload.bin"), fixture.Files["payload.bin"], 0600); err != nil {
					t.Fatal(err)
				}
			}
			for range cap(pieceChecks) {
				pieceChecks <- struct{}{}
			}
			free := sync.OnceFunc(func() {
				for range cap(pieceChecks) {
					<-pieceChecks
				}
			})
			t.Cleanup(free)
			f := btDownloadFetcher(t, nil)
			btResolve(t, f, fixture.Magnet)
			f.Meta().Opts = &base.Options{Path: dir}
			started := make(chan error, 1)
			go func() { started <- f.Start() }()
			if exists {
				select {
				case err := <-started:
					t.Fatalf("checked beside four others: %v", err)
				case <-time.After(300 * time.Millisecond):
				}
				free()
			}
			select {
			case err := <-started:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the torrent did not start")
			}
		})
	}
}
