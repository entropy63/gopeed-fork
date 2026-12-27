package bt

// Added in this fork of Gopeed (27 December 2026).

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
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
	files := storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: dir, DisableMmap: true})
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
