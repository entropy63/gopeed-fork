package download

// Added in this fork of Gopeed (27 December 2026).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	enginehttp "github.com/GopeedLab/gopeed/internal/protocol/http"
	"github.com/GopeedLab/gopeed/pkg/base"
)

func TestDoorFailureCodes(t *testing.T) {
	cases := []struct {
		err  error
		want FailCode
	}{
		{nil, ""},
		{enginehttp.NewRequestError(404), FailNotFound},
		{fmt.Errorf("look: %w", enginehttp.NewRequestError(410)), FailNotFound},
		{enginehttp.NewRequestError(401), FailSignIn},
		{enginehttp.NewRequestError(403), FailSignIn},
		{enginehttp.NewRequestError(400), FailRefused},
		{enginehttp.NewRequestError(429), FailServerBusy},
		{enginehttp.NewRequestError(503), FailServerBusy},
		{enginehttp.NewRequestError(500), FailServer},
		{errors.New("connection 3 failed: retries=5, status=404"), FailNotFound},
		{errors.New("segment https://example.com/a.ts: unexpected status 403"), FailSignIn},
		{&textproto.Error{Code: 530, Msg: "Login incorrect"}, FailSignIn},
		{&textproto.Error{Code: 550, Msg: "No such file"}, FailNotFound},
		{&url.Error{Op: "Get", URL: "http://x", Err: context.DeadlineExceeded}, FailTimeout},
		{errors.New("timed out waiting for response headers after 30s"), FailTimeout},
		{&url.Error{Op: "Get", URL: "http://x", Err: &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}}, FailNoConnection},
		{fmt.Errorf("connection 1 failed: %w", io.ErrUnexpectedEOF), FailNoConnection},
		{errors.New("checksum mismatch: expected a, got b"), FailDamaged},
		{errors.New("invalid HTTP range response: malformed"), FailChanged},
		{errors.New("live streams are not supported yet"), FailUnsupported},
		{errors.New("torrent is already active"), FailAlreadyThere},
		{fetcher.ErrUnsafeName, FailUnsafeName},
		{fetcher.ErrWindowsName, FailBadName},
		{fmt.Errorf("%w: %w", fetcher.ErrDamagedTorrent, io.ErrUnexpectedEOF), FailDamaged},
		{syscall.ENOSPC, FailDiskFull},
		{&fs.PathError{Op: "open", Path: "x", Err: fs.ErrPermission}, FailNoAccess},
		{&fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist}, FailMissing},
		{errors.New("something else"), FailUnknown},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, struct {
			err  error
			want FailCode
		}{&fs.PathError{Op: "write", Path: "x", Err: syscall.Errno(112)}, FailDiskFull})
	}
	for _, c := range cases {
		if got := CodeOf(c.err); got != c.want {
			t.Errorf("CodeOf(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	for err, want := range map[error]FailCode{
		ErrUnpackPasswordNeeded:                      FailNeedsPassword,
		ErrUnpackWrongPassword:                       FailWrongPassword,
		ErrUnpackUnsafe:                              FailUnsafeName,
		ErrUnpackUnsupported:                         FailUnsupported,
		ErrUnpackNoArchive:                           FailNoArchive,
		ErrUnpackBusy:                                FailBusy,
		errors.New("a.part2.rar is missing"):         FailMissing,
		errors.New("a.7z has not finished downloading"): FailNotFinished,
		errors.New("a.txt is damaged"):               FailDamaged,
	} {
		if got := CodeOfUnpack(err); got != want {
			t.Errorf("CodeOfUnpack(%v) = %q, want %q", err, got, want)
		}
	}
}

// quickRetries makes a refused download fail at once instead of after 15 seconds.
func quickRetries(t *testing.T, d *Downloader) {
	t.Helper()
	cfg, err := d.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProtocolConfig["http"] = map[string]any{"connections": 1, "maxRetries": 0}
	if err := d.PutConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func waitForStatus(t *testing.T, d *Downloader, id string, want base.Status) DownloadView {
	t.Helper()
	var view DownloadView
	for start := time.Now(); time.Since(start) < 20*time.Second; time.Sleep(20 * time.Millisecond) {
		view, _ = d.View(id)
		if view.Status == want {
			return view
		}
	}
	t.Fatalf("status %q, want %q", view.Status, want)
	return view
}

func TestDoorFailedDownloadSaysWhy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var status int
		fmt.Sscanf(r.URL.Path, "/%d", &status)
		w.WriteHeader(status)
	}))
	defer server.Close()
	d := newUnpackTestDownloader(t)
	quickRetries(t, d)
	dir := t.TempDir()
	for status, want := range map[int]FailCode{404: FailNotFound, 403: FailSignIn, 503: FailServerBusy} {
		id, err := d.CreateDirect(&base.Request{URL: fmt.Sprintf("%s/%d/file.bin", server.URL, status)}, &base.Options{Path: dir})
		if err != nil {
			t.Fatal(err)
		}
		if view := waitForStatus(t, d, id, base.DownloadStatusError); view.Fail != want {
			t.Errorf("%d: why %q, want %q", status, view.Fail, want)
		}
	}
}

func TestDoorFailCodeIsKeptUntilItRunsAgain(t *testing.T) {
	d := newUnpackTestDownloader(t)
	task := doneTask(d, "one", t.TempDir(), "", nil, "a.bin")
	changeTask(task, func() { task.Status = base.DownloadStatusRunning })
	d.doOnError(task, enginehttp.NewRequestError(404))
	var stored Task
	if ok, err := d.storage.Get(bucketTask, "one", &stored); err != nil || !ok || stored.FailCode != FailNotFound {
		t.Fatalf("stored %v %v %q", ok, err, stored.FailCode)
	}
	changeTask(task, func() { task.updateStatus(base.DownloadStatusRunning) })
	if task.FailCode != "" {
		t.Fatalf("still %q while it runs", task.FailCode)
	}
}
