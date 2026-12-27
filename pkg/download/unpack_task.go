package download

// Added in this fork of Gopeed (25 December 2026): "Unpack" and "Unpack and delete" for
// finished downloads, torrents included.

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
)

var (
	ErrUnpackNoArchive = errors.New("there is no archive in this download")
	ErrUnpackBusy      = errors.New("this download is already being unpacked")
)

type UnpackRequest struct {
	IDs      []string `json:"ids"`
	Delete   bool     `json:"delete"`
	Password string   `json:"password"`
}

type unpackJob struct {
	first  string
	owners []*Task
}

func (d *Downloader) reportUnpack(task *Task) unpackProgress {
	return func(done, total int) {
		if total > 0 {
			task.setUnpackPercent(done * 100 / total)
			d.emit(EventKeyProgress, task)
		}
	}
}

func (d *Downloader) handleUnpacked(task *Task, result *unpackResult, err error, deleteAfter bool) {
	var volumes []string
	kept := ""
	if result != nil {
		if result.KeepReason == "" {
			volumes = result.Volumes
		} else {
			kept = result.KeepReason
		}
	}
	d.handleExtractionResult(task, err, volumes, deleteAfter)
	if err == nil && deleteAfter && kept != "" {
		d.setUnpackState(task, ExtractStatusDone, 100, kept, FailArchiveKept)
	}
}

// files is taskFiles for a download that others may be changing. One that is being prepared
// for its first start right now has none yet.
func (t *Task) files() []string {
	free := t.lock.TryLock() // its holder may wait for a server
	if free {
		defer t.lock.Unlock()
	}
	t.statusLock.Lock()
	defer t.statusLock.Unlock()
	if !free && t.NeedsPreparation {
		return nil
	}
	return taskFiles(t)
}

// taskFiles lists the files a download was asked for.
func taskFiles(task *Task) []string {
	meta := task.Meta
	if meta == nil || meta.Res == nil || meta.Opts == nil || len(meta.Res.Files) == 0 {
		return nil
	}
	if meta.Res.Name == "" {
		return []string{filepath.Clean(meta.SingleFilepath())}
	}
	var files []string
	for i, file := range meta.Res.Files {
		if len(meta.Opts.SelectFiles) == 0 || slices.Contains(meta.Opts.SelectFiles, i) {
			files = append(files, filepath.Join(meta.FolderPath(), file.Path, file.Name))
		}
	}
	return files
}

// Unpack queues the archives of the given downloads and returns how many there are. Anything
// that would fail straight away (still downloading, no password) is reported now.
func (d *Downloader) Unpack(req *UnpackRequest) (int, error) {
	ids := d.expandGroupTaskIDs(req.IDs)
	if len(ids) == 0 {
		return 0, ErrTaskNotFound
	}
	unfinished := map[string]bool{}
	for _, task := range d.GetTasks() {
		if d.taskStatus(task) != base.DownloadStatusDone {
			for _, file := range task.files() {
				unfinished[file] = true
			}
		}
	}

	var jobs []*unpackJob
	byFirst := map[string]*unpackJob{}
	for _, id := range ids {
		task := d.GetTask(id)
		if task == nil {
			return 0, ErrTaskNotFound
		}
		if d.taskStatus(task) != base.DownloadStatusDone {
			return 0, fmt.Errorf("%q has not finished downloading", task.Name())
		}
		if task.isUnpacking() {
			return 0, ErrUnpackBusy
		}
		for _, file := range task.files() {
			first, ok := firstVolume(file)
			if !ok {
				continue
			}
			job := byFirst[first]
			if job == nil {
				job = &unpackJob{first: first}
				byFirst[first] = job
				jobs = append(jobs, job)
			}
			if !slices.Contains(job.owners, task) {
				job.owners = append(job.owners, task)
			}
		}
	}
	if len(jobs) == 0 {
		return 0, ErrUnpackNoArchive
	}

	for _, job := range jobs {
		for _, volume := range volumesByName(job.first) {
			if unfinished[volume] {
				return 0, fmt.Errorf("%s has not finished downloading", filepath.Base(volume))
			}
		}
		if !pathTaken(job.first) {
			return 0, fmt.Errorf("%s is missing", filepath.Base(job.first))
		}
		if err := checkPassword(job.first, req.Password); err != nil {
			return 0, err
		}
	}

	var owners []*Task
	for _, job := range jobs {
		for _, task := range job.owners {
			if !slices.Contains(owners, task) {
				owners = append(owners, task)
			}
		}
	}
	if !d.claimUnpack(owners...) {
		return 0, ErrUnpackBusy
	}

	job := NewExtractionJob("unpack:"+owners[0].ID, func() {
		d.runUnpack(jobs, owners, req.Delete, req.Password)
	})
	go GetExtractionQueue().Enqueue(job)
	return len(jobs), nil
}

// claimUnpack marks downloads as waiting to be unpacked, all of them or, if one of them is
// being unpacked already, none. Of two who ask at the same time only one gets them.
func (d *Downloader) claimUnpack(tasks ...*Task) bool {
	claimed := func() bool {
		d.unpackLock.Lock()
		defer d.unpackLock.Unlock()
		if slices.ContainsFunc(tasks, (*Task).isUnpacking) {
			return false
		}
		for _, task := range tasks {
			task.statusLock.Lock()
			task.Progress.ExtractStatus = ExtractStatusQueued
			task.statusLock.Unlock()
		}
		return true
	}()
	if claimed {
		for _, task := range tasks {
			d.setUnpackState(task, ExtractStatusQueued, 0, "", "")
		}
	}
	return claimed
}

func (t *Task) isUnpacking() bool {
	t.statusLock.Lock()
	defer t.statusLock.Unlock()
	return t.Progress.ExtractStatus == ExtractStatusQueued || t.Progress.ExtractStatus == ExtractStatusExtracting
}

func (t *Task) setUnpackPercent(percent int) {
	t.statusLock.Lock()
	t.Progress.ExtractProgress = percent
	t.statusLock.Unlock()
}

func (d *Downloader) setUnpackState(task *Task, status ExtractStatus, progress int, message string, code FailCode) {
	d.changeProgress(task, func(p *Progress) {
		p.ExtractStatus = status
		p.ExtractProgress = progress
		p.ExtractMessage = message
		p.ExtractCode = code
	})
}

// changeProgress changes what others may be reading, then tells and stores it.
func (d *Downloader) changeProgress(task *Task, change func(*Progress)) {
	snapshot := func() *Task {
		task.statusLock.Lock()
		defer task.statusLock.Unlock()
		change(task.Progress)
		return task.clone()
	}()
	d.emit(EventKeyProgress, task)
	d.putTaskRecord(task, snapshot)
}

func (d *Downloader) runUnpack(jobs []*unpackJob, owners []*Task, deleteAfter bool, password string) {
	failed := map[*Task]string{}
	codes := map[*Task]FailCode{}
	kept := map[*Task]string{}
	for i, job := range jobs {
		for _, task := range job.owners {
			d.setUnpackState(task, ExtractStatusExtracting, i*100/len(jobs), "", "")
		}
		result, err := unpackArchive(job.first, password, func(done, total int) {
			if total <= 0 {
				return
			}
			percent := (i*100 + done*100/total) / len(jobs)
			for _, task := range job.owners {
				task.setUnpackPercent(percent)
				d.emit(EventKeyProgress, task)
			}
		})
		reason := ""
		if err != nil {
			d.Logger.Error().Err(err).Msgf("unpack failed: %s", job.first)
			reason = filepath.Base(job.first) + ": " + err.Error()
		} else if deleteAfter {
			if reason = result.KeepReason; reason == "" {
				for _, task := range job.owners {
					d.stopSeeding(task)
				}
				reason = removeArchive(result.Volumes)
			}
		}
		if reason == "" {
			continue
		}
		for _, task := range job.owners {
			if err != nil {
				failed[task] = reason
				codes[task] = CodeOfUnpack(err)
			} else {
				kept[task] = reason
			}
		}
	}
	for _, task := range owners {
		if message, ok := failed[task]; ok {
			d.setUnpackState(task, ExtractStatusError, 0, message, codes[task])
		} else if message, ok := kept[task]; ok {
			d.setUnpackState(task, ExtractStatusDone, 100, message, FailArchiveKept)
		} else {
			d.setUnpackState(task, ExtractStatusDone, 100, "", "")
		}
	}
}

// stopSeeding lets go of a finished torrent's files, as reaching the seed ratio would.
func (d *Downloader) stopSeeding(task *Task) {
	task.lock.Lock()
	running, uploading := task.fetcher, task.Uploading
	task.lock.Unlock()
	if !uploading || running == nil {
		return
	}
	if err := running.Close(); err != nil {
		d.Logger.Warn().Err(err).Msgf("stop seeding failed, task id: %s", task.ID)
		return
	}
	// The upload watcher clears the flag; give it a moment so the files are free.
	for i := 0; i < 50 && task.isUploading(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
}
