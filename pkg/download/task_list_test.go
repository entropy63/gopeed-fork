package download

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
	fhttp "github.com/GopeedLab/gopeed/pkg/protocol/http"
)

// The list of tasks is written out while they start and run. It has to wait for a change of the
// metadata: half of one can end the program.
func TestTaskIsWrittenOutBetweenTwoChanges(t *testing.T) {
	task := &Task{ID: "one", Progress: &Progress{}, Meta: &fetcher.FetcherMeta{
		Req: &base.Request{URL: "http://localhost/a"}, Opts: &base.Options{Name: "old"},
	}}
	initTask(task)
	written := make(chan string, 1)
	task.statusLock.Lock()
	go func() {
		data, err := json.Marshal([]*Task{task})
		if err != nil {
			data = []byte(err.Error())
		}
		written <- string(data)
	}()
	select {
	case data := <-written:
		task.statusLock.Unlock()
		t.Fatalf("did not wait: %s", data)
	case <-time.After(100 * time.Millisecond):
	}
	if cloned := task.clone(); cloned.Meta.Opts.Name != "old" { // for whoever holds the lock
		t.Errorf("cloned %+v", cloned.Meta.Opts)
	}
	task.Meta.Opts.Name = "new"
	task.statusLock.Unlock()
	select {
	case data := <-written:
		if !strings.Contains(data, `"name":"new"`) {
			t.Fatalf("written: %s", data)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting")
	}
}

// Extensions change the request of a live task.
func TestExtensionRequestMethodsLeaveOldMapsAlone(t *testing.T) {
	labels := map[string]string{"a": "1"}
	header := map[string]string{"A": "1"}
	req := &base.Request{Labels: labels, Extra: &fhttp.ReqExtra{Header: header}}
	task := &Task{Protocol: "http", Progress: &Progress{}, Meta: &fetcher.FetcherMeta{Req: req, Opts: &base.Options{}}}
	initTask(task)
	view := newOnStartExtensionTask(task).Meta.Req
	view.PutLabel("b", "2")
	view.DelLabel("a")
	if err := view.PutHeader("B", "2"); err != nil {
		t.Fatal(err)
	}
	if len(labels) != 1 || labels["a"] != "1" || len(header) != 1 {
		t.Fatalf("changed in place: %v, %v", labels, header)
	}
	if len(req.Labels) != 1 || req.Labels["b"] != "2" || len(req.Extra.(*fhttp.ReqExtra).Header) != 2 {
		t.Fatalf("not changed: %+v", req)
	}
}
