package bt

// Added in this fork of Gopeed (27 December 2026).

import (
	"bytes"
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// slowReader takes a piece from storage and holds on to it, so the file stays open.
type slowReader struct {
	begun   chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *slowReader) Write(p []byte) (int, error) {
	r.once.Do(func() { close(r.begun) })
	<-r.release
	return len(p), nil
}

// btPartFile describes a torrent of one file, with pieces of 16 KB, and puts it in dir as ".part".
func btPartFile(t *testing.T, dir string, payload []byte) (*metainfo.Info, [][]byte) {
	t.Helper()
	const pieceLength = 16 * 1024
	info := metainfo.Info{Name: "payload.bin", Length: int64(len(payload)), PieceLength: pieceLength}
	hashes := make([][]byte, len(payload)/pieceLength)
	for i := range hashes {
		sum := sha1.Sum(payload[i*pieceLength : (i+1)*pieceLength])
		hashes[i] = sum[:]
		info.Pieces = append(info.Pieces, sum[:]...)
	}
	if err := os.WriteFile(filepath.Join(dir, "payload.bin.part"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	return &info, hashes
}

// btFileStorage opens the torrent of btPartFile. completion is nil in the program.
func btFileStorage(t *testing.T, dir string, payload []byte, completion storage.PieceCompletion) (store *deferredFileStorage, piece func(i int) storage.PieceImpl) {
	t.Helper()
	info, hashes := btPartFile(t, dir, payload)
	store = &deferredFileStorage{}
	opened, err := store.OpenTorrent(context.Background(), info, metainfo.Hash{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := store.bind(storage.NewFileClientOpts{ClientBaseDir: dir, PieceCompletion: completion}); err != nil {
		t.Fatal(err)
	}
	return store, func(i int) storage.PieceImpl {
		return opened.PieceWithHash(info.Piece(i), g.Some(hashes[i]))
	}
}

// Windows does not rename an open file. A download that is being uploaded while its last piece
// arrives must still get its real name, and a damaged file must get its ".part" name back.
func TestBTFileIsRenamedWhileItIsRead(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "payload.bin")
	_, piece := btFileStorage(t, dir, btPayload(32*1024, "rename"), nil)
	whileReading := func(change func() error) {
		t.Helper()
		reader := &slowReader{begun: make(chan struct{}), release: make(chan struct{})}
		read := make(chan error, 1)
		go func() {
			_, err := piece(0).(io.WriterTo).WriteTo(reader)
			read <- err
		}()
		select {
		case <-reader.begun:
		case <-time.After(10 * time.Second):
			t.Fatal("reading did not begin")
		}
		changed := make(chan error, 1)
		go func() { changed <- change() }()
		time.Sleep(200 * time.Millisecond)
		close(reader.release)
		for _, done := range []chan error{read, changed} {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("reading or renaming did not end")
			}
		}
	}
	mustExist := func(there, gone string) {
		t.Helper()
		if _, err := os.Stat(there); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s is still there: %v", filepath.Base(gone), err)
		}
	}

	if err := piece(0).MarkComplete(); err != nil {
		t.Fatal(err)
	}
	mustExist(name+".part", name)
	whileReading(piece(1).MarkComplete)
	mustExist(name, name+".part")
	whileReading(piece(1).MarkNotComplete)
	mustExist(name+".part", name)
}

// Whoever closes a torrent may delete its files right after that.
func TestBTCloseWaitsUntilFilesAreRead(t *testing.T) {
	dir := t.TempDir()
	store, piece := btFileStorage(t, dir, btPayload(32*1024, "close"), nil)
	reader := &slowReader{begun: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(reader.release) })
	defer release()
	reading := piece(0)
	read := make(chan error, 1)
	go func() {
		_, err := reading.(io.WriterTo).WriteTo(reader)
		read <- err
	}()
	select {
	case <-reader.begun:
	case <-time.After(10 * time.Second):
		t.Fatal("reading did not begin")
	}
	closed := make(chan error, 1)
	go func() { closed <- store.Close() }()
	select {
	case <-closed:
		t.Fatal("closed while a file was still being read")
	case <-time.After(200 * time.Millisecond):
	}
	release()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("closing did not end")
	}
	if err := os.Remove(filepath.Join(dir, "payload.bin.part")); err != nil {
		t.Fatal(err)
	}
	if err := <-read; err != nil {
		t.Fatal(err)
	}
	if _, err := reading.ReadAt(make([]byte, 1), 0); err == nil {
		t.Fatal("a closed torrent can still be read")
	}
}

// heldCompletion stops right after noting that piece 1 is complete, until it is released. Asked for
// a whole file it answers like the library's own memory, which is inside.
type heldCompletion struct {
	storage.PieceCompletion
	noted   chan struct{}
	release chan struct{}
}

func newHeldCompletion() *heldCompletion {
	return &heldCompletion{storage.NewMapPieceCompletion(), make(chan struct{}), make(chan struct{})}
}

func (c *heldCompletion) Set(piece metainfo.PieceKey, complete g.Option[bool]) error {
	err := c.PieceCompletion.Set(piece, complete)
	if piece.Index == 1 && complete.Ok && complete.Value {
		close(c.noted)
		<-c.release
	}
	return err
}

func (c *heldCompletion) GetRange(hash metainfo.Hash, begin, end int) iter.Seq[storage.Completion] {
	return c.PieceCompletion.(storage.PieceCompletionGetRanger).GetRange(hash, begin, end)
}

// The library does not wait for a piece that is being marked complete when a torrent closes, and
// its own memory of the pieces is empty then: it panics, which ended the whole program.
func TestBTClosingWhileAPieceIsMarkedComplete(t *testing.T) {
	payload := btPayload(32*1024, "mark")
	// Returns what MarkComplete of the last piece broke with, if it did.
	markWhileClosing := func(t *testing.T, held *heldCompletion, last storage.PieceImpl, closeStorage func() error) (broke any) {
		t.Helper()
		marked := make(chan any, 1)
		go func() {
			defer func() { marked <- recover() }()
			// It may fail: a closed torrent gives no file its final name.
			_ = last.MarkComplete()
		}()
		select {
		case <-held.noted:
		case broke = <-marked:
			t.Fatalf("not marked complete: %v", broke)
		case <-time.After(10 * time.Second):
			t.Fatal("marking did not begin")
		}
		if err := closeStorage(); err != nil {
			t.Fatal(err)
		}
		close(held.release)
		select {
		case broke = <-marked:
		case <-time.After(10 * time.Second):
			t.Fatal("marking did not end")
		}
		return broke
	}

	// This is what lastingCompletion is for. If the library no longer breaks here, it can go.
	t.Run("the library alone", func(t *testing.T) {
		dir := t.TempDir()
		info, _ := btPartFile(t, dir, payload)
		held := newHeldCompletion()
		files := storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: dir, DisableMmap: true, PieceCompletion: held})
		opened, err := files.OpenTorrent(context.Background(), info, metainfo.Hash{1})
		if err != nil {
			t.Fatal(err)
		}
		if err := opened.Piece(info.Piece(0)).MarkComplete(); err != nil {
			t.Fatal(err)
		}
		broke := markWhileClosing(t, held, opened.Piece(info.Piece(1)), func() error {
			if err := opened.Close(); err != nil {
				return err
			}
			return files.Close()
		})
		if broke == nil {
			t.Fatal("the library does not break any more")
		}
		t.Logf("the library breaks with: %v", broke)
	})

	t.Run("this program", func(t *testing.T) {
		dir := t.TempDir()
		held := newHeldCompletion()
		store, piece := btFileStorage(t, dir, payload, held)
		if err := piece(0).MarkComplete(); err != nil {
			t.Fatal(err)
		}
		if broke := markWhileClosing(t, held, piece(1), store.Close); broke != nil {
			t.Fatalf("closing a torrent breaks the library: %v", broke)
		}
		name := filepath.Join(dir, "payload.bin")
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("a closed torrent has renamed its file: %v", err)
		}
		// Nothing is lost: the check at the next start gives the file its name.
		_, piece = btFileStorage(t, dir, payload, nil)
		for i := range 2 {
			if err := piece(i).MarkComplete(); err != nil {
				t.Fatal(err)
			}
		}
		if data, err := os.ReadFile(name); err != nil || !bytes.Equal(data, payload) {
			t.Fatalf("the file is not whole after the next start: %d bytes, %v", len(data), err)
		}
	})
}

// The same without holding anything, 200 times at another moment each.
func TestBTClosingAtAnyMomentOfMarking(t *testing.T) {
	const pieces = 8
	payload := btPayload(pieces*16*1024, "moment")
	parent := t.TempDir()
	for round := range 200 {
		dir := filepath.Join(parent, strconv.Itoa(round))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		store, piece := btFileStorage(t, dir, payload, nil)
		// The library checks two pieces of a torrent at a time.
		var begun atomic.Int32
		var marking sync.WaitGroup
		for first := range 2 {
			marking.Add(1)
			go func() {
				defer marking.Done()
				for i := first; i < pieces; i += 2 {
					last := piece(i)
					begun.Add(1)
					_ = last.MarkComplete() // fails once the torrent is closed
				}
			}()
		}
		for begun.Load() <= int32(round%pieces) {
			runtime.Gosched()
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		marking.Wait()
		// The file has one of its names, never none and never both.
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || strings.TrimSuffix(entries[0].Name(), ".part") != "payload.bin" {
			t.Fatalf("round %d leaves %v", round, entries)
		}
	}
}

// Start, close at some moment, restart, close while the files are checked, restart, finish: over and
// over, with small files and a real peer. What breaks in the library ends the whole test program.
func TestBTStartCloseRestartManyTimes(t *testing.T) {
	files := make(map[string][]byte)
	for i := range 12 {
		name := fmt.Sprintf("%02d.bin", i)
		files[name] = btPayload((10+3*i)*1024, name)
	}
	fixture := newBTFixture(t, files, 0)
	parent := t.TempDir()
	begun, rounds := time.Now(), 0
	for ; rounds < 100 && time.Since(begun) < 45*time.Second; rounds++ {
		dir := filepath.Join(parent, strconv.Itoa(rounds))
		f := btDownloadFetcher(t, nil)
		btResolve(t, f, fixture.TorrentFile)
		f.Meta().Opts = &base.Options{Path: dir}
		btStart(t, f)
		f.torrent.AddPeers([]torrent.PeerInfo{{Addr: fixture.Seeder.ListenAddrs()[0]}})
		time.Sleep(time.Duration(rounds%25) * time.Millisecond)
		checkpoint := btStore(t, f)
		if rounds%2 == 0 {
			// As when the program quits: only the client is closed.
			if err := closeClient(); err != nil {
				t.Fatal(err)
			}
		}
		btCloseForRestart(t, f)

		checking := btRestore(t, checkpoint)
		started := make(chan struct{})
		go func() {
			defer close(started)
			_ = checking.Start() // fails if it is closed before the end of the check
		}()
		time.Sleep(time.Duration(rounds%10) * time.Millisecond)
		btCloseForRestart(t, checking)
		<-started

		last := btRestore(t, checkpoint)
		btStart(t, last)
		btEventually(t, "the download to finish", func() bool {
			last.torrent.AddPeers([]torrent.PeerInfo{{Addr: fixture.Seeder.ListenAddrs()[0]}})
			return last.isDone()
		})
		btCloseForRestart(t, last)
		fixture.AssertFiles(t, dir)
		if err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
			if err == nil && strings.HasSuffix(path, ".part") {
				t.Errorf("round %d leaves %s", rounds, filepath.Base(path))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d rounds in %v", rounds, time.Since(begun).Round(time.Millisecond))
}

// A virus scanner can have a file open that the download is about to remove.
func TestBTRemovingAFileWaitsForOtherPrograms(t *testing.T) {
	name := filepath.Join(t.TempDir(), "skip.bin.part")
	if err := os.WriteFile(name, []byte("skip"), 0600); err != nil {
		t.Fatal(err)
	}
	scanner, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() { scanner.Close() })
	store := &deferredFileStorage{}
	if err := store.alone(func() error { return os.Remove(name) }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatalf("the file is still there: %v", err)
	}
}

// Another program can hold up the end of a download, but not the progress of all the others,
// which is read while this torrent's lock is waited for.
func TestBTFileInUseHoldsNothingElseUp(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows refuses to remove an open file")
	}
	// No piece is shared, so a.bin goes as soon as b.bin is complete.
	fixture := newBTFixture(t, map[string][]byte{
		"a.bin": btPayload(32*1024, "a"), "b.bin": btPayload(32*1024, "b"),
	}, 0)
	f := btDownloadFetcher(t, nil)
	btKeepSeeding(f)
	btResolve(t, f, fixture.Magnet)
	dir := t.TempDir()
	f.Meta().Opts = &base.Options{Path: dir}
	if err := f.Patch(nil, &base.Options{SelectFiles: []int{1}}); err != nil {
		t.Fatal(err)
	}
	unneeded := filepath.Join(dir, "bundle", "a.bin.part")
	if err := os.MkdirAll(filepath.Dir(unneeded), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unneeded, []byte("left behind"), 0600); err != nil {
		t.Fatal(err)
	}
	scanner, err := os.Open(unneeded)
	if err != nil {
		t.Fatal(err)
	}
	defer scanner.Close()
	btStart(t, f)
	btEventually(t, "the chosen file", f.isDone)
	begun := time.Now()
	if finished, err := f.finishDownload(); finished || err != nil {
		t.Fatalf("finished although a file cannot be removed yet: %v, %v", finished, err)
	}
	if n := f.Progress().TotalDownloaded(); n != 32*1024 {
		t.Fatalf("%d bytes are downloaded", n)
	}
	if took := time.Since(begun); took > time.Second {
		t.Fatalf("the progress waited %v for another program", took)
	}
	scanner.Close()
	btAwaitDone(t, f)
	btAssertFolder(t, dir, "b.bin")
}
