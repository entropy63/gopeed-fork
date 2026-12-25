package download

// Added in this fork of Gopeed (25 December 2026): the "Turn off seeding" torrent setting.
// A torrent that has finished stops uploading, and none seeds again after a restart. Upload
// while a torrent is still downloading is left as it is.

import "github.com/GopeedLab/gopeed/pkg/base"

func (d *Downloader) seedingOff() bool {
	var cfg struct {
		SeedOff bool `json:"seedOff"`
	}
	return d.getProtocolConfig("bt", &cfg) && cfg.SeedOff
}

func (t *Task) isUploading() bool {
	t.lock.Lock()
	defer t.lock.Unlock()
	return t.Uploading
}

// markNotUploading records that a task no longer seeds. The caller holds task.lock.
func (d *Downloader) markNotUploading(task *Task) {
	task.statusLock.Lock()
	task.Uploading = false
	if task.Progress != nil {
		task.Progress.UploadSpeed = 0
	}
	snapshot := task.clone()
	task.statusLock.Unlock()
	d.putTaskRecord(task, snapshot)
}

// endSeeding stops a finished torrent's upload when seeding is turned off.
func (d *Downloader) endSeeding(task *Task) {
	if task.Protocol != "bt" || !task.isUploading() || !d.seedingOff() {
		return
	}
	d.stopSeeding(task)
	task.lock.Lock()
	if task.Uploading {
		d.markNotUploading(task)
	}
	task.lock.Unlock()
	d.emit(EventKeyProgress, task)
}

func (d *Downloader) endAllSeeding() {
	for _, task := range d.GetTasks() {
		if d.taskStatus(task) == base.DownloadStatusDone {
			d.endSeeding(task)
		}
	}
}
