package door

// Added in this fork of Gopeed (27 December 2026). All servers here are pretend ones on
// 127.0.0.1, and the torrents ask nobody.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/download"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// seeded is a storage that already holds downloads when the engine starts.
type seeded struct {
	*download.MemStorage
	tasks []*download.Task
}

func (s *seeded) List(bucket string, v any) error {
	if out, ok := v.(*[]*download.Task); ok {
		*out = slices.Clone(s.tasks)
		return nil
	}
	return s.MemStorage.List(bucket, v)
}

var dayZero = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// seed is a download of one file in the given state, added n minutes after dayZero.
func seed(id, dir, name string, status base.Status, n int) *download.Task {
	task := &download.Task{
		ID: id, Protocol: "http", Status: status,
		Meta: &fetcher.FetcherMeta{
			Req:  &base.Request{URL: "http://user:secret@127.0.0.1:1/x?token=secret"},
			Opts: &base.Options{Path: dir},
			Res:  &base.Resource{Size: 100, Files: []*base.FileInfo{{Name: name, Size: 100}}},
		},
		Progress:  &download.Progress{},
		CreatedAt: dayZero.Add(time.Duration(n) * time.Minute),
	}
	if status == base.DownloadStatusDone {
		at := task.CreatedAt.Add(time.Hour)
		task.DoneAt = &at
		task.Progress.Downloaded = 100
	}
	return task
}

// testDoor returns a door and the folder its downloads go to.
func testDoor(t *testing.T, tasks ...*download.Task) (*Door, string) {
	t.Helper()
	engine := download.NewDownloader(&download.DownloaderConfig{
		Storage:    &seeded{download.NewMemStorage(), tasks},
		StorageDir: t.TempDir(), TempDir: t.TempDir(),
	})
	if err := engine.Setup(); err != nil {
		t.Fatal(err)
	}
	cfg, err := engine.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "تنزيلات")
	cfg.DownloadDir = dir
	cfg.ProtocolConfig["http"] = map[string]any{"connections": 1, "maxRetries": 0}
	cfg.ProtocolConfig["bt"] = map[string]any{
		"seedKeep": true, "disableDht": true, "disablePex": true, "autoUpdateTrackers": false,
	}
	if err := engine.PutConfig(cfg); err != nil {
		t.Fatal(err)
	}
	door := New(engine)
	t.Cleanup(func() {
		door.looks.clear()
		_ = engine.SetAfter(download.AfterNone)
		_ = engine.Clear()
	})
	return door, dir
}

// reply holds every field an answer can have.
type reply struct {
	V           int         `json:"v"`
	N           int64       `json:"n"`
	OK          bool        `json:"ok"`
	Code        string      `json:"code"`
	Text        string      `json:"text"`
	Run         string      `json:"run"`
	Counter     uint64      `json:"counter"`
	Full        bool        `json:"full"`
	More        bool        `json:"more"`
	Rows        []row       `json:"rows"`
	Gone        []string    `json:"gone"`
	Finished    int         `json:"finished"`
	CanKeep     bool        `json:"canKeep"`
	After       *afterState `json:"after"`
	Page        int         `json:"page"`
	Pages       int         `json:"pages"`
	Count       int         `json:"count"`
	Row         *row        `json:"row"`
	Moved       int         `json:"moved"`
	Stayed      int         `json:"stayed"`
	Why         *reason     `json:"why"`
	FolderStays bool        `json:"folderStays"`
	Look        string      `json:"look"`
	State       string      `json:"state"`
	Name        string      `json:"name"`
	Size        int64       `json:"size"`
	Torrent     bool        `json:"torrent"`
	WebPage     bool        `json:"webPage"`
	Files       []fileRow   `json:"files"`
	Folders     []numbered  `json:"folders"`
	IDs         []string    `json:"ids"`
	Missing     int         `json:"missing"`
}

func read(t *testing.T, line []byte) reply {
	t.Helper()
	if len(line) > maxAnswer || bytes.Count(line, []byte("\n")) != 1 || line[len(line)-1] != '\n' {
		t.Fatalf("not one line of at most %d bytes: %d bytes", maxAnswer, len(line))
	}
	// Nothing that says where files are, where they come from, or how to sign in there.
	for _, secret := range []string{`:\`, "http:", "https:", "magnet:", "secret", "127.0.0.1", "ookie", "/Users/", "/tmp/"} {
		if bytes.Contains(line, []byte(secret)) {
			t.Fatalf("%q left by the door: %s", secret, line)
		}
	}
	var out reply
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		t.Fatalf("%v: %s", err, line)
	}
	if out.V != version || out.OK == (out.Code != "") || (out.Code == "") != (out.Text == "") {
		t.Fatalf("wrong form: %s", line)
	}
	return out
}

func ask(t *testing.T, door *Door, question string, values ...any) reply {
	t.Helper()
	return read(t, door.Answer(fmt.Appendf(nil, question, values...), nil))
}

func wantOK(t *testing.T, door *Door, question string, values ...any) reply {
	t.Helper()
	got := ask(t, door, question, values...)
	if !got.OK {
		t.Fatalf(question+": %s", append(values, got.Code)...)
	}
	return got
}

func wantCode(t *testing.T, code string, door *Door, question string, values ...any) {
	t.Helper()
	if got := ask(t, door, question, values...); got.Code != code {
		t.Fatalf(question+": got %q, want %q", append(values, got.Code, code)...)
	}
}

// until asks again and again until it is as wanted.
func until(t *testing.T, door *Door, question string, right func(reply) bool) reply {
	t.Helper()
	var got reply
	for start := time.Now(); time.Since(start) < 20*time.Second; time.Sleep(20 * time.Millisecond) {
		if got = ask(t, door, "%s", question); right(got) {
			return got
		}
	}
	t.Fatalf("%s: never as wanted, last %+v", question, got)
	return got
}

func rowIn(got reply, id string) *row {
	for i := range got.Rows {
		if got.Rows[i].ID == id {
			return &got.Rows[i]
		}
	}
	return nil
}

func quoted(text string) string {
	out, _ := json.Marshal(text)
	return string(out)
}

func TestDoorKnowsOnlyTheseActions(t *testing.T) {
	want := []string{"after", "cancel", "download", "finished", "go-on", "list", "look", "look-result", "look-stop",
		"pause", "remove", "remove-file", "try-again", "unpack", "unpack-delete"}
	var got []string
	for name := range actions {
		got = append(got, name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
	door, _ := testDoor(t)
	for _, name := range []string{"", "create", "delete", "config", "LIST", "list ", "resolve", "rename", "extensions"} {
		if out := ask(t, door, `{"do":%q,"n":7}`, name); out.Code != codeUnknownAction || out.N != 7 {
			t.Errorf("%q: %+v", name, out)
		}
	}
}

func TestDoorRefusesWhatIsNotAQuestion(t *testing.T) {
	door, _ := testDoor(t)
	for _, line := range []string{
		``, ` `, `[]`, `null`, `"list"`, `5`, `{`, `{"do":"list"} {}`, `{"do":"list"}x`, `{"do":5}`, `{"do":"list","n":"1"}`,
		`{"do":"list","path":"x"}`, `{"do":"pause","id":["a"]}`, `{"do":"pause","ids":["a"]}`, `{"do":"finished"}`,
		`{"do":"finished","page":0}`, `{"do":"finished","page":-1}`, `{"do":"after","action":"restart"}`, `{"do":"after"}`,
		`{"do":"look"}`, `{"do":"look","link":"http://a/","torrent":"ZGU="}`, `{"do":"look","link":"http://a/","cookie":"x"}`,
	} {
		wantCode(t, codeBadRequest, door, "%s", line)
	}
}

func TestDoorIDThatDoesNotExist(t *testing.T) {
	door, _ := testDoor(t, seed("one", t.TempDir(), "a.bin", base.DownloadStatusDone, 0))
	for _, id := range []string{"nope", "", "*", "ONE", "one "} {
		for _, do := range []string{"pause", "go-on", "try-again", "remove", "remove-file", "cancel", "unpack", "unpack-delete"} {
			wantCode(t, codeNoSuch, door, `{"do":%q,"id":%q}`, do, id)
		}
	}
	if got := wantOK(t, door, `{"do":"finished","page":1}`); got.Count != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestDoorRefusesWhatTheStateDoesNotAllow(t *testing.T) {
	dir := t.TempDir()
	failed := seed("failed", dir, "f", base.DownloadStatusError, 1)
	failed.FailCode = download.FailDiskFull
	door, _ := testDoor(t, seed("done", dir, "d", base.DownloadStatusDone, 0), failed,
		seed("paused", dir, "p", base.DownloadStatusPause, 2))
	for id, refused := range map[string][]string{
		"done":   {"pause", "go-on", "try-again", "cancel"},
		"failed": {"pause", "go-on", "remove", "remove-file", "unpack"},
		"paused": {"try-again", "remove", "remove-file", "unpack", "unpack-delete"},
	} {
		for _, do := range refused {
			wantCode(t, codeWrongState, door, `{"do":%q,"id":%q}`, do, id)
		}
	}
	if got := wantOK(t, door, `{"do":"pause","id":"paused"}`); got.Row.State != "paused" {
		t.Fatalf("%+v", got.Row)
	}
	got := wantOK(t, door, `{"do":"list"}`)
	if len(got.Rows) != 2 || rowIn(got, "failed").Why.Code != "disk-full" || rowIn(got, "paused").Why != nil {
		t.Fatalf("%+v", got.Rows)
	}
}

func TestDoorFiveHundredDownloads(t *testing.T) {
	dir := t.TempDir()
	var tasks []*download.Task
	for i := range 250 {
		name := fmt.Sprintf("تنزيل رقم %d – فيلم.mkv", i)
		tasks = append(tasks, seed(fmt.Sprint("p", i), dir, name, base.DownloadStatusPause, i),
			seed(fmt.Sprint("d", i), dir, name, base.DownloadStatusDone, i))
	}
	door, _ := testDoor(t, tasks...)

	got := wantOK(t, door, `{"do":"list","n":1}`)
	if !got.Full || !got.More || len(got.Rows) != rowsPerAnswer || got.Finished != 250 {
		t.Fatalf("full %v, more %v, %d rows, %d finished", got.Full, got.More, len(got.Rows), got.Finished)
	}
	if one := got.Rows[0]; one.Name != "تنزيل رقم 0 – فيلم.mkv" || one.State != "paused" || one.Size != 100 {
		t.Fatalf("%+v", one)
	}
	seen := len(got.Rows)
	rest := wantOK(t, door, `{"do":"list","run":%q,"since":%d}`, got.Run, got.Counter)
	if seen += len(rest.Rows); seen != 250 || rest.Full || rest.More {
		t.Fatalf("%d rows in all, full %v, more %v", seen, rest.Full, rest.More)
	}
	since := fmt.Sprintf(`{"do":"list","run":%q,"since":%d}`, got.Run, rest.Counter)
	if same := wantOK(t, door, "%s", since); len(same.Rows)+len(same.Gone) != 0 || same.Counter != rest.Counter {
		t.Fatalf("nothing changed, got %+v", same)
	}

	wantOK(t, door, `{"do":"remove","id":"d7"}`)
	// Two phones: both are told, each at its own time.
	for range 2 {
		if after := wantOK(t, door, "%s", since); len(after.Rows) != 0 || !slices.Equal(after.Gone, []string{"d7"}) || after.Finished != 249 {
			t.Fatalf("%+v", after)
		}
	}
	for _, old := range []string{`{"do":"list","run":"other","since":5}`, `{"do":"list","since":5}`,
		fmt.Sprintf(`{"do":"list","run":%q,"since":999999}`, got.Run)} {
		if again := wantOK(t, door, "%s", old); !again.Full || len(again.Gone) != 0 {
			t.Fatalf("%s: %+v", old, again)
		}
	}

	page := wantOK(t, door, `{"do":"finished","page":1}`)
	if page.Pages != 5 || page.Count != 249 || len(page.Rows) != 50 || page.Rows[0].ID != "d249" || page.Rows[49].ID != "d200" {
		t.Fatalf("%d pages, %d in all, %d rows", page.Pages, page.Count, len(page.Rows))
	}
	if last := wantOK(t, door, `{"do":"finished","page":5}`); len(last.Rows) != 49 || last.Rows[48].ID != "d0" {
		t.Fatalf("last page: %d rows", len(last.Rows))
	}
	if beyond := wantOK(t, door, `{"do":"finished","page":6}`); len(beyond.Rows) != 0 {
		t.Fatalf("%d rows on a page that is not there", len(beyond.Rows))
	}
}

func TestDoorForgetsOldRemovals(t *testing.T) {
	table := newTable()
	views := make([]download.DownloadView, maxGone+10)
	for i := range views {
		views[i].ID = fmt.Sprint(i)
	}
	table.update(views)
	before := table.rev
	table.update(nil)
	if got := table.since(table.run, before); !got.full {
		t.Fatal("told only a part of what was removed")
	}
	now := table.rev
	table.update(views[:1])
	if got := table.since(table.run, now); got.full || len(got.views) != 1 || len(got.gone) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestDoorNames(t *testing.T) {
	for name, want := range map[string]string{
		"مسلسل – الحلقة ١.mkv": "مسلسل – الحلقة ١.mkv",
		"日本語 ½ 🎬.mkv":          "日本語 ½ 🎬.mkv",
		"a\r\n\x00\u0085b":     "ab",
		`..\..\x/y`:            ".._.._x_y",
		"a\xffb":               "a\uFFFDb",
		"<b>&\"":               "<b>&\"",
	} {
		if got := shown(name); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
	long := shown("a" + strings.Repeat("م", 2000))
	if len(long) != maxName-1 || strings.Trim(long[1:], "م") != "" {
		t.Errorf("cut to %d bytes", len(long))
	}
}

func TestDoorFolderNames(t *testing.T) {
	if filepath.Separator != '\\' {
		t.Skip("drives are a thing of Windows")
	}
	var got []string
	for i, one := range folderNames([]string{`C:\Users\me\Downloads`, `D:\Downloads`, `D:\More\downloads`, `E:\`, `E:\Films`}) {
		if one.N != i {
			t.Errorf("%q has the number %d", one.Name, one.N)
		}
		got = append(got, one.Name)
	}
	if want := []string{"Downloads (C:)", "Downloads (D:)", "downloads (D:) 2", "E:", "Films"}; !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

// shut does not wait for a download that a failed test left behind.
func shut(server *httptest.Server) {
	server.CloseClientConnections()
	server.Close()
}

// gated lets the first part of an answer through and the rest only when the gate opens.
type gated struct {
	http.ResponseWriter
	r    *http.Request
	gate chan struct{}
	sent int
}

func (g *gated) Write(data []byte) (int, error) {
	if g.sent > 0 {
		select {
		case <-g.gate:
		case <-g.r.Context().Done():
			return 0, g.r.Context().Err()
		}
	}
	g.sent += len(data)
	return g.ResponseWriter.Write(data)
}

func TestDoorDownloadsWhatWasLookedAt(t *testing.T) {
	content := bytes.Repeat([]byte("gopeed"), 200_000)
	gate := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "session=secret")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''%D9%81%D9%8A%D9%84%D9%85.bin")
		http.ServeContent(&gated{ResponseWriter: w, r: r, gate: gate}, r, "", dayZero, bytes.NewReader(content))
	}))
	defer shut(server)
	door, dir := testDoor(t)

	look := wantOK(t, door, `{"do":"look","link":%q}`, strings.Replace(server.URL, "http://", "http://user:secret@", 1)+"/x?token=secret").Look
	result := fmt.Sprintf(`{"do":"look-result","look":%q}`, look)
	found := until(t, door, result, func(got reply) bool { return got.State != "looking" })
	if found.State != "ready" || found.Name != "فيلم.bin" || found.Size != int64(len(content)) || found.Count != 1 ||
		found.Torrent || found.WebPage || len(found.Files) != 1 || found.Folders[0] != (numbered{0, "تنزيلات"}) {
		t.Fatalf("%+v", found)
	}
	for wrong, code := range map[string]string{
		`"folder":1`: codeBadFolder, `"folder":-1`: codeBadFolder, `"files":[0]`: codeBadFolder,
		`"folder":0,"files":[]`: codeBadFiles, `"folder":0,"files":[1]`: codeBadFiles,
		`"folder":0,"files":[-1]`: codeBadFiles, `"folder":0,"files":[0,0]`: codeBadFiles,
		`"folder":"C:\\"`: codeBadRequest, `"folder":0,"name":"x"`: codeBadRequest,
	} {
		wantCode(t, code, door, `{"do":"download","look":%q,%s}`, look, wrong)
	}
	ids := wantOK(t, door, `{"do":"download","look":%q,"folder":0,"files":[0]}`, look).IDs
	if len(ids) != 1 {
		t.Fatalf("%q", ids)
	}
	id := ids[0]
	wantCode(t, codeNoSuchLook, door, `{"do":"download","look":%q,"folder":0}`, look)

	state := func(want string) reply {
		return until(t, door, `{"do":"list"}`, func(got reply) bool {
			one := rowIn(got, id)
			return one != nil && one.State == want
		})
	}
	state("downloading")
	if got := wantOK(t, door, `{"do":"pause","id":%q}`, id); got.Row.State != "paused" || got.Row.Speed != 0 {
		t.Fatalf("%+v", got.Row)
	}
	close(gate)
	wantOK(t, door, `{"do":"go-on","id":%q}`, id)
	done := until(t, door, `{"do":"finished","page":1}`, func(got reply) bool { return got.Count == 1 })
	if one := done.Rows[0]; one.ID != id || one.Name != "فيلم.bin" || one.Finished == 0 || one.CanUnpack {
		t.Fatalf("%+v", one)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "فيلم.bin")); err != nil || !bytes.Equal(data, content) {
		t.Fatalf("%d bytes, %v", len(data), err)
	}
	wantOK(t, door, `{"do":"remove","id":%q}`, id)
	if _, err := os.Stat(filepath.Join(dir, "فيلم.bin")); err != nil {
		t.Fatalf("removing from the list took the file: %v", err)
	}
}

func TestDoorTryAgain(t *testing.T) {
	var broken atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write([]byte("content"))
	}))
	defer shut(server)
	door, dir := testDoor(t)
	broken.Store(true)
	id, err := door.engine.CreateDirect(&base.Request{URL: server.URL + "/a.bin"}, &base.Options{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	got := until(t, door, `{"do":"list"}`, func(got reply) bool { return rowIn(got, id) != nil && rowIn(got, id).State == "failed" })
	if why := rowIn(got, id).Why; why == nil || why.Code != "needs-sign-in" || why.Text != texts["needs-sign-in"] {
		t.Fatalf("%+v", why)
	}
	broken.Store(false)
	wantOK(t, door, `{"do":"try-again","id":%q}`, id)
	until(t, door, `{"do":"finished","page":1}`, func(got reply) bool { return got.Count == 1 })
}

func TestDoorLookSaysWhatIsThere(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte("<html>please sign in</html>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer shut(server)
	door, _ := testDoor(t)
	at := func(path string) reply {
		look := wantOK(t, door, `{"do":"look","link":%q}`, server.URL+path).Look
		return until(t, door, fmt.Sprintf(`{"do":"look-result","look":%q}`, look), func(got reply) bool { return got.State != "looking" })
	}
	if got := at("/page"); got.State != "ready" || !got.WebPage {
		t.Errorf("%+v", got)
	}
	if got := at("/gone.zip"); got.State != "failed" || got.Why == nil || got.Why.Code != "not-found" {
		t.Errorf("%+v", got)
	}
}

func TestDoorLinksThatAreRefused(t *testing.T) {
	door, _ := testDoor(t)
	for _, link := range []string{
		"file:///C:/Windows/win.ini", `C:\a.torrent`, "/etc/passwd", "a.torrent", "ftp://127.0.0.1/a", "data:text/plain,a",
		"javascript:alert(1)", "http:///a", "http:a", "http://", "magnet:?dn=a", "magnet:?xt=urn:sha1:abc",
		"http://a/\r\nCookie: x", " ",
	} {
		wantCode(t, codeBadLink, door, `{"do":"look","link":%s}`, quoted(link))
	}
	wantCode(t, codeTooLarge, door, `{"do":"look","link":%q}`, "http://a/"+strings.Repeat("a", maxLink))
	for _, data := range []string{"***", base64.StdEncoding.EncodeToString([]byte("<html>"))} {
		wantCode(t, codeBadTorrent, door, `{"do":"look","torrent":%q}`, data)
	}
	wantCode(t, codeTooLarge, door, `{"do":"look","torrent":%q}`,
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("d"), maxTorrent+1)))
	if len(door.looks.open) != 0 {
		t.Fatal("something is being looked at")
	}
}

func torrentOf(t *testing.T, name string, files ...[]string) string {
	t.Helper()
	private := true
	info := metainfo.Info{Name: name, PieceLength: 16 * 1024, Pieces: make([]byte, 20), Private: &private}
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
	return base64.StdEncoding.EncodeToString(out.Bytes())
}

func lookAtTorrent(t *testing.T, door *Door, torrent string) (string, reply) {
	t.Helper()
	look := wantOK(t, door, `{"do":"look","torrent":%q}`, torrent).Look
	return look, until(t, door, fmt.Sprintf(`{"do":"look-result","look":%q}`, look), func(got reply) bool { return got.State != "looking" })
}

// whenBegun returns what waits until a download has begun. Before that it has no folder and
// no files of its own, although it is shown as downloading already.
func whenBegun(t *testing.T, door *Door) func() {
	t.Helper()
	begun := make(chan struct{}, 8)
	door.engine.Listener(func(event *download.Event) {
		if event.Key == download.EventKeyStart {
			begun <- struct{}{}
		}
	})
	return func() {
		t.Helper()
		select {
		case <-begun:
		case <-time.After(20 * time.Second):
			t.Fatal("it never began")
		}
	}
}

func TestDoorTorrent(t *testing.T) {
	door, dir := testDoor(t)
	var files [][]string
	for i := range 120 {
		files = append(files, []string{"الموسم 1", "deep", fmt.Sprintf("الحلقة %03d.mkv", i)})
	}
	files = append(files, []string{"readme.txt"})
	look, got := lookAtTorrent(t, door, torrentOf(t, "مسلسل", files...))
	if got.State != "ready" || got.Name != "مسلسل" || !got.Torrent || got.Count != 121 || got.Pages != 2 || len(got.Files) != 100 ||
		got.Files[3].N != 3 || got.Files[3].Name != "الحلقة 003.mkv" || got.Files[3].Folder != "deep" || got.Size != 1210 {
		t.Fatalf("%+v", got)
	}
	second := wantOK(t, door, `{"do":"look-result","look":%q,"page":2}`, look)
	if len(second.Files) != 21 || second.Files[20].N != 120 || second.Files[20].Folder != "" {
		t.Fatalf("%+v", second.Files)
	}
	begun := whenBegun(t, door)
	id := wantOK(t, door, `{"do":"download","look":%q,"folder":0,"files":[120,1]}`, look).IDs[0]
	listed := until(t, door, `{"do":"list"}`, func(got reply) bool { return rowIn(got, id) != nil && rowIn(got, id).State == "downloading" })
	if one := rowIn(listed, id); one.Files != 2 || !one.Torrent || one.Name != "مسلسل" {
		t.Fatalf("%+v", one)
	}
	begun()
	mine := filepath.Join(dir, "مسلسل", "mine.txt")
	if err := os.MkdirAll(filepath.Dir(mine), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mine, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := wantOK(t, door, `{"do":"cancel","id":%q}`, id); !got.FolderStays {
		t.Fatalf("%+v", got)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatalf("a file of somebody else is gone: %v", err)
	}
	if got := wantOK(t, door, `{"do":"list"}`); len(got.Rows) != 0 {
		t.Fatalf("%+v", got.Rows)
	}
}

func TestDoorTorrentsThatAreRefused(t *testing.T) {
	door, _ := testDoor(t)
	for name, c := range map[string]struct{ torrent, why string }{
		"leads out": {torrentOf(t, "film", []string{`..\..\evil.exe`}), "unsafe-name"},
		"broken":    {base64.StdEncoding.EncodeToString([]byte("d4:infod")), codeBadTorrent},
		"no info":   {base64.StdEncoding.EncodeToString([]byte("d4:infoi5ee")), codeBadTorrent},
	} {
		if _, got := lookAtTorrent(t, door, c.torrent); got.State != "failed" || got.Why.Code != c.why {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func magnet(n int) string { return fmt.Sprintf("magnet:?xt=urn:btih:%040x&dn=a", n+1) }

func TestDoorMagnetThatFindsNobody(t *testing.T) {
	door, _ := testDoor(t)
	door.looks.atMost, door.looks.tidy = 500*time.Millisecond, 50*time.Millisecond
	look := wantOK(t, door, `{"do":"look","link":%q}`, magnet(0)).Look
	result := fmt.Sprintf(`{"do":"look-result","look":%q}`, look)
	if got := wantOK(t, door, "%s", result); got.State != "looking" {
		t.Fatalf("%+v", got)
	}
	wantCode(t, codeNotReady, door, `{"do":"download","look":%q,"folder":0}`, look)
	if got := until(t, door, result, func(got reply) bool { return got.State != "looking" }); got.Why == nil || got.Why.Code != codeNobodyFound {
		t.Fatalf("%+v", got)
	}
	wantCode(t, codeNobodyFound, door, `{"do":"download","look":%q,"folder":0}`, look)
	wantOK(t, door, `{"do":"look-stop","look":%q}`, look)
	wantCode(t, codeNoSuchLook, door, `{"do":"look-stop","look":%q}`, look)
	wantCode(t, codeNoSuchLook, door, "%s", result)
}

func TestDoorGivesUpWhenNobodyAsks(t *testing.T) {
	door, _ := testDoor(t)
	door.looks.unasked, door.looks.tidy = 300*time.Millisecond, 50*time.Millisecond
	look := wantOK(t, door, `{"do":"look","link":%q}`, magnet(1)).Look
	door.looks.lock.Lock()
	over := door.looks.open[look].over
	door.looks.lock.Unlock()
	select {
	case <-over:
	case <-time.After(10 * time.Second):
		t.Fatal("it goes on looking")
	}
	wantCode(t, codeNoSuchLook, door, `{"do":"look-result","look":%q}`, look)
}

func TestDoorLimitsHowManyAreLookedAt(t *testing.T) {
	door, _ := testDoor(t)
	var last string
	for i := range maxLooks {
		last = wantOK(t, door, `{"do":"look","link":%q}`, magnet(10+i)).Look
	}
	wantCode(t, codeTooManyLooks, door, `{"do":"look","link":%q}`, magnet(99))
	wantOK(t, door, `{"do":"look-stop","look":%q}`, last)
	wantOK(t, door, `{"do":"look","link":%q}`, magnet(99))
}

func TestDoorUnpacks(t *testing.T) {
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join("..", "download", "testdata", "unpack", "aes.zip"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "مضغوط.zip"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	door, _ := testDoor(t, seed("zip", dir, "مضغوط.zip", base.DownloadStatusDone, 0), seed("bin", dir, "a.bin", base.DownloadStatusDone, 1),
		seed("lost", dir, "lost.zip", base.DownloadStatusDone, 2))
	if got := wantOK(t, door, `{"do":"finished","page":1}`); !rowIn(got, "zip").CanUnpack || rowIn(got, "bin").CanUnpack {
		t.Fatalf("%+v", got.Rows)
	}
	for _, do := range []string{"unpack", "unpack-delete"} {
		wantCode(t, "needs-password", door, `{"do":%q,"id":"zip"}`, do)
		wantCode(t, "wrong-password", door, `{"do":%q,"id":"zip","password":"كلمة"}`, do)
		wantCode(t, "no-archive", door, `{"do":%q,"id":"bin"}`, do)
		wantCode(t, "missing", door, `{"do":%q,"id":"lost"}`, do)
	}
	wantCode(t, codeBadRequest, door, `{"do":"unpack","id":"zip","password":%q}`, strings.Repeat("a", maxPassword+1))
	if _, err := os.Stat(filepath.Join(dir, "مضغوط.zip")); err != nil {
		t.Fatal(err)
	}
}

func TestDoorAfterAllFinish(t *testing.T) {
	door, _ := testDoor(t, seed("paused", t.TempDir(), "p", base.DownloadStatusPause, 0))
	if got := wantOK(t, door, `{"do":"list"}`).After; got.Action != "nothing" || got.Phase != "off" {
		t.Fatalf("%+v", got)
	}
	if !door.afterNow().Can {
		wantCode(t, "unsupported", door, `{"do":"after","action":"sleep"}`)
		return
	}
	if got := wantOK(t, door, `{"do":"after","action":"sleep"}`).After; got.Action != "sleep" || got.Phase != "waiting" || got.Paused != 1 {
		t.Fatalf("%+v", got)
	}
	// Far from its 60 seconds the countdown is cancelled: nothing here touches the PC.
	wantOK(t, door, `{"do":"cancel","id":"paused"}`)
	counting := until(t, door, `{"do":"list"}`, func(got reply) bool { return got.After.Phase == "counting" }).After
	if counting.Seconds < 30 || counting.Seconds > 60 {
		t.Errorf("%+v", counting)
	}
	// Chosen again during the countdown: it counts from the start, for the same downloads.
	time.Sleep(1100 * time.Millisecond)
	if got := wantOK(t, door, `{"do":"after","action":"sleep"}`).After; got.Phase != "counting" || got.Seconds < 59 {
		t.Errorf("chosen again: %+v", got)
	}
	if got := wantOK(t, door, `{"do":"after","action":"nothing"}`).After; got.Action != "nothing" || got.Phase != "off" || got.Seconds != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestDoorActionThatHangsOrBreaks(t *testing.T) {
	door, _ := testDoor(t)
	closing := make(chan struct{})
	hang := make(chan struct{})
	defer close(hang)
	time.AfterFunc(50*time.Millisecond, func() { close(closing) })
	if _, why := door.within("pause", closing, func() (result, *reason) { <-hang; return &done{}, nil }); why == nil || why.Code != codeClosing {
		t.Fatalf("%+v", why)
	}
	if _, why := door.within("pause", nil, func() (result, *reason) { panic(`C:\secret`) }); why == nil || why.Code != codeUnknown {
		t.Fatalf("%+v", why)
	}
	if got := wantOK(t, door, `{"do":"list"}`); got.Finished != 0 {
		t.Fatalf("%+v", got)
	}
}

// Tether is written from the document alone, so it has to name everything.
func TestDoorDocumentIsComplete(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "tether-door.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	for name := range actions {
		if !strings.Contains(doc, `"do":"`+name+`"`) {
			t.Errorf("no example of %q", name)
		}
	}
	for _, part := range []string{`"keep":true`, `"canKeep":true`} {
		if !strings.Contains(doc, part) {
			t.Errorf("no example of %s", part)
		}
	}
	for code, text := range texts {
		if !strings.Contains(doc, "| `"+code+"` | "+text+" |") {
			t.Errorf("the code %q or its sentence is missing", code)
		}
	}
	for _, code := range []download.FailCode{
		download.FailNotFound, download.FailSignIn, download.FailServerBusy, download.FailServer, download.FailRefused,
		download.FailNoConnection, download.FailTimeout, download.FailCertificate, download.FailChanged, download.FailDamaged,
		download.FailDiskFull, download.FailNoAccess, download.FailMissing, download.FailUnsafeName, download.FailBadName, download.FailAlreadyThere,
		download.FailUnsupported, download.FailNeedsPassword, download.FailWrongPassword, download.FailNoArchive,
		download.FailArchiveKept, download.FailNotFinished, download.FailBusy, download.FailUnknown,
	} {
		if because(code).Code != string(code) {
			t.Errorf("%q has no sentence", code)
		}
	}
	for _, code := range []download.StayCode{
		download.StayNoBin, download.StayTooBig, download.StayInUse, download.StayShared, download.StayFinished, download.StayUnsafe,
		download.StayBefore, download.StayOther,
	} {
		if because(code).Code != string(code) {
			t.Errorf("%q has no sentence", code)
		}
	}
}

// More unfinished downloads than one answer holds, and so many removed ones that the first
// changes are forgotten. The answers used to begin again and again and never end.
func TestDoorListEndsAlsoAfterManyRemovals(t *testing.T) {
	table := newTable()
	unfinished := make([]download.DownloadView, 250)
	for i := range unfinished {
		unfinished[i].ID = fmt.Sprint("u", i)
	}
	all := slices.Clone(unfinished)
	for i := range maxGone + 500 {
		all = append(all, download.DownloadView{ID: fmt.Sprint("x", i)})
	}
	table.update(all)
	table.update(unfinished)

	known := map[string]bool{}
	run, since := "", uint64(0)
	for asked := 1; ; asked++ {
		if asked > 5 {
			t.Fatal("it never ends")
		}
		got := table.since(run, since)
		if got.full != (asked == 1) {
			t.Fatalf("answer %d: full %v", asked, got.full)
		}
		for _, view := range got.views {
			known[view.ID] = true
		}
		run, since = table.run, got.counter
		if !got.more {
			break
		}
	}
	if len(known) != len(unfinished) {
		t.Fatalf("told of %d", len(known))
	}
	// And from then on it is quiet, also for somebody who knew all of them before.
	if got := table.since(run, since); got.full || got.more || len(got.views)+len(got.gone) != 0 {
		t.Fatalf("%+v", got)
	}
}

// A caller only says keep after it has seen canKeep, so that is in every list, changed or not.
func TestDoorEveryListSaysThatKeepIsKnown(t *testing.T) {
	door, _ := testDoor(t, seed("one", t.TempDir(), "a.bin", base.DownloadStatusPause, 0))
	first := wantOK(t, door, `{"do":"list"}`)
	if !first.Full || !first.CanKeep {
		t.Fatalf("%+v", first)
	}
	since := fmt.Sprintf(`{"do":"list","run":%q,"since":%d}`, first.Run, first.Counter)
	if same := wantOK(t, door, "%s", since); same.Full || len(same.Rows) != 0 || !same.CanKeep {
		t.Fatalf("%+v", same)
	}
	wantOK(t, door, `{"do":"cancel","id":"one","keep":true}`)
	if empty := wantOK(t, door, "%s", since); empty.Full || !slices.Equal(empty.Gone, []string{"one"}) || !empty.CanKeep {
		t.Fatalf("%+v", empty)
	}
}

func TestDoorCancelWithKeep(t *testing.T) {
	dir := t.TempDir()
	var tasks []*download.Task
	for i, id := range []string{"paused", "failed", "done", "no", "null", "old"} {
		status := base.DownloadStatusPause
		switch id {
		case "failed":
			status = base.DownloadStatusError
		case "done":
			status = base.DownloadStatusDone
		}
		tasks = append(tasks, seed(id, dir, id+".bin", status, i))
	}
	for _, id := range []string{"paused", "failed", "done"} {
		if err := os.WriteFile(filepath.Join(dir, id+".bin"), []byte(id), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	door, _ := testDoor(t, tasks...)

	// Nothing but cancel takes it, and only as true, false or null.
	for _, line := range []string{
		`{"do":"remove","id":"done","keep":true}`, `{"do":"remove-file","id":"done","keep":true}`, `{"do":"list","keep":true}`,
		`{"do":"pause","id":"paused","keep":false}`, `{"do":"go-on","id":"paused","keep":true}`, `{"do":"try-again","id":"failed","keep":true}`,
		`{"do":"cancel","id":"paused","keep":1}`, `{"do":"cancel","id":"paused","keep":"true"}`, `{"do":"cancel","id":"paused","keeps":true}`,
	} {
		wantCode(t, codeBadRequest, door, "%s", line)
	}
	wantCode(t, codeWrongState, door, `{"do":"cancel","id":"done","keep":true}`)
	wantCode(t, codeNoSuch, door, `{"do":"cancel","id":"nope","keep":true}`)

	for _, c := range [][2]string{
		{`{"do":"cancel","n":9,"id":"paused","keep":true}`, `{"v":1,"n":9,"ok":true}`},
		{`{"do":"cancel","n":9,"id":"failed","keep":true}`, `{"v":1,"n":9,"ok":true}`},
		{`{"do":"cancel","n":9,"id":"no","keep":false}`, `{"v":1,"n":9,"ok":true,"moved":0,"stayed":0,"folderStays":false}`},
		{`{"do":"cancel","n":9,"id":"null","keep":null}`, `{"v":1,"n":9,"ok":true,"moved":0,"stayed":0,"folderStays":false}`},
		{`{"do":"cancel","n":9,"id":"old"}`, `{"v":1,"n":9,"ok":true,"moved":0,"stayed":0,"folderStays":false}`},
	} {
		if got := string(door.Answer([]byte(c[0]), nil)); got != c[1]+"\n" {
			t.Errorf("%s: %s", c[0], got)
		}
	}
	for _, id := range []string{"paused", "failed", "done"} {
		if data, err := os.ReadFile(filepath.Join(dir, id+".bin")); err != nil || string(data) != id {
			t.Errorf("%s: %q, %v", id, data, err)
		}
	}
	if got := wantOK(t, door, `{"do":"list"}`); len(got.Rows) != 0 || got.Finished != 1 {
		t.Fatalf("%+v", got)
	}

	// This is how a Gopeed Custom from before keep reads the question. It does nothing.
	older := on(func(*Door, *idAsked) (result, *reason) {
		t.Error("taken for a question without keep")
		return &done{}, nil
	})
	if _, why := older(door, []byte(`{"do":"cancel","id":"done","keep":true}`)); why == nil || why.Code != codeBadRequest {
		t.Fatalf("%+v", why)
	}
}

func TestDoorCancelWithKeepByTwoAtOnce(t *testing.T) {
	dir := t.TempDir()
	var tasks []*download.Task
	for i := range 30 {
		tasks = append(tasks, seed(fmt.Sprint(i), dir, fmt.Sprint(i, ".bin"), base.DownloadStatusPause, i))
	}
	door, _ := testDoor(t, tasks...)
	for i := range tasks {
		answers := make(chan []byte, 2)
		for range 2 {
			go func() { answers <- door.Answer(fmt.Appendf(nil, `{"do":"cancel","id":"%d","keep":true}`, i), nil) }()
		}
		first, second := read(t, <-answers), read(t, <-answers)
		if !first.OK {
			first, second = second, first
		}
		if !first.OK || second.Code != codeNoSuch {
			t.Fatalf("%+v and %+v", first, second)
		}
	}
}

func TestDoorCancelWithKeepWhileItDownloads(t *testing.T) {
	content := bytes.Repeat([]byte("gopeed"), 200_000)
	gate := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(&gated{ResponseWriter: w, r: r, gate: gate}, r, "", dayZero, bytes.NewReader(content))
	}))
	defer shut(server)
	door, dir := testDoor(t)
	id, err := door.engine.CreateDirect(&base.Request{URL: server.URL + "/a.bin"}, &base.Options{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "a.bin")
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if data, _ := os.ReadFile(file); bytes.HasPrefix(data, content[:6000]) {
			break
		}
		if time.Since(start) > 20*time.Second {
			t.Fatal("nothing was downloaded")
		}
	}
	wantOK(t, door, `{"do":"cancel","id":%q,"keep":true}`, id)
	before, err := os.ReadFile(file)
	if err != nil || len(before) != len(content) || !bytes.HasPrefix(before, content[:6000]) {
		t.Fatalf("%d bytes, %v", len(before), err)
	}
	close(gate)
	time.Sleep(300 * time.Millisecond)
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("written to afterwards: %v", err)
	}
	if got := wantOK(t, door, `{"do":"list"}`); len(got.Rows) != 0 {
		t.Fatalf("%+v", got.Rows)
	}
}

// A result is kept only while somebody asks about it: it holds a connection open.
func TestDoorForgetsAResultNobodyAsksAbout(t *testing.T) {
	door, _ := testDoor(t)
	if door.looks.unasked != 2*time.Minute {
		t.Fatalf("kept for %v", door.looks.unasked)
	}
	door.looks.unasked, door.looks.tidy = 500*time.Millisecond, 50*time.Millisecond
	look, got := lookAtTorrent(t, door, torrentOf(t, "film", []string{"a.mkv"}))
	if got.State != "ready" {
		t.Fatalf("%+v", got)
	}
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		door.looks.lock.Lock()
		left := len(door.looks.open)
		door.looks.lock.Unlock()
		if left == 0 {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("it is kept")
		}
	}
	wantCode(t, codeNoSuchLook, door, `{"do":"download","look":%q,"folder":0}`, look)
}

// The torrent finds a file of the same name on the disk. Cancelling leaves it.
func TestDoorCancelledTorrentLeavesAnOldFile(t *testing.T) {
	door, dir := testDoor(t)
	old := filepath.Join(dir, "film", "a.txt")
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("from before, longer than in the torrent"), 0o644); err != nil {
		t.Fatal(err)
	}
	begun := whenBegun(t, door)
	look, _ := lookAtTorrent(t, door, torrentOf(t, "film", []string{"a.txt"}, []string{"b.txt"}))
	id := wantOK(t, door, `{"do":"download","look":%q,"folder":0}`, look).IDs[0]
	begun()
	got := wantOK(t, door, `{"do":"cancel","id":%q}`, id)
	if got.Stayed < 1 || got.Why == nil || got.Why.Code != "there-before" || !got.FolderStays {
		t.Fatalf("%+v, %+v", got, got.Why)
	}
	// While it runs the engine may call it differently.
	if _, err := os.Stat(old); err != nil {
		if _, err := os.Stat(old + ".part"); err != nil {
			t.Fatalf("the old file is gone: %v", err)
		}
	}
}
