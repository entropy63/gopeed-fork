package door

// Added in this fork of Gopeed (27 December 2026): which downloads changed since a caller
// asked last.

import (
	"crypto/rand"
	"encoding/hex"
	"slices"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/download"
)

// maxGone is how many removed downloads are remembered. Whoever asks later gets everything.
const maxGone = 2000

type entry struct {
	view download.DownloadView
	rev  uint64
}

type gone struct {
	id  string
	rev uint64
}

// table gives every change a number of its own, each higher than the one before.
type table struct {
	run   string // new with every start of Gopeed
	rev   uint64
	floor uint64 // changes up to here may be forgotten
	rows  map[string]*entry
	gone  []gone
}

func newTable() *table {
	return &table{run: randomID(), rows: map[string]*entry{}}
}

func randomID() string {
	var id [8]byte
	rand.Read(id[:]) // never fails: it would end the program instead
	return hex.EncodeToString(id[:])
}

// quiet reports whether a download is finished with nothing going on any more.
func quiet(view *download.DownloadView) bool {
	return view.Status == base.DownloadStatusDone && !view.Uploading && !view.Unpacking()
}

func (t *table) update(views []download.DownloadView) {
	if t.rev == 0 {
		// Quiet ones first: then a caller who starts with the others never gets these.
		views = slices.Clone(views)
		slices.SortStableFunc(views, func(a, b download.DownloadView) int {
			return rank(&a) - rank(&b)
		})
	}
	there := make(map[string]bool, len(views))
	for _, view := range views {
		there[view.ID] = true
		known := t.rows[view.ID]
		if known != nil && known.view == view {
			continue
		}
		t.rev++
		t.rows[view.ID] = &entry{view, t.rev}
	}
	for id := range t.rows {
		if !there[id] {
			delete(t.rows, id)
			t.rev++
			t.gone = append(t.gone, gone{id, t.rev})
		}
	}
	if extra := len(t.gone) - maxGone; extra > 0 {
		t.floor = t.gone[extra-1].rev
		t.gone = slices.Clone(t.gone[extra:])
	}
}

func rank(view *download.DownloadView) int {
	if quiet(view) {
		return 0
	}
	return 1
}

type changes struct {
	full    bool // the caller has to forget what it knew
	more    bool // ask again at once with the new counter
	counter uint64
	views   []download.DownloadView
	gone    []string
}

// since lists what changed after a counter, the oldest change first.
func (t *table) since(run string, counter uint64) changes {
	found := changes{counter: t.rev}
	if run != t.run || counter == 0 || counter < t.floor || counter > t.rev {
		found.full = true
		counter = 0
	}
	type change struct {
		rev  uint64
		view *download.DownloadView // nil when it was removed
		id   string
	}
	var all []change
	for id, row := range t.rows {
		if row.rev > counter && !(found.full && quiet(&row.view)) {
			all = append(all, change{row.rev, &row.view, id})
		}
	}
	if !found.full {
		for _, left := range t.gone {
			if left.rev > counter {
				all = append(all, change{left.rev, nil, left.id})
			}
		}
	}
	slices.SortFunc(all, func(a, b change) int {
		if a.rev < b.rev {
			return -1
		}
		return 1
	})
	if len(all) > rowsPerAnswer {
		left := all[rowsPerAnswer:]
		all = all[:rowsPerAnswer]
		found.more = true
		found.counter = all[rowsPerAnswer-1].rev
		if found.full {
			// A counter from before what is forgotten would only bring this same answer again.
			// What did not fit becomes a change after everything so far.
			found.counter = t.rev
			for _, one := range left {
				t.rev++
				t.rows[one.id].rev = t.rev
			}
		}
	}
	for _, one := range all {
		if one.view != nil {
			found.views = append(found.views, *one.view)
		} else {
			found.gone = append(found.gone, one.id)
		}
	}
	return found
}
