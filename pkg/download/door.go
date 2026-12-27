package download

// Added in this fork of Gopeed (27 December 2026): what the narrow door for Tether (pkg/door)
// may see and do. A DownloadView holds no path and no address, so none can leave by it.

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/util"
)

// ErrWrongState is the answer when a download is not in a state that allows the action.
var ErrWrongState = errors.New("this download is not in a state that allows it")

// DownloadView is one download as the door shows it.
type DownloadView struct {
	ID        string
	Name      string
	Status    base.Status
	Torrent   bool
	Files     int   // how many files were asked for, 0 while unknown
	Size      int64 // 0 while unknown
	Done      int64
	Speed     int64
	Uploading bool // finished, and still giving to others
	UpSpeed   int64
	Fail      FailCode
	Unpack    ExtractStatus
	Percent   int // of unpacking
	UnpackWhy FailCode
	CanUnpack bool
	CreatedAt time.Time
	DoneAt    time.Time // zero if it never finished
}

// Unpacking reports whether an unpacking waits or runs.
func (v *DownloadView) Unpacking() bool {
	return v.Unpack == ExtractStatusQueued || v.Unpack == ExtractStatusExtracting
}

// Views returns all downloads, oldest first.
func (d *Downloader) Views() []DownloadView {
	d.lock.Lock()
	tasks := slices.Clone(d.tasks)
	d.lock.Unlock()
	views := make([]DownloadView, 0, len(tasks))
	for _, task := range tasks {
		views = append(views, task.view())
	}
	return views
}

// View returns the download with exactly this ID. The ID of a group is not one.
func (d *Downloader) View(id string) (DownloadView, bool) {
	task := d.GetTask(id)
	if id == "" || task == nil {
		return DownloadView{}, false
	}
	return task.view(), true
}

// view takes only the lock that nobody holds for long. The other one is held while a
// download waits for its server.
func (t *Task) view() DownloadView {
	t.statusLock.Lock()
	defer t.statusLock.Unlock()
	view := DownloadView{
		ID:        t.ID,
		Name:      t.viewName(),
		Status:    t.Status,
		Torrent:   t.Protocol == "bt",
		CreatedAt: t.CreatedAt,
	}
	if t.Status == base.DownloadStatusError {
		view.Fail = t.FailCode
		if view.Fail == "" {
			view.Fail = FailUnknown
		}
	}
	finished := t.Status == base.DownloadStatusDone
	if finished && t.DoneAt != nil {
		view.DoneAt = *t.DoneAt
	}
	if t.Meta != nil && t.Meta.Res != nil {
		view.Size = max(0, t.Meta.Res.Size)
		view.Files = len(t.Meta.Res.Files)
		if t.Meta.Opts != nil && len(t.Meta.Opts.SelectFiles) > 0 {
			view.Files = len(t.Meta.Opts.SelectFiles)
		}
	}
	if t.Progress != nil {
		view.Done = max(0, t.Progress.Downloaded)
		if t.Status == base.DownloadStatusRunning {
			view.Speed = max(0, t.Progress.Speed)
		}
		if finished {
			view.Uploading = t.Uploading
			if t.Uploading {
				view.UpSpeed = max(0, t.Progress.UploadSpeed)
			}
			view.Unpack = t.Progress.ExtractStatus
			view.Percent = t.Progress.ExtractProgress
			view.UnpackWhy = t.Progress.ExtractCode
			if view.UnpackWhy == "" && view.Unpack == ExtractStatusError {
				view.UnpackWhy = FailUnknown
			}
		}
	}
	if finished {
		if t.unpackable == nil {
			t.unpackable = util.Ptr(hasArchive(t.Meta))
		}
		view.CanUnpack = *t.unpackable
	}
	return view
}

// viewName is Name for the outside: it never holds a folder, and is empty while unknown.
func (t *Task) viewName() string {
	name := ""
	switch {
	case t.Meta == nil:
	case t.Meta.Opts != nil && t.Meta.Opts.Name != "":
		name = t.Meta.Opts.Name
	case t.Meta.Res != nil && t.Meta.Res.Name != "":
		name = t.Meta.Res.Name
	case t.Meta.Res != nil && len(t.Meta.Res.Files) > 0:
		name = t.Meta.Res.Files[0].Name
	case t.fetcherManager != nil && t.Meta.Req != nil:
		name = t.fetcherManager.ParseName(t.Meta.Req.URL)
	}
	return PlainName(name)
}

// PlainName shows a name the way it ends up on the disk: slashes do not make folders of it.
func PlainName(name string) string {
	return strings.NewReplacer("/", "_", `\`, "_").Replace(name)
}

// selectedFiles tells whether the file with a number was asked for.
func selectedFiles(meta *fetcher.FetcherMeta) func(int) bool {
	if meta.Opts == nil || len(meta.Opts.SelectFiles) == 0 {
		return func(int) bool { return true }
	}
	chosen := make(map[int]bool, len(meta.Opts.SelectFiles))
	for _, index := range meta.Opts.SelectFiles {
		chosen[index] = true
	}
	return func(index int) bool { return chosen[index] }
}

// hasArchive looks at the names only, never at the disk.
func hasArchive(meta *fetcher.FetcherMeta) bool {
	if meta == nil || meta.Res == nil {
		return false
	}
	selected := selectedFiles(meta)
	for i, file := range meta.Res.Files {
		if !selected(i) {
			continue
		}
		name := file.Name
		if len(meta.Res.Files) == 1 && meta.Res.Name == "" && meta.Opts != nil && meta.Opts.Name != "" {
			name = meta.Opts.Name
		}
		if rarPartName.MatchString(name) || rarOldPart.MatchString(name) || numberPart.MatchString(name) || isArchiveFile(name) {
			return true
		}
	}
	return false
}

// StopUploading ends the upload of a finished torrent for good, as reaching the seed ratio does.
func (d *Downloader) StopUploading(id string) error {
	task := d.GetTask(id)
	if task == nil {
		return ErrTaskNotFound
	}
	if d.taskStatus(task) != base.DownloadStatusDone {
		return ErrWrongState
	}
	d.stopSeeding(task)
	task.lock.Lock()
	if task.Uploading {
		d.markNotUploading(task)
	}
	task.lock.Unlock()
	d.emit(EventKeyProgress, task)
	return nil
}

// GoOn lets one paused, waiting or failed download run. If too many run already, one of
// those waits for its turn.
func (d *Downloader) GoOn(id string) error {
	if d.GetTask(id) == nil {
		return ErrTaskNotFound
	}
	// Continue leaves a waiting download in the queue as well, which would start it a
	// second time after a later pause.
	d.lock.Lock()
	queued := slices.IndexFunc(d.waitTasks, func(task *Task) bool { return task.ID == id })
	var waiting *Task
	if queued >= 0 {
		waiting = d.waitTasks[queued]
		d.waitTasks = slices.Delete(slices.Clone(d.waitTasks), queued, queued+1)
	}
	d.lock.Unlock()
	err := d.Continue(&TaskFilter{IDs: []string{id}})
	if err != nil && waiting != nil && d.taskStatus(waiting) == base.DownloadStatusWait {
		d.lock.Lock()
		d.waitTasks = append([]*Task{waiting}, d.waitTasks...)
		d.lock.Unlock()
	}
	return err
}

// recentFolders is how many folders besides the default one are offered.
const recentFolders = 5

// DownloadFolders returns the default download folder, then the last used other ones.
func (d *Downloader) DownloadFolders() []string {
	var folders []string
	seen := map[string]bool{}
	add := func(dir string) {
		dir = util.ReplacePathPlaceholders(strings.TrimSpace(dir))
		if !filepath.IsAbs(dir) || !d.isDownloadPathAllowed(dir) {
			return
		}
		dir = filepath.Clean(dir)
		if key := pathKey(dir); !seen[key] {
			seen[key] = true
			folders = append(folders, dir)
		}
	}
	if cfg, err := d.GetConfig(); err == nil {
		add(cfg.DownloadDir)
	}
	room := recentFolders + len(folders)
	d.lock.Lock()
	tasks := slices.Clone(d.tasks)
	d.lock.Unlock()
	for i := len(tasks) - 1; i >= 0 && len(folders) < room; i-- {
		task := tasks[i]
		dir := ""
		task.statusLock.Lock()
		if task.group != nil {
			dir = filepath.Dir(task.group.Path)
		} else if !task.NeedsPreparation && task.ParentID == "" && task.Meta != nil && task.Meta.Opts != nil {
			dir = task.Meta.Opts.Path
		}
		task.statusLock.Unlock()
		add(dir)
	}
	return folders
}

// CreateFrom downloads what ResolveWithID found: into dir, and of its files those with these
// numbers (all if nil). It returns the IDs of the new downloads.
func (d *Downloader) CreateFrom(found *ResolveResult, dir string, files []int) ([]string, error) {
	if found == nil || found.Res == nil || len(found.Res.Files) == 0 {
		return nil, errors.New("nothing was found to download")
	}
	if files == nil {
		files = make([]int, len(found.Res.Files))
		for i := range files {
			files[i] = i
		}
	}
	if len(files) == 0 {
		return nil, errors.New("no file was chosen")
	}
	for _, index := range files {
		if index < 0 || index >= len(found.Res.Files) {
			return nil, errors.New("there is no file with this number")
		}
	}
	if found.ID != "" {
		id, err := d.CreateWithOptions(found.ID, &base.Options{Path: dir, SelectFiles: files, SkipAutoCategorize: true})
		if id == "" {
			return nil, err
		}
		return []string{id}, nil
	}

	// An extension found it: each file has its own address and becomes its own download,
	// several of them in a folder of their own, as in Gopeed's window.
	batch := &base.CreateTaskBatch{Opts: &base.Options{Path: dir, SkipAutoCategorize: true}}
	folder := strings.TrimSpace(found.Res.Name)
	if folder != "" && len(found.Res.Files) > 1 {
		batch.Group = true
		batch.GroupName = strings.TrimRight(util.SafeFilename(folder), ". ")
	} else if folder != "" {
		dir = filepath.Join(dir, util.SafeFilename(folder))
	}
	for _, index := range files {
		file := found.Res.Files[index]
		if file.Req == nil {
			return nil, errors.New("a file has no address")
		}
		sub, ok := safeRelative(file.Path)
		if !ok {
			return nil, fetcher.ErrUnsafeName
		}
		batch.Reqs = append(batch.Reqs, &base.CreateTaskBatchItem{
			Req: file.Req,
			Opts: &base.Options{
				Name:               util.SafeFilename(file.Name),
				Path:               filepath.Join(dir, sub),
				SkipAutoCategorize: true,
				Size:               max(0, file.Size),
			},
		})
	}
	result, err := d.CreateDirectBatchWithResult(batch)
	if err != nil {
		return nil, err
	}
	return result.TaskIDs, nil
}

// DoorOn reports whether the settings allow the door. Unless switched off it is open.
func (d *Downloader) DoorOn() bool {
	d.configLock.RLock()
	defer d.configLock.RUnlock()
	return !d.closed.Load() && (d.cfg.TetherDoor == nil || *d.cfg.TetherDoor)
}

// OnDoorChange calls changed after every change of the settings, so that a door that was
// switched off closes at once. Nil ends it.
func (d *Downloader) OnDoorChange(changed func()) {
	if changed == nil {
		d.doorChanged.Store(nil)
		return
	}
	d.doorChanged.Store(&changed)
}
