package bt

// Added in this fork of Gopeed (27 December 2026).

import (
	"context"
	"crypto/sha1"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	g "github.com/anacrolix/generics"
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

// btFileStorage opens a torrent of one file, with pieces of 16 KB, that is in dir as ".part".
func btFileStorage(t *testing.T, dir string, payload []byte) (store *deferredFileStorage, piece func(i int) storage.PieceImpl) {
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
	store = &deferredFileStorage{}
	opened, err := store.OpenTorrent(context.Background(), &info, metainfo.Hash{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := store.bind(storage.NewFileClientOpts{ClientBaseDir: dir}); err != nil {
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
	_, piece := btFileStorage(t, dir, btPayload(32*1024, "rename"))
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
	store, piece := btFileStorage(t, dir, btPayload(32*1024, "close"))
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
