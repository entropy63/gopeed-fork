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
)

// Removed tells what became of the files.
type Removed struct {
	Binned int      // files that are in the Recycle Bin now
	Stayed int      // files that are still there
	Why    StayCode // why, for the first one that stayed
	// FolderStayed: the download's folder holds something else, so it is still there.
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
	files  []string
}

// RemoveWithFiles takes a finished (or, with finished false, an unfinished) download off the
// list and moves its files to the Recycle Bin.
func (d *Downloader) RemoveWithFiles(id string, finished bool) (*Removed, error) {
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
	if err := d.Delete(&TaskFilter{IDs: []string{id}}, false); err != nil {
		return nil, err
	}

	// From here on nothing of this download starts again, so its names are final.
	task.statusLock.Lock()
	snapshot := task.clone()
	task.statusLock.Unlock()
	removed := &Removed{}
	own, err := filesOf(snapshot)
	if err != nil {
		removed.stay(1, StayUnsafe)
		return removed, nil
	}
	if !finished && snapshot.Status == base.DownloadStatusDone {
		there := 0
		for _, path := range own.files {
			if pathTaken(path) {
				there++
			}
		}
		removed.stay(there, StayFinished)
		return removed, nil
	}
	d.recycleOwn(own, removed)
	if task.group != nil {
		d.removeLeftGroupFolder(task.group)
	}
	return removed, nil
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

// filesOf lists the files of a download by its names. It does not look at the disk.
func filesOf(task *Task) (*ownFiles, error) {
	own := &ownFiles{}
	meta := task.Meta
	// Before its first start a download has written nothing, and has no final name: a file
	// that is called the same belongs to somebody else.
	if meta == nil || meta.Res == nil || meta.Opts == nil || len(meta.Res.Files) == 0 || task.NeedsPreparation {
		return own, nil
	}
	if err := meta.CheckNames(); err != nil {
		return nil, err
	}
	root := filepath.Clean(meta.Opts.Path)
	if !filepath.IsAbs(root) {
		return nil, errNotPlaced
	}
	torrent := task.Protocol == "bt"
	add := func(path string) error {
		inside, err := filepath.Rel(root, path)
		if err != nil || inside == "." || !filepath.IsLocal(inside) {
			return errNotPlaced
		}
		own.files = append(own.files, path)
		return nil
	}
	if meta.Res.Name == "" && !torrent {
		return own, add(filepath.Clean(meta.SingleFilepath()))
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
			if err := add(path); err != nil {
				return nil, err
			}
		}
		// A piece of a torrent can reach into a file that nobody asked for.
		if torrent {
			if err := add(path + ".part"); err != nil {
				return nil, err
			}
		}
	}
	return own, nil
}

// pathKey is the same for two paths that name the same file.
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
func (d *Downloader) recycleOwn(own *ownFiles, removed *Removed) {
	others := map[string]bool{}
	d.lock.Lock()
	tasks := append([]*Task(nil), d.tasks...)
	d.lock.Unlock()
	for _, task := range tasks {
		other := &Task{Protocol: task.Protocol}
		task.statusLock.Lock()
		other.NeedsPreparation = task.NeedsPreparation
		if task.Meta != nil {
			other.Meta = &fetcher.FetcherMeta{Res: task.Meta.Res, Opts: task.Meta.Opts}
		}
		task.statusLock.Unlock()
		if theirs, err := filesOf(other); err == nil {
			for _, path := range theirs.files {
				others[pathKey(path)] = true
			}
		}
	}

	var files []string
	var total int64
	mine := map[string]bool{}
	for _, path := range own.files {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if others[pathKey(path)] {
			removed.stay(1, StayShared)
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
	if own.folder == "" {
		return
	}
	for _, dir := range own.folders() {
		if info, err := os.Lstat(dir); err == nil && info.IsDir() {
			os.Remove(dir) // does nothing to a folder that is not empty
		}
	}
	if _, err := os.Lstat(own.folder); err == nil {
		removed.FolderStayed = true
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
	for _, path := range own.files {
		for dir := filepath.Dir(path); len(pathKey(dir)) >= top && !seen[pathKey(dir)]; dir = filepath.Dir(dir) {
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
