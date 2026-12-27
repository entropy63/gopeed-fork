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

// Windows does not rename an open file. A download that is being uploaded while its last piece
// arrives must still get its real name, and a damaged file must get its ".part" name back.
func TestBTFileIsRenamedWhileItIsRead(t *testing.T) {
	dir := t.TempDir()
	payload := btPayload(32*1024, "rename")
	info := metainfo.Info{Name: "payload.bin", Length: int64(len(payload)), PieceLength: 16 * 1024}
	hashes := make([][]byte, 2)
	for i := range hashes {
		sum := sha1.Sum(payload[i*16*1024 : (i+1)*16*1024])
		hashes[i] = sum[:]
		info.Pieces = append(info.Pieces, sum[:]...)
	}
	name := filepath.Join(dir, "payload.bin")
	if err := os.WriteFile(name+".part", payload, 0600); err != nil {
		t.Fatal(err)
	}
	store := &deferredFileStorage{}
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
	piece := func(i int) storage.PieceImpl {
		return opened.PieceWithHash(info.Piece(i), g.Some(hashes[i]))
	}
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
