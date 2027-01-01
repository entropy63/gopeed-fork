package door

// Added in this fork of Gopeed (27 December 2026): the actions on downloads.

import (
	"errors"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/download"
)

const (
	// Longer than this nobody waits for an answer; the action itself goes on.
	usualLimit  = 20 * time.Second
	removeLimit = 60 * time.Second // the Recycle Bin can be slow

	readsAtOnce = 4
	worksAtOnce = 12
)

// Door answers what comes in by the pipe.
type Door struct {
	engine *download.Downloader
	looks  *looks

	listing sync.Mutex
	table   *table

	reads, works chan struct{} // one place for each answer being worked out
}

func New(engine *download.Downloader) *Door {
	return &Door{
		engine: engine,
		looks:  newLooks(engine),
		table:  newTable(),
		reads:  make(chan struct{}, readsAtOnce),
		works:  make(chan struct{}, worksAtOnce),
	}
}

// within runs an action in the background, so that one that hangs holds up nobody for long.
func (door *Door) within(do string, closing <-chan struct{}, run func() (result, *reason)) (result, *reason) {
	places, limit := door.works, usualLimit
	switch do {
	case "list", "finished", "look-result":
		places = door.reads
	case "remove-file", "cancel":
		limit = removeLimit
	}
	patience := time.NewTimer(limit)
	defer patience.Stop()
	select {
	case places <- struct{}{}:
	case <-closing:
		return nil, because(codeClosing)
	case <-patience.C:
		return nil, because(codeBusy)
	}
	type outcome struct {
		got     result
		refused *reason
	}
	finished := make(chan outcome, 1)
	go func() {
		defer func() { <-places }()
		defer func() {
			if broken := recover(); broken != nil {
				door.engine.Logger.Error().Msgf("door: %s failed: %v\n%s", do, broken, debug.Stack())
				finished <- outcome{nil, because(codeUnknown)}
			}
		}()
		got, refused := run()
		finished <- outcome{got, refused}
	}()
	select {
	case out := <-finished:
		return out.got, out.refused
	case <-closing:
		return nil, because(codeClosing)
	case <-patience.C:
		return nil, because(codeStillWorking)
	}
}

// row is one download in an answer.
type row struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	State     string     `json:"state"`
	Size      int64      `json:"size,omitempty"`
	Done      int64      `json:"done"`
	Speed     int64      `json:"speed,omitempty"`
	Files     int        `json:"files,omitempty"`
	Torrent   bool       `json:"torrent,omitempty"`
	Uploading bool       `json:"uploading,omitempty"`
	UpSpeed   int64      `json:"upSpeed,omitempty"`
	CanUnpack bool       `json:"canUnpack,omitempty"`
	Unpack    *unpacking `json:"unpack,omitempty"`
	Why       *reason    `json:"why,omitempty"`
	Added     int64      `json:"added"`
	Finished  int64      `json:"finished,omitempty"`
}

type unpacking struct {
	State   string  `json:"state"`
	Percent int     `json:"percent"`
	Why     *reason `json:"why,omitempty"`
}

func rowOf(view *download.DownloadView) *row {
	out := &row{
		ID:        view.ID,
		Name:      shown(view.Name),
		Size:      view.Size,
		Done:      view.Done,
		Speed:     view.Speed,
		Files:     view.Files,
		Torrent:   view.Torrent,
		Uploading: view.Uploading,
		UpSpeed:   view.UpSpeed,
		CanUnpack: view.CanUnpack,
		Added:     view.CreatedAt.UnixMilli(),
	}
	switch view.Status {
	case base.DownloadStatusRunning:
		out.State = "downloading"
	case base.DownloadStatusPause:
		out.State = "paused"
	case base.DownloadStatusError:
		out.State = "failed"
		out.Why = because(view.Fail)
	case base.DownloadStatusDone:
		out.State = "finished"
		if !view.DoneAt.IsZero() {
			out.Finished = view.DoneAt.UnixMilli()
		}
	default:
		out.State = "waiting"
	}
	if view.Unpack != download.ExtractStatusNone {
		out.Unpack = &unpacking{Percent: min(max(view.Percent, 0), 100)}
		switch view.Unpack {
		case download.ExtractStatusDone:
			out.Unpack.State = "done"
		case download.ExtractStatusError:
			out.Unpack.State = "failed"
		case download.ExtractStatusExtracting:
			out.Unpack.State = "running"
		default:
			out.Unpack.State = "waiting"
		}
		if view.UnpackWhy != "" {
			out.Unpack.Why = because(view.UnpackWhy)
		}
	}
	return out
}

func rowsOf(views []download.DownloadView) []*row {
	rows := make([]*row, 0, len(views))
	for i := range views {
		rows = append(rows, rowOf(&views[i]))
	}
	return rows
}

type afterState struct {
	Can     bool   `json:"can"`
	Action  string `json:"action"`
	Phase   string `json:"phase"`
	Seconds int    `json:"seconds"`
	Paused  int    `json:"paused"`
	Failed  bool   `json:"failed"`
}

func (door *Door) afterNow() afterState {
	status := door.engine.AfterStatus()
	action := string(status.Action)
	if status.Action == download.AfterNone {
		action = "nothing"
	}
	return afterState{
		Can: status.Supported, Action: action, Phase: status.Phase, Seconds: status.SecondsLeft,
		Paused: status.Paused, Failed: status.Error != "",
	}
}

type listAsked struct {
	question
	Run   string `json:"run"`
	Since uint64 `json:"since"`
}

type listed struct {
	answer
	// CanKeep is always true. Whoever sees it knows that cancel understands keep.
	CanKeep  bool       `json:"canKeep"`
	Run      string     `json:"run"`
	Counter  uint64     `json:"counter"`
	Full     bool       `json:"full"`
	More     bool       `json:"more"`
	Rows     []*row     `json:"rows"`
	Gone     []string   `json:"gone"`
	Finished int        `json:"finished"`
	After    afterState `json:"after"`
}

func (door *Door) list(asked *listAsked) (result, *reason) {
	door.listing.Lock()
	defer door.listing.Unlock()
	views := door.engine.Views()
	door.table.update(views)
	found := door.table.since(asked.Run, asked.Since)
	out := &listed{
		CanKeep: true, Run: door.table.run, Counter: found.counter, Full: found.full, More: found.more,
		Rows: rowsOf(found.views), Gone: found.gone, After: door.afterNow(),
	}
	if out.Gone == nil {
		out.Gone = []string{}
	}
	for i := range views {
		if views[i].Status == base.DownloadStatusDone {
			out.Finished++
		}
	}
	return out, nil
}

type finishedAsked struct {
	question
	Page int `json:"page"`
}

type finishedPage struct {
	answer
	Page  int    `json:"page"`
	Pages int    `json:"pages"`
	Count int    `json:"count"`
	Rows  []*row `json:"rows"`
}

func (door *Door) finished(asked *finishedAsked) (result, *reason) {
	if asked.Page < 1 {
		return nil, because(codeBadRequest)
	}
	var views []download.DownloadView
	for _, view := range door.engine.Views() {
		if view.Status == base.DownloadStatusDone {
			views = append(views, view)
		}
	}
	slices.SortStableFunc(views, func(a, b download.DownloadView) int {
		if order := b.DoneAt.Compare(a.DoneAt); order != 0 {
			return order
		}
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	page, pages := pageOf(views, asked.Page, rowsPerPage)
	return &finishedPage{Page: asked.Page, Pages: pages, Count: len(views), Rows: rowsOf(page)}, nil
}

// pageOf returns one page, counted from 1, and how many there are. There is always a first.
func pageOf[T any](all []T, page, size int) ([]T, int) {
	pages := max(1, (len(all)+size-1)/size)
	if page > pages {
		return nil, pages
	}
	start := (page - 1) * size
	return all[start:min(len(all), start+size)], pages
}

type idAsked struct {
	question
	ID string `json:"id"`
}

type changed struct {
	answer
	Row *row `json:"row"`
}

// now returns how the download looks after an action.
func (door *Door) now(id string) (result, *reason) {
	view, there := door.engine.View(id)
	if !there {
		return nil, because(codeNoSuch)
	}
	return &changed{Row: rowOf(&view)}, nil
}

// failed answers an error of the engine. The state may have changed since it was looked at.
func failed(err error) *reason {
	switch {
	case errors.Is(err, download.ErrTaskNotFound), errors.Is(err, download.ErrWrongState):
		return because(codeWrongState)
	case errors.Is(err, download.ErrUnpackBusy):
		return because(codeBusy)
	}
	return because(download.CodeOf(err))
}

func (door *Door) pause(asked *idAsked) (result, *reason) {
	view, there := door.engine.View(asked.ID)
	if !there {
		return nil, because(codeNoSuch)
	}
	var err error
	switch view.Status {
	case base.DownloadStatusPause:
	case base.DownloadStatusError:
		return nil, because(codeWrongState)
	case base.DownloadStatusDone:
		if !view.Uploading {
			return nil, because(codeWrongState)
		}
		err = door.engine.StopUploading(asked.ID)
	default:
		err = door.pauseRunning(asked.ID)
	}
	if err != nil {
		return nil, failed(err)
	}
	return door.now(asked.ID)
}

// pauseRunning does not wait for what comes after the pause itself: a magnet link that is
// still looking for its content only stops once it has found it.
func (door *Door) pauseRunning(id string) error {
	over := make(chan error, 1)
	go func() { over <- door.engine.Pause(&download.TaskFilter{IDs: []string{id}}) }()
	look := time.NewTicker(time.Second)
	defer look.Stop()
	for {
		select {
		case err := <-over:
			return err
		case <-look.C:
			if view, there := door.engine.View(id); !there || view.Status == base.DownloadStatusPause {
				return nil
			}
		}
	}
}

func (door *Door) goOn(asked *idAsked) (result, *reason) {
	return door.run(asked.ID, func(status base.Status) bool { return status != base.DownloadStatusError })
}

func (door *Door) tryAgain(asked *idAsked) (result, *reason) {
	return door.run(asked.ID, func(status base.Status) bool { return status == base.DownloadStatusError })
}

func (door *Door) run(id string, allowed func(base.Status) bool) (result, *reason) {
	view, there := door.engine.View(id)
	if !there {
		return nil, because(codeNoSuch)
	}
	if view.Status != base.DownloadStatusRunning { // it was pressed twice
		if view.Status == base.DownloadStatusDone || !allowed(view.Status) {
			return nil, because(codeWrongState)
		}
		if err := door.engine.GoOn(id); err != nil {
			return nil, failed(err)
		}
	}
	return door.now(id)
}

func (door *Door) remove(asked *idAsked) (result, *reason) {
	view, there := door.engine.View(asked.ID)
	switch {
	case !there:
		return nil, because(codeNoSuch)
	case view.Status != base.DownloadStatusDone:
		return nil, because(codeWrongState)
	case view.Unpacking():
		return nil, because(codeBusy)
	}
	if err := door.engine.Delete(&download.TaskFilter{IDs: []string{asked.ID}}, false); err != nil {
		return nil, failed(err)
	}
	return &done{}, nil
}

type removed struct {
	answer
	Moved       int     `json:"moved"`
	Stayed      int     `json:"stayed"`
	Why         *reason `json:"why,omitempty"`
	FolderStays bool    `json:"folderStays"`
}

func (door *Door) removeFile(asked *idAsked) (result, *reason) { return door.recycle(asked.ID, true) }

type cancelAsked struct {
	idAsked
	Keep bool `json:"keep"`
}

func (door *Door) cancel(asked *cancelAsked) (result, *reason) {
	if !asked.Keep {
		return door.recycle(asked.ID, false)
	}
	if _, there := door.engine.View(asked.ID); !there {
		return nil, because(codeNoSuch)
	}
	err := door.engine.RemoveKeepingFiles(asked.ID)
	if errors.Is(err, download.ErrTaskNotFound) { // somebody else was quicker
		return nil, because(codeNoSuch)
	}
	if err != nil {
		return nil, failed(err)
	}
	return &done{}, nil
}

func (door *Door) recycle(id string, finished bool) (result, *reason) {
	if _, there := door.engine.View(id); !there {
		return nil, because(codeNoSuch)
	}
	files, err := door.engine.RemoveWithFiles(id, finished)
	if errors.Is(err, download.ErrTaskNotFound) {
		return nil, because(codeNoSuch)
	}
	if err != nil {
		return nil, failed(err)
	}
	out := &removed{Moved: files.Binned, Stayed: files.Stayed, FolderStays: files.FolderStayed}
	if files.Why != "" {
		out.Why = because(files.Why)
	}
	return out, nil
}

type unpackAsked struct {
	question
	ID       string `json:"id"`
	Password string `json:"password"`
}

func (door *Door) unpack(asked *unpackAsked) (result, *reason) { return door.extract(asked, false) }

func (door *Door) unpackDelete(asked *unpackAsked) (result, *reason) {
	return door.extract(asked, true)
}

func (door *Door) extract(asked *unpackAsked, deleteAfter bool) (result, *reason) {
	view, there := door.engine.View(asked.ID)
	switch {
	case !there:
		return nil, because(codeNoSuch)
	case len(asked.Password) > maxPassword:
		return nil, because(codeBadRequest)
	case view.Status != base.DownloadStatusDone:
		return nil, because(codeWrongState)
	}
	_, err := door.engine.Unpack(&download.UnpackRequest{
		IDs: []string{asked.ID}, Delete: deleteAfter, Password: asked.Password,
	})
	if errors.Is(err, download.ErrTaskNotFound) {
		return nil, because(codeNoSuch)
	}
	if err != nil {
		return nil, because(download.CodeOfUnpack(err))
	}
	return door.now(asked.ID)
}

type afterAsked struct {
	question
	Action string `json:"action"`
}

type afterAnswer struct {
	answer
	After afterState `json:"after"`
}

func (door *Door) after(asked *afterAsked) (result, *reason) {
	action, known := map[string]download.AfterAction{
		"nothing": download.AfterNone, "sleep": download.AfterSleep, "shutdown": download.AfterShutDown,
	}[asked.Action]
	if !known {
		return nil, because(codeBadRequest)
	}
	if err := door.engine.SetAfter(action); err != nil {
		return nil, because(download.FailUnsupported)
	}
	return &afterAnswer{After: door.afterNow()}, nil
}
