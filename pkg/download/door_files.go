package download

// Added in this fork of Gopeed (27 December 2026): removing a download together with its
// files. Only files that are its own, only to the Recycle Bin, and never a folder that holds
// anything else. Gopeed's own "delete with files" deletes for good and is not used here.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/util"
)

var (
	errNoBin     = errors.New("this drive has no Recycle Bin")
	errBinSmall  = errors.New("it is too large for the Recycle Bin")
	errLongPath  = errors.New("its path is too long for the Recycle Bin")
	errNotPlaced = errors.New("a file is not where it belongs")
)

// binTakes is replaced in tests.
var binTakes = platformBinTakes

// recycleRetry is how long a file that was just let go of may still be in use.
const recycleRetry = 3 * time.Second

// StayCode says why files were not moved to the Recycle Bin.
type StayCode string

const (
	StayNoBin    StayCode = "no-bin"     // the drive has none, or it is switched off
	StayTooBig   StayCode = "too-big"    // the bin would delete it for good
	StayInUse    StayCode = "in-use"     // another program holds it, or Windows refused
	StayShared   StayCode = "shared"     // another download in the list has the same file
	StayFinished StayCode = "finished"   // it finished just before it could be cancelled
	StayUnsafe   StayCode = "wrong-name" // a name leads out of the folder
	// StayBefore: a torrent found the files on the disk, so somebody else put them there.
	StayBefore StayCode = "there-before"
	// StayOther: the file does not have the size the download had, so it was replaced or changed.
	StayOther StayCode = "other-file"
)

// Removed tells what became of the files.
type Removed struct {
	Binned int      // files that are in the Recycle Bin now
	Stayed int      // files that are still there
	Why    StayCode // why, for the first one that stayed
	// FolderStayed: the download has a folder of its own, and that is still there, or may be.
	FolderStayed bool
}

func (r *Removed) stay(files int, why StayCode) {
	r.Stayed += files
	if r.Why == "" {
		r.Why = why
	}
}

// ownFiles are the files a download has, or could have, written.
type ownFiles struct {
	folder string // its own folder, empty for a single file
	files  []ownFile
}

type ownFile struct {
	path string
	// index is the number of the file in the download.
	index int
	// size is what it has when it is finished, or -1 if that is not known for certain.
	size int64
}

// takeOff stops a finished (or, with finished false, an unfinished) download and takes it off the
// list. Its files are left alone; for keepParts see deleteTasks.
func (d *Downloader) takeOff(id string, finished, keepParts bool) (*Task, error) {
	task := d.GetTask(id)
	if id == "" || task == nil {
		return nil, ErrTaskNotFound
	}
	if (d.taskStatus(task) == base.DownloadStatusDone) != finished {
		return nil, ErrWrongState
	}
	if view := task.view(); view.Unpacking() {
		return nil, ErrUnpackBusy
	}
	// Somebody else may be deleting the same one. Only one of them goes on to the files.
	taken, err := d.deleteTasks(&TaskFilter{IDs: []string{id}}, false, keepParts)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(taken, task) {
		return nil, ErrTaskNotFound
	}
	return task, nil
}

// RemoveKeepingFiles takes an unfinished download off the list. Everything it has written stays
// where it is, under the name it has.
func (d *Downloader) RemoveKeepingFiles(id string) error {
	_, err := d.takeOff(id, false, true)
	return err
}

// tidyKeptParts does for a download that has not run since the program started what Close does for
// the others: what only the engine can use goes from the parts that stay. The task itself is not
// touched, and if this fails, a small file is left behind.
func (d *Downloader) tidyKeptParts(task *Task) {
	if task.fetcherManager == nil {
		return
	}
	if _, ok := task.fetcherManager.Build().(fetcher.PartsKeeper); !ok {
		return // restoring some of the others changes the metadata, which others may be reading
	}
	saved, restore := task.fetcherManager.Restore()
	if saved == nil {
		return
	}
	if there, err := d.storage.Get(bucketSave, task.ID, saved); err != nil || !there {
		return
	}
	restored := restore(task.Meta, saved)
	if keeper, ok := restored.(fetcher.PartsKeeper); ok {
		keeper.KeepParts()
		if err := restored.Close(); err != nil {
			d.Logger.Warn().Err(err).Msgf("tidy the parts of a removed download failed, task id: %s", task.ID)
		}
	}
}

// RemoveWithFiles takes a finished (or, with finished false, an unfinished) download off the
// list and moves its files to the Recycle Bin.
func (d *Downloader) RemoveWithFiles(id string, finished bool) (*Removed, error) {
	task, err := d.takeOff(id, finished, false)
	if err != nil {
		return nil, err
	}

	// From here on nothing of this download starts again, so its names are final.
	// Before its first start it has no files, and its metadata may still be written to by the
	// look for its content, which only just hears that it is over.
	task.statusLock.Lock()
	snapshot := &Task{
		Protocol: task.Protocol, Status: task.Status,
		NeedsPreparation: task.NeedsPreparation, FilesBefore: slices.Clone(task.FilesBefore),
	}
	if !task.NeedsPreparation {
		snapshot.Meta = util.DeepClone(task.Meta)
	}
	task.statusLock.Unlock()
	removed := &Removed{}
	own, err := filesOf(snapshot)
	if err != nil {
		removed.stay(1, StayUnsafe)
		// Its folder may be there, so only one that is surely gone is called gone.
		removed.FolderStayed = snapshot.Meta.Res.Name != "" && (own.folder == "" || pathTaken(own.folder))
		return removed, nil
	}
	if !finished && snapshot.Status == base.DownloadStatusDone {
		there := 0
		for _, file := range own.files {
			if pathTaken(file.path) {
				there++
			}
		}
		removed.stay(there, StayFinished)
	} else {
		d.recycleOwn(own, removed, notOurs(snapshot, finished))
		if task.group != nil {
			d.removeLeftGroupFolder(task.group)
		}
	}
	removed.FolderStayed = own.folder != "" && pathTaken(own.folder)
	return removed, nil
}

// notOurs tells why a file that has the name of one of the download's is not its own, or is
// empty if nothing speaks against it.
func notOurs(task *Task, finished bool) func(ownFile, fs.FileInfo) StayCode {
	before := map[int]bool{}
	if !finished {
		for _, index := range task.FilesBefore {
			before[index] = true
		}
	}
	return func(file ownFile, info fs.FileInfo) StayCode {
		if before[file.index] {
			return StayBefore
		}
		if finished && file.size >= 0 && info.Size() != file.size {
			return StayOther
		}
		return ""
	}
}

// filesBefore lists the files of a torrent that are on the disk before it writes anything.
// Other downloads get a name that is not taken. The task has its final names.
func filesBefore(task *Task) []int {
	own, _ := filesOf(task)
	var before []int
	for _, file := range own.files {
		if pathTaken(file.path) && !slices.Contains(before, file.index) {
			before = append(before, file.index)
		}
	}
	return before
}

// removeLeftGroupFolder removes the folder of a group once its last download is gone and
// nothing but empty folders is in it.
func (d *Downloader) removeLeftGroupFolder(group *TaskGroup) {
	d.lock.Lock()
	defer d.lock.Unlock()
	for _, other := range d.groups {
		if other.ID == group.ID || pathKey(other.Path) == pathKey(group.Path) {
			return
		}
	}
	removeEmptyGroupDirectories(group.Path)
}

// filesOf lists the files of a download by its names. It does not look at the disk. With an
// error it still lists those whose names are in order.
func filesOf(task *Task) (*ownFiles, error) {
	own := &ownFiles{}
	meta := task.Meta
	// Before its first start a download has written nothing, and has no final name: a file
	// that is called the same belongs to somebody else.
	if meta == nil || meta.Res == nil || meta.Opts == nil || len(meta.Res.Files) == 0 || task.NeedsPreparation {
		return own, nil
	}
	wrong := meta.CheckNames()
	root := filepath.Clean(meta.Opts.Path)
	if !filepath.IsAbs(root) {
		return own, errNotPlaced
	}
	torrent := task.Protocol == "bt"
	// Video streams (HLS) and ed2k only estimate a size, or give it in another place.
	sure := torrent || task.Protocol == "http" || task.Protocol == "ftp"
	add := func(path string, index int, size int64) {
		inside, err := filepath.Rel(root, path)
		if err != nil || inside == "." || !filepath.IsLocal(inside) {
			if wrong == nil {
				wrong = errNotPlaced
			}
			return
		}
		own.files = append(own.files, ownFile{path, index, size})
	}
	sizeOf := func(file *base.FileInfo) int64 {
		// 0 can also mean that the server never told.
		if !sure || file.Size <= 0 {
			return -1
		}
		return file.Size
	}
	if meta.Res.Name == "" && !torrent {
		add(filepath.Clean(meta.SingleFilepath()), 0, sizeOf(meta.Res.Files[0]))
		return own, wrong
	}
	home := root
	if meta.Res.Name != "" {
		// A torrent is stored under its own name, whatever the download is called.
		own.folder = filepath.Join(root, meta.Res.Name)
		if !torrent {
			own.folder = filepath.Clean(meta.FolderPath())
		}
		home = own.folder
	}
	selected := selectedFiles(meta)
	for i, file := range meta.Res.Files {
		path := filepath.Join(home, file.Path, file.Name)
		if selected(i) {
			add(path, i, sizeOf(file))
		}
		// A piece of a torrent can reach into a file that nobody asked for.
		if torrent {
			add(path+".part", i, -1)
		}
	}
	return own, wrong
}

// pathKey is the same for two paths that name the same file. It compares names only: a file
// that is reached by a junction, a mapped drive or a short name (PROGRA~1) as well counts as
// two files.
func pathKey(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS != "windows" {
		return path
	}
	// Windows ignores the case, and dots and spaces at the end of a name.
	volume := filepath.VolumeName(path)
	parts := strings.Split(path[len(volume):], `\`)
	for i, part := range parts {
		parts[i] = strings.TrimRight(part, ". ")
	}
	return strings.ToLower(volume + strings.Join(parts, `\`))
}

// recycleOwn moves the files to the bin, and their folder if nothing else is in it.
// Files that notOurs has a reason against stay.
func (d *Downloader) recycleOwn(own *ownFiles, removed *Removed, notOurs func(ownFile, fs.FileInfo) StayCode) {
	others := map[string]bool{}
	d.lock.Lock()
	tasks := append([]*Task(nil), d.tasks...)
	d.lock.Unlock()
	for _, task := range tasks {
		other := &Task{Protocol: task.Protocol}
		task.statusLock.Lock()
		other.NeedsPreparation = task.NeedsPreparation
		if !task.NeedsPreparation && task.Meta != nil {
			other.Meta = &fetcher.FetcherMeta{Res: task.Meta.Res, Opts: task.Meta.Opts}
		}
		task.statusLock.Unlock()
		// One wrong name in it does not make its other files free to take.
		theirs, _ := filesOf(other)
		for _, file := range theirs.files {
			others[pathKey(file.path)] = true
		}
	}

	var files []string
	var total int64
	mine := map[string]bool{}
	for _, file := range own.files {
		path := file.path
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if others[pathKey(path)] {
			removed.stay(1, StayShared)
			continue
		}
		if why := notOurs(file, info); why != "" {
			removed.stay(1, why)
			continue
		}
		mine[pathKey(path)] = true
		files = append(files, path)
		total += info.Size()
	}
	if len(files) > 0 {
		// All at once: the bin makes room for a file by deleting what came before it.
		if err := binTakes(files[0], total); err != nil {
			removed.stay(len(files), stayCode(err))
			return
		}
	}

	patience := time.Now().Add(recycleRetry)
	if own.folder != "" && len(files) > 0 && onlyOwn(own, mine) {
		if recycleWithRetry(own.folder, patience) == nil {
			removed.Binned = len(files)
			return
		}
	}
	for _, path := range files {
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			removed.Binned++ // it went with an attempt to move the folder
			continue
		}
		if err := recycleWithRetry(path, patience); err != nil {
			removed.stay(1, stayCode(err))
			continue
		}
		removed.Binned++
	}
	for _, dir := range own.folders() {
		if info, err := os.Lstat(dir); err == nil && info.IsDir() {
			os.Remove(dir) // does nothing to a folder that is not empty
		}
	}
}

func stayCode(err error) StayCode {
	switch {
	case errors.Is(err, errBinSmall):
		return StayTooBig
	case errors.Is(err, errNoBin), errors.Is(err, errLongPath):
		return StayNoBin
	}
	return StayInUse
}

// recycleWithRetry gives Windows a moment to let go of a file that was just closed.
func recycleWithRetry(path string, patience time.Time) error {
	for ; ; time.Sleep(250 * time.Millisecond) {
		err := recycleFile(path)
		if err == nil || stayCode(err) != StayInUse || time.Now().After(patience) {
			return err
		}
	}
}

// folders lists the folders the files belong in, the deepest first, the download's own last.
func (own *ownFiles) folders() []string {
	if own.folder == "" {
		return nil
	}
	top := len(pathKey(own.folder))
	seen := map[string]bool{}
	var folders []string
	for _, file := range own.files {
		for dir := filepath.Dir(file.path); len(pathKey(dir)) >= top && !seen[pathKey(dir)]; dir = filepath.Dir(dir) {
			seen[pathKey(dir)] = true
			folders = append(folders, dir)
		}
	}
	slices.SortStableFunc(folders, func(a, b string) int { return len(b) - len(a) })
	return folders
}

// onlyOwn reports whether a folder holds these files, the folders they are in, and nothing
// else: no other file, no empty folder of somebody else and no link.
func onlyOwn(own *ownFiles, mine map[string]bool) bool {
	needed := map[string]bool{}
	for _, dir := range own.folders() {
		needed[pathKey(dir)] = true
	}
	err := filepath.WalkDir(own.folder, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch kind := entry.Type(); {
		case kind.IsDir():
			if needed[pathKey(path)] {
				return nil
			}
		case kind.IsRegular():
			if mine[pathKey(path)] {
				return nil
			}
		}
		return errNotPlaced
	})
	return err == nil
}
