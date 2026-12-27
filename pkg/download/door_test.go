package download

// Added in this fork of Gopeed (27 December 2026).

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/util"
)

// A download that is moved up from the queue must not stay in it: it would start once more
// after a later pause.
func TestDoorGoOnTakesItOutOfTheQueue(t *testing.T) {
	d := NewDownloader(&DownloaderConfig{
		StorageDir: t.TempDir(), TempDir: t.TempDir(),
		FetchManagers: []fetcher.FetcherManager{&generationTestManager{holdOpen: true}},
	})
	if err := d.Setup(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	cfg, err := d.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxRunning = 1
	if err := d.PutConfig(cfg); err != nil {
		t.Fatal(err)
	}
	add := func(url string) string {
		t.Helper()
		id, err := d.CreateDirect(&base.Request{URL: url}, &base.Options{Path: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := add("generation://first")
	waitForStatus(t, d, first, base.DownloadStatusRunning)
	second := add("generation://second")
	waitForStatus(t, d, second, base.DownloadStatusWait)

	if err := d.GoOn(second); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, d, second, base.DownloadStatusRunning)
	waitForStatus(t, d, first, base.DownloadStatusWait)
	d.lock.Lock()
	defer d.lock.Unlock()
	if len(d.waitTasks) != 1 || d.waitTasks[0].ID != first {
		t.Fatalf("%d in the queue", len(d.waitTasks))
	}
}

func TestDoorStopUploading(t *testing.T) {
	d := newUnpackTestDownloader(t)
	task := torrentTask(d, "bt", t.TempDir(), "Pack", nil, "a.mkv")
	changeTask(task, func() {
		task.Uploading = true
		task.Progress.UploadSpeed = 5
	})
	if view, _ := d.View("bt"); !view.Uploading || view.UpSpeed != 5 || !view.Torrent {
		t.Fatalf("%+v", view)
	}
	if err := d.StopUploading("bt"); err != nil {
		t.Fatal(err)
	}
	if view, _ := d.View("bt"); view.Uploading || view.UpSpeed != 0 || view.Status != base.DownloadStatusDone {
		t.Fatalf("%+v", view)
	}
	if err := d.StopUploading("nope"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatal(err)
	}
}

// Gopeed's window does not know the switch, so saving its settings must not turn it on again.
func TestDoorSwitchIsKept(t *testing.T) {
	d := newUnpackTestDownloader(t)
	if !d.DoorOn() {
		t.Fatal("off although nobody switched it off")
	}
	calls := 0
	d.OnDoorChange(func() { calls++ })
	for _, value := range []*bool{util.Ptr(false), nil} {
		cfg, err := d.GetConfig()
		if err != nil {
			t.Fatal(err)
		}
		cfg.TetherDoor = value
		if err := d.PutConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if d.DoorOn() {
			t.Fatal("on")
		}
	}
	if calls != 2 {
		t.Fatalf("told %d times", calls)
	}
}

// slowManager makes downloads that hang while they look for their content ("slow" in the
// address), or break in one of two places.
type slowManager struct {
	*generationTestManager
	begun chan struct{}
	gate  chan struct{}
}

type slowFetcher struct {
	*generationTestFetcher
	manager *slowManager
}

func (m *slowManager) Build() fetcher.Fetcher {
	return &slowFetcher{&generationTestFetcher{manager: m.generationTestManager, meta: &fetcher.FetcherMeta{}}, m}
}

func (f *slowFetcher) Resolve(req *base.Request) error {
	if strings.Contains(req.URL, "slow") {
		f.manager.begun <- struct{}{}
		<-f.manager.gate
	}
	if strings.Contains(req.URL, "breaks-looking") {
		panic("looking")
	}
	return f.generationTestFetcher.Resolve(req)
}

func (f *slowFetcher) Start() error {
	if strings.Contains(f.Meta().Req.URL, "breaks-starting") {
		panic("starting")
	}
	return f.generationTestFetcher.Start()
}

// oneAtATime returns an engine that runs one download at a time, and what opens the gate.
func oneAtATime(t *testing.T) (*Downloader, *slowManager, func()) {
	t.Helper()
	manager := &slowManager{&generationTestManager{holdOpen: true}, make(chan struct{}, 8), make(chan struct{})}
	d := NewDownloader(&DownloaderConfig{
		Storage: NewMemStorage(), StorageDir: t.TempDir(), TempDir: t.TempDir(),
		FetchManagers: []fetcher.FetcherManager{manager},
	})
	if err := d.Setup(); err != nil {
		t.Fatal(err)
	}
	d.lock.Lock()
	d.cfg.MaxRunning = 1
	d.lock.Unlock()
	open := sync.OnceFunc(func() { close(manager.gate) })
	t.Cleanup(func() {
		open()
		d.Close()
	})
	return d, manager, open
}

func addTest(t *testing.T, d *Downloader, url string) string {
	t.Helper()
	id, err := d.CreateDirect(&base.Request{URL: "generation://" + url}, &base.Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// soon fails if something takes longer than ten seconds, instead of hanging.
func soon(t *testing.T, what string, run func() error) {
	t.Helper()
	over := make(chan error, 1)
	go func() { over <- run() }()
	select {
	case err := <-over:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s hangs", what)
	}
}

func countRunning(d *Downloader) int {
	n := 0
	for _, view := range d.Views() {
		if view.Status == base.DownloadStatusRunning {
			n++
		}
	}
	return n
}

// A download that waits for its server holds its lock for as long as that takes. Going on
// with another one must not wait for it, and must not lift the limit for the rest.
func TestDoorGoOnBesideADownloadThatIsStarting(t *testing.T) {
	d, manager, open := oneAtATime(t)
	slow := addTest(t, d, "slow")
	select {
	case <-manager.begun:
	case <-time.After(10 * time.Second):
		t.Fatal("it never began")
	}
	second := addTest(t, d, "second")
	waitForStatus(t, d, second, base.DownloadStatusWait)
	soon(t, "going on", func() error { return d.GoOn(second) })
	soon(t, "looking at the list", func() error { d.Views(); return nil })
	waitForStatus(t, d, second, base.DownloadStatusRunning)
	if view, _ := d.View(slow); view.Status != base.DownloadStatusRunning {
		t.Fatalf("the one that is starting: %q", view.Status)
	}

	// Two run now, one more than allowed. Nothing else may start.
	third := addTest(t, d, "third")
	d.notifyRunning()
	open()
	time.Sleep(300 * time.Millisecond)
	if view, _ := d.View(third); view.Status != base.DownloadStatusWait || countRunning(d) != 2 {
		t.Fatalf("%q, %d run", view.Status, countRunning(d))
	}
	soon(t, "pausing", func() error { return d.Pause(&TaskFilter{IDs: []string{second}}) })
	time.Sleep(200 * time.Millisecond)
	if n := countRunning(d); n != 1 {
		t.Fatalf("%d run", n)
	}
	soon(t, "pausing", func() error { return d.Pause(&TaskFilter{IDs: []string{slow}}) })
	waitForStatus(t, d, third, base.DownloadStatusRunning)
}

func TestDoorTwoGoOnAtOnceTakeOnePlace(t *testing.T) {
	d, _, _ := oneAtATime(t)
	ids := []string{addTest(t, d, "a"), addTest(t, d, "b"), addTest(t, d, "c")}
	for round := range 30 {
		for _, id := range ids {
			if err := d.Pause(&TaskFilter{IDs: []string{id}}); err != nil && !errors.Is(err, ErrTaskNotFound) {
				t.Fatal(err)
			}
		}
		time.Sleep(20 * time.Millisecond) // pausing asks for the next one to start
		if n := countRunning(d); n != 0 {
			t.Fatalf("round %d: %d run although all are paused", round, n)
		}
		results := make(chan error, 2)
		for _, id := range ids[:2] {
			go func() { results <- d.GoOn(id) }()
		}
		for range 2 {
			soon(t, "going on", func() error { return <-results })
		}
		if n := countRunning(d); n != 1 {
			t.Fatalf("round %d: %d run", round, n)
		}
		d.lock.Lock()
		waiting := len(d.waitTasks)
		d.lock.Unlock()
		if waiting != 1 {
			t.Fatalf("round %d: %d wait", round, waiting)
		}
	}
}

// Whatever breaks while a download starts fails that download, not the program, and leaves
// nothing locked.
func TestDoorABrokenStartFailsOnlyThatDownload(t *testing.T) {
	d, _, _ := oneAtATime(t)
	for _, url := range []string{"breaks-looking", "breaks-starting"} {
		id := addTest(t, d, url)
		if view := waitForStatus(t, d, id, base.DownloadStatusError); view.Fail != FailUnknown {
			t.Errorf("%s: %q", url, view.Fail)
		}
		soon(t, "removing", func() error {
			_, err := d.RemoveWithFiles(id, false)
			return err
		})
	}
	waitForStatus(t, d, addTest(t, d, "good"), base.DownloadStatusRunning)
}

func TestDoorADamagedTorrentFailsOnlyThatDownload(t *testing.T) {
	d := newUnpackTestDownloader(t)
	id, err := d.CreateDirect(&base.Request{URL: "data:application/x-bittorrent;base64,ZDQ6aW5mb2Q="}, &base.Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if view := waitForStatus(t, d, id, base.DownloadStatusError); view.Fail != FailDamaged {
		t.Fatalf("%q", view.Fail)
	}
}

// Showing a download must neither wait for the one that changes it nor read what is being
// changed. The race detector sees the second.
func TestDoorViewWhileTheMetadataChanges(t *testing.T) {
	d := newUnpackTestDownloader(t)
	task := doneTask(d, "one", t.TempDir(), "", nil, "first.bin")
	changeTask(task, func() {
		task.Status = base.DownloadStatusRunning
		task.Meta.Res.Size = 7
	})
	if view, _ := d.View("one"); view.Name != "first.bin" || view.Size != 7 {
		t.Fatalf("%+v", view)
	}
	task.lock.Lock()
	changing := make(chan struct{})
	go func() {
		defer close(changing)
		for i := range 200 {
			task.Meta.Res = &base.Resource{Size: int64(i), Files: []*base.FileInfo{{Name: "second.bin"}}}
		}
	}()
	for range 200 {
		if view, _ := d.View("one"); view.Name != "first.bin" || view.Size != 7 {
			t.Fatalf("%+v", view)
		}
	}
	<-changing
	task.lock.Unlock()
	if view, _ := d.View("one"); view.Name != "second.bin" || view.Size != 199 {
		t.Fatalf("%+v", view)
	}
}

// The settings are saved in Gopeed's window while links are looked at and downloads start.
// The race detector sees whether anything reads them while they change.
func TestDoorSettingsChangeWhileDownloadsStart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.bin", time.Time{}, strings.NewReader("content"))
	}))
	defer server.Close()
	d := newUnpackTestDownloader(t)
	quickRetries(t, d)
	enough, over := make(chan struct{}), make(chan error, 1)
	go func() {
		for n := 0; ; n++ {
			select {
			case <-enough:
				over <- nil
				return
			default:
			}
			cfg, err := d.GetConfig()
			if err == nil {
				cfg.MaxRunning = 3 + n%2
				err = d.PutConfig(cfg)
			}
			if err != nil {
				over <- err
				return
			}
		}
	}()
	dir := t.TempDir()
	var ids []string
	for i := range 10 {
		found, err := d.LookWithID(fmt.Sprint("look", i), &base.Request{URL: fmt.Sprintf("%s/%d.bin", server.URL, i)})
		if err != nil {
			t.Fatal(err)
		}
		created, _, err := d.CreateFrom(found, dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, created...)
	}
	for _, id := range ids {
		waitForStatus(t, d, id, base.DownloadStatusDone)
	}
	close(enough)
	if err := <-over; err != nil {
		t.Fatal(err)
	}
}

// Downloads are removed while "when all finish" goes through the list.
func TestDoorListIsReadWhileDownloadsAreRemoved(t *testing.T) {
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	const count = 100
	for i := range count {
		doneTask(d, fmt.Sprint("one", i), dir, "", nil, "a.bin")
	}
	over := make(chan struct{})
	go func() {
		defer close(over)
		for i := range count {
			if err := d.Delete(&TaskFilter{IDs: []string{fmt.Sprint("one", i)}}, false); err != nil {
				t.Error(err)
			}
		}
	}()
	for {
		if busy, _ := d.downloadsBusy(); busy {
			t.Error("busy although all are finished")
		}
		select {
		case <-over:
			if n := len(d.GetTasks()); n != 0 {
				t.Fatalf("%d are left", n)
			}
			return
		default:
		}
	}
}

// Two phones press "unpack" at once: the archive is unpacked once.
func TestDoorUnpackedByTwoAtOnce(t *testing.T) {
	d := newUnpackTestDownloader(t)
	// Until the gate opens nothing is unpacked, so the second is never simply later.
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	defer open()
	closed := make(chan struct{})
	go GetExtractionQueue().Enqueue(NewExtractionJob("gate", func() {
		close(closed)
		<-gate
	}))
	select {
	case <-closed:
	case <-time.After(20 * time.Second):
		t.Fatal("an unpacking of another test goes on for ever")
	}
	var tasks []*Task
	for i := range 20 {
		dir := t.TempDir()
		makeZip(t, filepath.Join(dir, "a.zip"), "a.txt")
		task := doneTask(d, fmt.Sprint("zip", i), dir, "", nil, "a.zip")
		tasks = append(tasks, task)
		results := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := d.Unpack(&UnpackRequest{IDs: []string{task.ID}})
				results <- err
			}()
		}
		first, second := <-results, <-results
		if first != nil {
			first, second = second, first
		}
		if first != nil || !errors.Is(second, ErrUnpackBusy) {
			t.Fatalf("%v and %v", first, second)
		}
	}
	open()
	for _, task := range tasks {
		for start := time.Now(); task.isUnpacking(); time.Sleep(10 * time.Millisecond) {
			if time.Since(start) > 20*time.Second {
				t.Fatal("it is never unpacked")
			}
		}
	}
}

// The last part of an archive arrives just when somebody presses "unpack".
func TestDoorAutomaticUnpackingLeavesWhatIsUnpackedByHand(t *testing.T) {
	d := newUnpackTestDownloader(t)
	dir := t.TempDir()
	task := doneTask(d, "part", dir, "", nil, "a.7z.001")
	file := filepath.Join(dir, "a.7z.001")
	name := GetMultiPartArchiveBaseName(file)
	if !d.claimUnpack(task) {
		t.Fatal("nobody else unpacks it")
	}
	if d.tryClaimMultiPartExtraction(task, name) {
		t.Fatal("it is unpacked twice")
	}
	d.enqueueMultiPartExtraction(task, file, getArchivePartInfo(file), nil)
	if view, _ := d.View("part"); view.Unpack != ExtractStatusQueued {
		t.Fatalf("it is called %q while it waits to be unpacked", view.Unpack)
	}
	d.setUnpackState(task, ExtractStatusDone, 100, "", "")
	if !d.tryClaimMultiPartExtraction(task, name) {
		t.Fatal("the archive can never be unpacked again")
	}
}

func TestDoorADownloadWithoutFilesHasAName(t *testing.T) {
	task := newUnpackTestTask("empty", t.TempDir(), "", nil)
	if name := task.Name(); name != "unknown" {
		t.Fatalf("called %q", name)
	}
	if copied := task.snapshot(); copied.ID != "empty" {
		t.Fatalf("not copied: %+v", copied)
	}
}

type breaksWhenSaved struct{}

func (breaksWhenSaved) MarshalJSON() ([]byte, error) { panic("this cannot be saved") }

// A download that breaks while it is prepared fails alone. With its lock still held, the next
// look at the list would stand still, and everything else with it.
func TestDoorABrokenPreparationHoldsNoLock(t *testing.T) {
	d := newUnpackTestDownloader(t)
	task := newUnpackTestTask("broken", t.TempDir(), "", nil, "a.bin")
	task.Meta.Req.Extra = breaksWhenSaved{}
	task.fetcherManager = &generationTestManager{}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("it did not break")
			}
		}()
		_ = d.prepareTask(task)
	}()
	if !task.statusLock.TryLock() {
		t.Fatal("the lock is still held")
	}
	task.statusLock.Unlock()
}

// An extension can find files of which some cannot be downloaded at all.
func TestDoorSaysHowManyFilesAreMissing(t *testing.T) {
	d, _, _ := oneAtATime(t)
	found := &ResolveResult{Res: &base.Resource{Name: "Album", Files: []*base.FileInfo{
		{Name: "a.bin", Req: &base.Request{URL: "generation://a"}},
		{Name: "b.bin", Req: &base.Request{URL: "nobody-knows-this://b"}},
		{Name: "c.bin", Req: &base.Request{URL: "generation://c"}},
	}}}
	ids, missing, err := d.CreateFrom(found, t.TempDir(), nil)
	if err != nil || len(ids) != 2 || missing != 1 {
		t.Fatalf("%d, %d missing, %v", len(ids), missing, err)
	}
}

// Looking from the door writes nothing to the disk; Gopeed's own window still fetches ahead.
func TestDoorLookLeavesNoFile(t *testing.T) {
	content := strings.Repeat("gopeed", 50_000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.bin", time.Time{}, strings.NewReader(content))
	}))
	defer server.Close()
	temp, dir := t.TempDir(), t.TempDir()
	d := NewDownloader(&DownloaderConfig{StorageDir: t.TempDir(), TempDir: temp})
	if err := d.Setup(); err != nil {
		t.Fatal(err)
	}
	defer d.Clear()
	fetched := func() bool {
		var names []string
		filepath.WalkDir(temp, func(path string, entry os.DirEntry, err error) error {
			names = append(names, filepath.Base(path))
			return nil
		})
		return slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(name, "gopeed-prefetch-") })
	}
	found, err := d.LookWithID("quiet", &base.Request{URL: server.URL + "/a.bin"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if fetched() {
		t.Fatal("looking fetched something")
	}
	ids, _, err := d.CreateFrom(found, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, d, ids[0], base.DownloadStatusDone)
	if data, err := os.ReadFile(filepath.Join(dir, "a.bin")); err != nil || string(data) != content {
		t.Fatalf("%d bytes, %v", len(data), err)
	}

	if _, err := d.ResolveWithID("window", &base.Request{URL: server.URL + "/a.bin"}); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !fetched(); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("the window's own look does not fetch ahead any more")
		}
	}
	if err := d.ReleaseResolve("window"); err != nil {
		t.Fatal(err)
	}
}
