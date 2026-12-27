package download

// Added in this fork of Gopeed (25 December 2026). Nothing here touches the PC: powerAction is
// replaced, and the rules run on made-up times.

import (
	"errors"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
)

var afterStart = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// run ticks once a second for the given seconds and returns the first action and its second.
func run(w *afterWait, from, seconds int, busy bool) (AfterAction, int) {
	for s := from; s < from+seconds; s++ {
		if a := w.tick(afterStart.Add(time.Duration(s)*time.Second), busy); a != AfterNone {
			return a, s
		}
	}
	return AfterNone, 0
}

func TestAfterWaitsForADownloadThenCountsDown(t *testing.T) {
	w := &afterWait{action: AfterSleep}
	if a, _ := run(w, 0, 300, false); a != AfterNone || !w.deadline.IsZero() {
		t.Fatal("nothing was downloading, so nothing can have finished")
	}
	run(w, 300, 100, true)
	a, at := run(w, 400, 100, false)
	want := 400 + int((afterSettle+afterCountdown)/time.Second)
	if a != AfterSleep || at != want {
		t.Fatalf("got %q at %d, want sleep at %d", a, at, want)
	}
	if w.action != AfterNone {
		t.Fatal("it must work one time only")
	}
}

func TestAfterNewDownloadStopsTheCountdown(t *testing.T) {
	w := &afterWait{action: AfterShutDown}
	run(w, 0, 10, true)
	run(w, 10, 30, false)
	if w.deadline.IsZero() {
		t.Fatal("expected a countdown")
	}
	run(w, 40, 1, true)
	if !w.deadline.IsZero() || w.action != AfterShutDown {
		t.Fatal("the countdown should stop and the wait stay on")
	}
}

func TestAfterTheClockJumping(t *testing.T) {
	// During the countdown a gap means the PC slept: switch off.
	w := &afterWait{action: AfterSleep}
	run(w, 0, 10, true)
	run(w, 10, 30, false)
	if a, _ := run(w, 3600, 200, false); a != AfterNone || w.action != AfterNone {
		t.Fatal("after waking it must not sleep again")
	}
	// While still waiting it stays on, but has to see a download again.
	w = &afterWait{action: AfterSleep}
	run(w, 0, 10, true)
	if a, _ := run(w, 3600, 200, false); a != AfterNone || w.action != AfterSleep {
		t.Fatal("a gap while waiting must not count as finished")
	}
}

func TestAfterWhatHoldsItUp(t *testing.T) {
	d := newUnpackTestDownloader(t)
	task := doneTask(d, "one", t.TempDir(), "", nil, "a.zip")
	for status, want := range map[base.Status]bool{
		base.DownloadStatusDone:    false,
		base.DownloadStatusError:   false,
		base.DownloadStatusRunning: true,
		base.DownloadStatusWait:    true,
		base.DownloadStatusReady:   true,
		base.DownloadStatusPause:   true,
	} {
		changeTask(task, func() { task.Status = status })
		if busy, _ := d.downloadsBusy(); busy != want {
			t.Errorf("%s: busy = %v, want %v", status, busy, want)
		}
	}
	changeTask(task, func() {
		task.Status = base.DownloadStatusDone
		task.Uploading = true
	})
	if busy, _ := d.downloadsBusy(); busy {
		t.Error("seeding must not hold it up")
	}
	changeTask(task, func() { task.Progress.ExtractStatus = ExtractStatusExtracting })
	if busy, _ := d.downloadsBusy(); !busy {
		t.Error("unpacking must hold it up")
	}
}

func TestAfterSwitch(t *testing.T) {
	supported, action := powerSupported, powerAction
	defer func() { powerSupported, powerAction = supported, action }()
	powerAction = func(AfterAction) error {
		t.Error("nothing may sleep or shut down here")
		return errors.New("test")
	}

	d := newUnpackTestDownloader(t)
	powerSupported = false
	if err := d.SetAfter(AfterSleep); !errors.Is(err, ErrAfterUnsupported) {
		t.Fatalf("unsupported: %v", err)
	}
	powerSupported = true
	if err := d.SetAfter("restart"); !errors.Is(err, ErrAfterAction) {
		t.Fatalf("unknown action: %v", err)
	}
	task := doneTask(d, "one", t.TempDir(), "", nil, "a.zip")
	changeTask(task, func() { task.Status = base.DownloadStatusPause })
	if err := d.SetAfter(AfterShutDown); err != nil {
		t.Fatal(err)
	}
	if s := d.AfterStatus(); s.Action != AfterShutDown || s.Phase != "waiting" || s.Paused != 1 {
		t.Fatalf("status %+v", s)
	}
	if err := d.SetAfter(AfterNone); err != nil {
		t.Fatal(err)
	}
	if s := d.AfterStatus(); s.Action != AfterNone || s.Phase != "off" {
		t.Fatalf("status %+v", s)
	}
}

// Another choice during a countdown is about the same downloads, so it counts down as well,
// from the start. It used to wait for a download that was already over.
func TestDoorAnotherChoiceStartsTheCountdownAgain(t *testing.T) {
	for name, idle := range map[string]int{"counting": 30, "just before it": 3} {
		w := &afterWait{action: AfterSleep}
		run(w, 0, 10, true)
		run(w, 10, idle, false)
		next := w.next(AfterShutDown)
		if a, at := run(&next, 10+idle, 200, false); a != AfterShutDown || at < 10+idle+60 || at > 10+idle+63 {
			t.Errorf("%s: %q at %d", name, a, at)
		}
	}
	w := &afterWait{action: AfterSleep}
	run(w, 0, 10, true)
	run(w, 10, 30, false)
	off := w.next(AfterNone)
	again := off.next(AfterSleep)
	if a, _ := run(&again, 40, 200, false); a != AfterNone {
		t.Error("switched off and on again it must wait for new downloads")
	}
}
