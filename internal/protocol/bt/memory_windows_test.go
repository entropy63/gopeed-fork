package bt

// Added in this fork of Gopeed (27 December 2026).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

var processMemoryInfo = syscall.NewLazyDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// workingSet is what this process has in the memory of the PC, mapped files included.
func workingSet() uint64 {
	// PROCESS_MEMORY_COUNTERS
	var counters struct {
		size           uint32
		pageFaults     uint32
		peakWorkingSet uintptr
		workingSet     uintptr
		pools          [4]uintptr
		pagefile       uintptr
		peakPagefile   uintptr
	}
	counters.size = uint32(unsafe.Sizeof(counters))
	self, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0
	}
	if ok, _, _ := processMemoryInfo.Call(uintptr(self), uintptr(unsafe.Pointer(&counters)), uintptr(counters.size)); ok == 0 {
		return 0
	}
	return uint64(counters.workingSet)
}

// highestWorkingSet measures twenty times a second for as long as do runs.
func highestWorkingSet(t *testing.T, do func()) uint64 {
	t.Helper()
	highest := workingSet()
	if highest == 0 {
		t.Fatal("Windows did not tell how much memory is in use")
	}
	stop := make(chan struct{})
	var measuring sync.WaitGroup
	measuring.Add(1)
	go func() {
		defer measuring.Done()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				highest = max(highest, workingSet())
			}
		}
	}()
	func() {
		defer func() {
			close(stop)
			measuring.Wait()
		}()
		do()
	}()
	return max(highest, workingSet())
}

// processorTime is what this process has used of all processors so far.
func processorTime(t *testing.T) time.Duration {
	t.Helper()
	self, err := syscall.GetCurrentProcess()
	if err != nil {
		t.Fatal(err)
	}
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(self, &created, &exited, &kernel, &user); err != nil {
		t.Fatal(err)
	}
	// Both are counted in units of 100 nanoseconds.
	units := func(spent syscall.Filetime) int64 {
		return int64(spent.HighDateTime)<<32 | int64(spent.LowDateTime)
	}
	return time.Duration(units(kernel)+units(user)) * 100
}

// measure logs how long do took and what it cost. The figures are only for comparison.
func measure(t *testing.T, what string, do func()) {
	t.Helper()
	began, used := time.Now(), processorTime(t)
	do()
	t.Logf("%s in %v with %v of processor time, %d MB in memory", what,
		time.Since(began).Round(time.Millisecond), (processorTime(t) - used).Round(time.Millisecond), workingSet()>>20)
}

func fileSum(t *testing.T, name string) []byte {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		t.Fatal(err)
	}
	return sum.Sum(nil)
}

// A torrent of 1 GB is checked and then uploaded to a second client, all in this process. The
// files must not pile up in its memory, as they did when they were mapped.
func TestBTLargeTorrentStaysOutOfMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 2 GB")
	}
	const (
		size  = 1 << 30
		block = 1 << 20
		limit = 400 << 20
	)
	ctx, cancel := context.WithTimeout(context.Background(), 170*time.Second)
	defer cancel()

	from := t.TempDir()
	source := filepath.Join(from, "payload.bin")
	f, err := os.Create(source)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriterSize(f, block)
	data := btPayload(block, "memory")
	for i := 0; i < size/block; i++ {
		// Every block is different, so a mix-up is found.
		binary.LittleEndian.PutUint64(data, uint64(i))
		if _, err := w.Write(data); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	private := true
	info := metainfo.Info{PieceLength: block, Private: &private}
	if err := info.BuildFromFilePath(source); err != nil {
		t.Fatal(err)
	}
	raw, err := bencode.Marshal(&info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: raw}
	var encoded bytes.Buffer
	if err := mi.Write(&encoded); err != nil {
		t.Fatal(err)
	}
	torrentFile := filepath.Join(t.TempDir(), "large.torrent")
	if err := os.WriteFile(torrentFile, encoded.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}

	want := fileSum(t, source)
	// Uploading costs the same at the receiving end each time: it never maps its files.
	upload := func(how string, addr torrent.PeerRemoteAddr) {
		t.Helper()
		var to string
		measure(t, "uploaded "+how, func() {
			var download *torrent.Torrent
			download, to = btPeer(t, mi, addr)
			select {
			case <-download.Complete().On():
			case <-ctx.Done():
				t.Fatalf("not uploaded in time, %d MB missing", download.BytesMissing()>>20)
			}
			download.Drop()
		})
		if !bytes.Equal(want, fileSum(t, filepath.Join(to, "payload.bin"))) {
			t.Fatal("the uploaded file differs")
		}
	}

	seed := btDownloadFetcher(t, nil)
	highest := highestWorkingSet(t, func() {
		measure(t, "checked with ordinary files", func() {
			btResolve(t, seed, torrentFile)
			// Resolving reads the settings again, so this comes after it.
			seed.config.SeedKeep = true
			seed.Meta().Opts = &base.Options{Path: from}
			btStart(t, seed)
		})
		if !seed.isDone() {
			t.Fatal("the existing file was not recognised")
		}
		upload("with ordinary files", client.ListenAddrs()[0])
	})
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	t.Logf("at most %d MB in memory", highest>>20)
	if highest > limit {
		t.Errorf("%d MB in memory, want at most %d", highest>>20, limit>>20)
	}

	// The same through the library's default, to show that the measurement sees it and what it costs
	// to open the file for every block instead.
	mapped := highestWorkingSet(t, func() {
		files := storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: from})
		defer files.Close()
		seederConfig := btPeerConfig(t, files)
		seederConfig.Seed = true
		seeder, err := torrent.NewClient(seederConfig)
		if err != nil {
			t.Fatal(err)
		}
		defer seeder.Close()
		seeded, _, err := seeder.AddTorrentSpec(torrent.TorrentSpecFromMetaInfo(mi))
		if err != nil {
			t.Fatal(err)
		}
		measure(t, "checked with mapped files", func() {
			if err := seeded.VerifyDataContext(ctx); err != nil {
				t.Fatal(err)
			}
		})
		upload("with mapped files", seeder.ListenAddrs()[0])
	})
	t.Logf("at most %d MB in memory with mapped files", mapped>>20)
	if mapped <= limit {
		t.Errorf("only %d MB with mapped files, so this test would not notice them", mapped>>20)
	}
}
