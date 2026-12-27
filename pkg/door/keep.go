package door

// Added in this fork of Gopeed (27 December 2026): opens and closes the door as the settings
// say. Switched off means that there is no pipe at all.

import (
	"errors"
	"time"

	"github.com/GopeedLab/gopeed/pkg/download"
)

type closer interface{ close() }

const (
	retrySoon  = 5 * time.Second
	retryLater = time.Minute
	soonFor    = time.Minute
)

// Keep holds the door open whenever the settings allow it, until stop is called.
func Keep(engine *download.Downloader) (stop func()) {
	name, err := PipeName()
	if err != nil {
		if !errors.Is(err, errors.ErrUnsupported) {
			engine.Logger.Warn().Err(err).Msg("door: no name for this user")
		}
		return func() {}
	}
	return New(engine).keep(name, usualPatience)
}

func (door *Door) keep(name string, limits patience) (stop func()) {
	wake := make(chan struct{}, 1)
	end := make(chan struct{})
	over := make(chan struct{})
	door.engine.OnDoorChange(func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	go func() {
		defer close(over)
		var open closer
		var failing time.Time // since when the name cannot be had
		shut := func() {
			if open != nil {
				open.close()
				open = nil
			}
			door.looks.clear()
		}
		for {
			var retry <-chan time.Time
			if !door.engine.DoorOn() {
				shut()
				failing = time.Time{}
			} else if open == nil {
				var err error
				if open, err = door.listen(name, limits); err != nil {
					open = nil
					if failing.IsZero() {
						failing = time.Now()
						door.engine.Logger.Warn().Err(err).Msg("door: the pipe could not be opened, trying again")
					}
					if time.Since(failing) < soonFor {
						retry = time.After(retrySoon)
					} else {
						retry = time.After(retryLater)
					}
				} else {
					failing = time.Time{}
				}
			}
			select {
			case <-wake:
			case <-retry:
			case <-end:
				shut()
				return
			}
		}
	}()
	return func() {
		door.engine.OnDoorChange(nil)
		close(end)
		select {
		case <-over:
		case <-time.After(2 * time.Second):
		}
	}
}
