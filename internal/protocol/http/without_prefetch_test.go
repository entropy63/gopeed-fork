package http

// Added in this fork of Gopeed (27 December 2026): looking at a link without fetching any of
// it in advance, and downloading it afterwards.

import (
	"bytes"
	gohttp "net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/protocol/http"
)

func TestDoorLookFetchesNothingInAdvance(t *testing.T) {
	payload := testPayload(300 * 1024)
	for kind, once := range map[string]bool{"with ranges": false, "with ranges, once only": true} {
		t.Run(kind, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(gohttp.HandlerFunc(func(w gohttp.ResponseWriter, r *gohttp.Request) {
				if requests.Add(1) > 1 && once {
					w.WriteHeader(gohttp.StatusForbidden)
					return
				}
				gohttp.ServeContent(w, r, "f.bin", time.Time{}, bytes.NewReader(payload))
			}))
			defer server.Close()
			dir := t.TempDir()
			f := newRetryFetcher(t, fastRetryUnit, 2)
			f.WithoutPrefetch()
			f.Meta().Opts = &base.Options{Path: dir, Name: "f.bin", Extra: &http.OptsExtra{Connections: 4}}
			if err := f.Resolve(&base.Request{URL: server.URL + "/f.bin"}); err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if !f.Meta().Res.Range {
				t.Fatal("the test server must offer ranges")
			}
			time.Sleep(200 * time.Millisecond)
			if n := f.prefetchSize.Load(); n != 0 || f.prefetchDone.Load() {
				t.Fatalf("%d bytes were fetched by looking", n)
			}
			if err := f.Start(); err != nil {
				t.Fatal(err)
			}
			waitDownload(t, f, filepath.Join(dir, "f.bin"), payload)
		})
	}
}

func TestDoorDownloadAfterALookWithoutRanges(t *testing.T) {
	payload := testPayload(300 * 1024)
	var requests atomic.Int32
	server := httptest.NewServer(gohttp.HandlerFunc(func(w gohttp.ResponseWriter, r *gohttp.Request) {
		if requests.Add(1) > 1 { // it works only once
			w.WriteHeader(gohttp.StatusForbidden)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	dir := t.TempDir()
	f := newRetryFetcher(t, fastRetryUnit, 2)
	f.WithoutPrefetch()
	f.Meta().Opts = &base.Options{Path: dir, Name: "f.bin", Extra: &http.OptsExtra{Connections: 4}}
	if err := f.Resolve(&base.Request{URL: server.URL + "/f.bin"}); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	time.Sleep(200 * time.Millisecond)
	if err := f.Start(); err != nil {
		t.Fatal(err)
	}
	waitDownload(t, f, filepath.Join(dir, "f.bin"), payload)
}

// Giving a look back must not wait for a prefetch that never began, and a download that is
// paused before it starts must still be complete later.
func TestDoorLookIsGivenBack(t *testing.T) {
	payload := testPayload(64 * 1024)
	server := httptest.NewServer(gohttp.HandlerFunc(func(w gohttp.ResponseWriter, r *gohttp.Request) {
		gohttp.ServeContent(w, r, "f.bin", time.Time{}, bytes.NewReader(payload))
	}))
	defer server.Close()
	for _, startAfter := range []bool{false, true} {
		dir := t.TempDir()
		f := newRetryFetcher(t, fastRetryUnit, 2)
		f.WithoutPrefetch()
		f.Meta().Opts = &base.Options{Path: dir, Name: "f.bin", Extra: &http.OptsExtra{Connections: 2}}
		if err := f.Resolve(&base.Request{URL: server.URL + "/f.bin"}); err != nil {
			t.Fatal(err)
		}
		over := make(chan error, 1)
		go func() {
			if startAfter {
				over <- f.Pause()
			} else {
				over <- f.Close()
			}
		}()
		select {
		case err := <-over:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("it waits for something that never began")
		}
		if !startAfter {
			continue
		}
		if err := f.Start(); err != nil {
			t.Fatal(err)
		}
		waitDownload(t, f, filepath.Join(dir, "f.bin"), payload)
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
