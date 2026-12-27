package bt

// Added in this fork of Gopeed (27 December 2026).

import (
	"bytes"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// torrentOf returns a torrent with one piece and the given names, as a data address.
func torrentOf(t *testing.T, name string, files ...[]string) string {
	t.Helper()
	private := true // asks nobody outside this computer
	info := metainfo.Info{Name: name, PieceLength: 16 * 1024, Pieces: make([]byte, 20), Private: &private}
	if len(files) == 0 {
		info.Length = 100
	}
	for _, path := range files {
		info.Files = append(info.Files, metainfo.FileInfo{Path: path, Length: 10})
	}
	raw, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := (&metainfo.MetaInfo{InfoBytes: raw}).Write(&out); err != nil {
		t.Fatal(err)
	}
	return "data:application/x-bittorrent;base64," + base64.StdEncoding.EncodeToString(out.Bytes())
}

func TestDoorTorrentNamesStayInTheirFolder(t *testing.T) {
	for _, bad := range []struct {
		name  string
		files [][]string
	}{
		{"..", nil},
		{`..\..\evil.exe`, nil},
		{"../../evil.exe", nil},
		{"..", [][]string{{"evil.exe"}}},
		{"film", [][]string{{"good.mkv"}, {"..", "evil.exe"}}},
		{"film", [][]string{{"..", "..", "evil.exe"}}},
		{"film", [][]string{{`..\..\evil.exe`}}},
		{"film", [][]string{{"sub", ".. ", "..", "evil.exe"}}},
	} {
		f := buildFetcher(t)
		err := f.Resolve(&base.Request{URL: torrentOf(t, bad.name, bad.files...)})
		if !errors.Is(err, fetcher.ErrUnsafeName) {
			t.Errorf("%q %q: got %v, want it refused", bad.name, bad.files, err)
		}
		if err := f.Close(); err != nil {
			t.Errorf("%q: close: %v", bad.name, err)
		}
	}
	for _, good := range []struct {
		name  string
		files [][]string
	}{
		{"فيلم عربي.mkv", nil},
		{"مسلسل", [][]string{{"الحلقة 1.mkv"}, {"ترجمة", "الحلقة 1.srt"}}},
		{"What...", [][]string{{".hidden"}, {"a..b", "c.txt"}}},
	} {
		f := buildFetcher(t)
		if err := f.Resolve(&base.Request{URL: torrentOf(t, good.name, good.files...)}); err != nil {
			t.Errorf("%q: %v", good.name, err)
			continue
		}
		if got := f.Meta().Res.Files[0].Name; good.files == nil && got != good.name {
			t.Errorf("got the name %q, want %q", got, good.name)
		}
		f.Close()
	}
}
