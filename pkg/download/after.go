package download

// Added in this fork of Gopeed (25 December 2026): "sleep or shut down when all downloads
// finish". One time only, with a countdown that can be cancelled. Downloading, queued, paused
// and unpacking hold it up; failed and seeding do not. The choice is not saved, so restarting
// Gopeed switches it off.

import (
	"errors"
	"sync"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
)

type AfterAction string

const (
	AfterNone     AfterAction = ""
	AfterSleep    AfterAction = "sleep"
	AfterShutDown AfterAction = "shutdown"
)

const (
	// afterSettle leaves room for what a finished download starts, such as unpacking.
	afterSettle = 5 * time.Second
	// afterCountdown is the time there is to cancel.
	afterCountdown = 60 * time.Second
	// A longer silence than this between two looks means the PC slept or stalled.
	afterGap = 10 * time.Second
)

var (
	ErrAfterUnsupported = errors.New("sleep and shut down are only available on Windows")
	ErrAfterAction      = errors.New(`action must be "sleep", "shutdown" or empty`)
)

// AfterStatus is what the window, or a phone, shows.
type AfterStatus struct {
	Supported bool        `json:"supported"`
	Action    AfterAction `json:"action"`
	// Phase is "off", "waiting" or "counting".
	Phase       string `json:"phase"`
	SecondsLeft int    `json:"secondsLeft"`
	// Paused is how many paused downloads are holding it up.
	Paused int `json:"paused"`
	// Error says why the last sleep or shut down did not happen.
	Error string `json:"error,omitempty"`
}

// afterWait holds the rules, without the PC.
type afterWait struct {
	action    AfterAction
	seenBusy  bool // only downloads that were seen unfinished can be seen to finish
	idleSince time.Time
	deadline  time.Time
	lastTick  time.Time
}

// tick is called about once a second. A returned action is to be carried out now.
func (w *afterWait) tick(now time.Time, busy bool) AfterAction {
	if w.action == AfterNone {
		return AfterNone
	}
	gap := !w.lastTick.IsZero() && (now.Sub(w.lastTick) > afterGap || now.Before(w.lastTick))
	w.lastTick = now
	if gap {
		// Waking up must never be followed at once by going back to sleep.
		if !w.deadline.IsZero() {
			*w = afterWait{}
			return AfterNone
		}
		w.idleSince = time.Time{}
		w.seenBusy = false
	}
	if busy {
		w.seenBusy = true
		w.idleSince = time.Time{}
		w.deadline = time.Time{}
		return AfterNone
	}
	if !w.seenBusy {
		return AfterNone
	}
	if w.idleSince.IsZero() {
		w.idleSince = now
	}
	switch {
	case now.Sub(w.idleSince) < afterSettle:
	case w.deadline.IsZero():
		w.deadline = now.Add(afterCountdown)
	case !now.Before(w.deadline):
		action := w.action
		*w = afterWait{}
		return action
	}
	return AfterNone
}

// next is what a new choice starts with. Another action while a countdown was about to run,
// or ran, still belongs to the same downloads: it gets the whole countdown again, instead of
// waiting for downloads that are over already.
func (w *afterWait) next(action AfterAction) afterWait {
	if action == AfterNone || w.action == AfterNone {
		return afterWait{action: action}
	}
	return afterWait{action: action, seenBusy: w.seenBusy, idleSince: w.idleSince}
}

type afterState struct {
	lock    sync.Mutex
	wait    afterWait
	running bool // the ticking goroutine exists
	failed  string
}

// downloadsBusy says whether anything holds up sleep or shut down, and how many paused
// downloads there are.
func (d *Downloader) downloadsBusy() (busy bool, paused int) {
	for _, task := range d.GetTasks() {
		switch d.taskStatus(task) {
		case base.DownloadStatusError:
		case base.DownloadStatusDone:
			if task.Progress != nil && task.isUnpacking() {
				busy = true
			}
		case base.DownloadStatusPause:
			busy = true
			paused++
		default:
			busy = true
		}
	}
	return busy, paused
}

// SetAfter switches "when all downloads finish" on or, with AfterNone, off. Switching off
// also cancels a running countdown.
func (d *Downloader) SetAfter(action AfterAction) error {
	switch action {
	case AfterNone, AfterSleep, AfterShutDown:
	default:
		return ErrAfterAction
	}
	if action != AfterNone && !powerSupported {
		return ErrAfterUnsupported
	}
	// Look before locking: the tasks have their own locks.
	busy, _ := d.downloadsBusy()

	d.after.lock.Lock()
	defer d.after.lock.Unlock()
	d.after.failed = ""
	d.after.wait = d.after.wait.next(action)
	if action == AfterNone {
		return nil
	}
	d.after.wait.tick(wallClock(), busy)
	if !d.after.running {
		d.after.running = true
		go d.runAfter()
	}
	return nil
}

func (d *Downloader) AfterStatus() AfterStatus {
	_, paused := d.downloadsBusy()

	d.after.lock.Lock()
	defer d.after.lock.Unlock()
	status := AfterStatus{
		Supported: powerSupported,
		Action:    d.after.wait.action,
		Phase:     "off",
		Error:     d.after.failed,
	}
	if status.Action != AfterNone {
		status.Phase = "waiting"
		status.Paused = paused
		if !d.after.wait.deadline.IsZero() {
			status.Phase = "counting"
			left := d.after.wait.deadline.Sub(wallClock())
			status.SecondsLeft = max(0, int((left+time.Second-1)/time.Second))
		}
	}
	return status
}

// wallClock drops the monotonic reading, which may stand still while the PC sleeps.
func wallClock() time.Time {
	return time.Now().Round(0)
}

func (d *Downloader) runAfter() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-d.backgroundCtx.Done():
		case <-ticker.C:
		}
		busy, _ := d.downloadsBusy()

		d.after.lock.Lock()
		if d.closed.Load() || d.after.wait.action == AfterNone {
			d.after.running = false
			d.after.lock.Unlock()
			return
		}
		action := d.after.wait.tick(wallClock(), busy)
		d.after.lock.Unlock()

		if action == AfterNone {
			continue
		}
		if err := powerAction(action); err != nil {
			d.Logger.Error().Err(err).Msgf("%s failed", action)
			d.after.lock.Lock()
			d.after.failed = err.Error()
			d.after.lock.Unlock()
		}
	}
}
