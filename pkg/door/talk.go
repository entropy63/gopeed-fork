package door

// Added in this fork of Gopeed (27 December 2026): the talk with one caller, line by line.

import (
	"bytes"
	"errors"
	"time"
)

// How patient the door is with a caller.
type patience struct {
	silent time.Duration // between two questions
	half   time.Duration // for the rest of a question that has begun
	write  time.Duration // for a caller to take its answer
	leave  time.Duration // for a caller to read the last answer before it is cut off
}

var usualPatience = patience{
	silent: 60 * time.Second, half: 10 * time.Second, write: 10 * time.Second, leave: 2 * time.Second,
}

// errOver ends a talk: the caller left, was too slow, or the door closes.
var errOver = errors.New("the talk is over")

// wire is one connection. Both calls end early when the door closes.
type wire interface {
	// read waits at most limit for some bytes.
	read(limit time.Duration) ([]byte, error)
	// write waits at most limit until all bytes are taken.
	write(data []byte, limit time.Duration) error
	// busy tells that an answer is being worked out, so the caller is not a silent one.
	busy(working bool)
}

// talk answers one line after the other until the caller leaves or takes too long. Anything
// after a line break already belongs to the next question.
func (door *Door) talk(w wire, limits patience, closing <-chan struct{}) {
	var line []byte
	var deadline time.Time // for the rest of the line, if it has begun
	for {
		limit := limits.silent
		if len(line) > 0 {
			limit = time.Until(deadline)
			if limit <= 0 {
				return
			}
		}
		got, err := w.read(limit)
		if err != nil {
			return
		}
		for len(got) > 0 {
			if len(line) == 0 {
				deadline = time.Now().Add(limits.half)
			}
			end := bytes.IndexByte(got, '\n')
			part := got
			if end >= 0 {
				part = got[:end]
			}
			if len(line)+len(part) > maxLine {
				// Where the next question begins is not known any more.
				if w.write(refuse(0, because(codeTooLarge)), limits.write) == nil {
					waitForLeave(w, limits.leave)
				}
				return
			}
			line = append(line, part...)
			if end < 0 {
				break
			}
			got = got[end+1:]
			w.busy(true)
			out := door.Answer(line, closing)
			w.busy(false)
			line = nil // the action may still be reading it
			if w.write(out, limits.write) != nil {
				return
			}
		}
	}
}

// waitForLeave lets the caller read its last answer: cutting off throws away what is unread.
func waitForLeave(w wire, limit time.Duration) {
	for end := time.Now().Add(limit); time.Now().Before(end); {
		if _, err := w.read(time.Until(end)); err != nil {
			return
		}
	}
}
