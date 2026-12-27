package http

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GopeedLab/gopeed/pkg/base"
	fhttp "github.com/GopeedLab/gopeed/pkg/protocol/http"
)

// The connections of a running download read the request while it is changed, and Go ends the
// program when a map is written to while somebody reads it. So what they have must stay as it is.
func TestFetcher_PatchLeavesTheOldRequestAlone(t *testing.T) {
	f := buildFetcher()
	old := &base.Request{
		URL:    "http://localhost/old",
		Labels: map[string]string{"a": "1"},
		Extra:  &fhttp.ReqExtra{Method: "GET", Header: map[string]string{"Cookie": "old"}},
	}
	f.meta.Req = old
	if err := f.Patch(&base.Request{
		URL:    "http://localhost/new",
		Labels: map[string]string{"a": "2", "b": "3"},
		Extra:  map[string]any{"method": "POST", "header": map[string]any{"Cookie": "new"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	extra := old.Extra.(*fhttp.ReqExtra)
	if old.URL != "http://localhost/old" || len(old.Labels) != 1 || old.Labels["a"] != "1" ||
		extra.Method != "GET" || extra.Header["Cookie"] != "old" {
		t.Fatalf("the old request changed: %+v, %+v", old, extra)
	}
	patched := f.Meta().Req
	extra = patched.Extra.(*fhttp.ReqExtra)
	if patched.URL != "http://localhost/new" || len(patched.Labels) != 2 || patched.Labels["a"] != "2" ||
		extra.Method != "POST" || extra.Header["Cookie"] != "new" {
		t.Fatalf("not patched: %+v, %+v", patched, extra)
	}
}

// After TypeRequest and TypeOptions, Resolve and Start leave the request and the options alone:
// others list the tasks at that time.
func TestFetcher_TypedMetaStaysAsItIs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("0123456789"))
	}))
	defer server.Close()
	f := buildFetcher()
	defer f.Close()
	req := &base.Request{URL: server.URL, Extra: map[string]any{"header": map[string]any{"A": "1"}}}
	opts := &base.Options{Path: t.TempDir(), Name: "typed.bin", Extra: map[string]any{"connections": 0}}
	f.Meta().Req, f.Meta().Opts = req, opts
	f.TypeRequest()
	f.TypeOptions()
	reqExtra, optsExtra := req.Extra.(*fhttp.ReqExtra), opts.Extra.(*fhttp.OptsExtra)
	if reqExtra.Header["A"] != "1" || optsExtra.Connections <= 0 {
		t.Fatalf("not converted: %+v, %+v", reqExtra, optsExtra)
	}
	if err := f.Resolve(req); err != nil {
		t.Fatal(err)
	}
	if err := f.Start(); err != nil {
		t.Fatal(err)
	}
	if err := f.Wait(); err != nil {
		t.Fatal(err)
	}
	if f.Meta().Req != req || req.Extra != any(reqExtra) || opts.Extra != any(optsExtra) {
		t.Fatal("converted once more")
	}
}
