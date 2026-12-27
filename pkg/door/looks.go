package door

// Added in this fork of Gopeed (27 December 2026): looking at a link, a magnet or a torrent
// before anything is downloaded.

import (
	"encoding/base64"
	"errors"
	"net/url"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/download"
)

const maxLooks = 8

type lookState int

const (
	looking lookState = iota
	ready
	missed
)

type lookAt struct {
	id      string
	resolve string // the name the engine knows it by
	torrent bool   // a torrent file or a magnet link
	file    bool   // a torrent file
	started time.Time
	asked   time.Time
	over    chan struct{} // closed when the engine has stopped looking

	state   lookState
	using   bool // it is being turned into a download
	found   *download.ResolveResult
	folders []string // whole paths, which never leave: a caller knows them by number
	why     string
}

type looks struct {
	engine *download.Downloader

	// How long it looks at most, how long it or its result is kept without anybody asking,
	// and how often it tidies up.
	atMost, unasked, tidy time.Duration

	lock  sync.Mutex
	open  map[string]*lookAt
	timer *time.Timer // nil while there is nothing to tidy
}

func newLooks(engine *download.Downloader) *looks {
	return &looks{
		engine: engine, open: map[string]*lookAt{},
		atMost: 10 * time.Minute, unasked: 2 * time.Minute, tidy: 15 * time.Second,
	}
}

// start begins to look and returns at once. It returns nil if there are too many.
func (l *looks) start(address string, torrent, file bool) *lookAt {
	l.lock.Lock()
	defer l.lock.Unlock()
	l.tidyLocked()
	if len(l.open) >= maxLooks {
		return nil
	}
	now := time.Now()
	look := &lookAt{
		id: randomID(), resolve: "door-" + randomID(), torrent: torrent, file: file,
		started: now, asked: now, over: make(chan struct{}),
	}
	l.open[look.id] = look
	l.schedule()
	go func() {
		defer close(look.over)
		found, err := l.resolve(look.resolve, address)
		var folders []string
		if err == nil {
			folders = l.engine.DownloadFolders()
		}
		l.lock.Lock()
		defer l.lock.Unlock()
		if look.state != looking {
			return
		}
		if err != nil {
			look.state, look.why = missed, lookFailed(err, file)
			l.drop(look) // the engine may still hold something of it
			return
		}
		if found.Res == nil || len(found.Res.Files) == 0 {
			look.state, look.why = missed, codeUnknown
			l.drop(look)
			return
		}
		look.state, look.found, look.folders = ready, found, folders
	}()
	return look
}

// resolve asks the engine. What a stranger's link or torrent holds must not end the program.
func (l *looks) resolve(name, address string) (found *download.ResolveResult, err error) {
	defer func() {
		if broken := recover(); broken != nil {
			l.engine.Logger.Error().Msgf("door: looking failed: %v\n%s", broken, debug.Stack())
			found, err = nil, errors.New("looking at the link failed")
		}
	}()
	return l.engine.LookWithID(name, &base.Request{URL: address})
}

func lookFailed(err error, file bool) string {
	code := download.CodeOf(err)
	if file && (code == download.FailDamaged || code == download.FailUnknown || code == download.FailNoConnection) {
		return codeBadTorrent // nothing was asked of any server
	}
	return string(code)
}

// drop makes the engine give up, or give back, what was looked at.
func (l *looks) drop(look *lookAt) {
	go func() {
		for {
			// Until the engine has begun there is nothing to release yet, so more than once.
			_ = l.engine.ReleaseResolve(look.resolve)
			select {
			case <-look.over:
				_ = l.engine.ReleaseResolve(look.resolve)
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
}

func (l *looks) schedule() {
	if l.timer == nil {
		l.timer = time.AfterFunc(l.tidy, func() {
			l.lock.Lock()
			defer l.lock.Unlock()
			l.timer = nil
			l.tidyLocked()
			if len(l.open) > 0 {
				l.schedule()
			}
		})
	}
}

func (l *looks) tidyLocked() {
	now := time.Now()
	for id, look := range l.open {
		silent := now.Sub(look.asked)
		switch {
		case look.using:
		case silent > l.unasked:
			delete(l.open, id)
			look.state = missed
			l.drop(look)
		case look.state == looking && now.Sub(look.started) > l.atMost:
			look.state, look.why = missed, string(download.FailTimeout)
			if look.torrent {
				look.why = codeNobodyFound
			}
			l.drop(look)
		}
	}
}

// stop forgets a look. It reports whether there was one that is not in use.
func (l *looks) stop(id string) bool {
	l.lock.Lock()
	defer l.lock.Unlock()
	look := l.open[id]
	if look == nil || look.using {
		return false
	}
	delete(l.open, id)
	look.state = missed
	l.drop(look)
	return true
}

// clear forgets all of them, when the door closes.
func (l *looks) clear() {
	l.lock.Lock()
	defer l.lock.Unlock()
	for id, look := range l.open {
		if !look.using {
			delete(l.open, id)
			look.state = missed
			l.drop(look)
		}
	}
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
}

type lookAsked struct {
	question
	Link    string `json:"link"`
	Torrent string `json:"torrent"`
}

type lookStarted struct {
	answer
	Look string `json:"look"`
}

func (door *Door) look(asked *lookAsked) (result, *reason) {
	if (asked.Link == "") == (asked.Torrent == "") {
		return nil, because(codeBadRequest)
	}
	address, torrent := "", true
	if asked.Torrent != "" {
		data, err := base64.StdEncoding.DecodeString(asked.Torrent)
		if len(data) > maxTorrent {
			return nil, because(codeTooLarge)
		}
		if err != nil || len(data) == 0 || data[0] != 'd' {
			return nil, because(codeBadTorrent)
		}
		address = "data:application/x-bittorrent;base64," + base64.StdEncoding.EncodeToString(data)
	} else {
		if len(asked.Link) > maxLink {
			return nil, because(codeTooLarge)
		}
		var ok bool
		if address, torrent, ok = checkLink(asked.Link); !ok {
			return nil, because(codeBadLink)
		}
	}
	look := door.looks.start(address, torrent, asked.Torrent != "")
	if look == nil {
		return nil, because(codeTooManyLooks)
	}
	return &lookStarted{Look: look.id}, nil
}

// checkLink lets through web addresses and magnet links only. Gopeed itself would also open
// a file of this PC.
func checkLink(link string) (address string, magnet, ok bool) {
	link = strings.TrimSpace(link)
	if !utf8.ValidString(link) || strings.ContainsFunc(link, unicode.IsControl) {
		return "", false, false
	}
	parsed, err := url.Parse(link)
	if err != nil {
		return "", false, false
	}
	switch parsed.Scheme { // always in small letters
	case "http", "https":
		return link, false, parsed.Hostname() != "" && parsed.Opaque == ""
	case "magnet":
		for _, topic := range parsed.Query()["xt"] {
			topic = strings.ToLower(topic)
			if strings.HasPrefix(topic, "urn:btih:") || strings.HasPrefix(topic, "urn:btmh:") {
				return link, true, true
			}
		}
	}
	return "", false, false
}

type lookResultAsked struct {
	question
	Look string `json:"look"`
	Page int    `json:"page"`
}

type numbered struct {
	N    int    `json:"n"`
	Name string `json:"name"`
}

type fileRow struct {
	N      int    `json:"n"`
	Name   string `json:"name"`
	Folder string `json:"folder,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

type lookAnswer struct {
	answer
	State   string     `json:"state"`
	Why     *reason    `json:"why,omitempty"`
	Name    string     `json:"name,omitempty"`
	Size    int64      `json:"size,omitempty"`
	Torrent bool       `json:"torrent,omitempty"`
	WebPage bool       `json:"webPage,omitempty"`
	Count   int        `json:"count,omitempty"`
	Page    int        `json:"page,omitempty"`
	Pages   int        `json:"pages,omitempty"`
	Files   []fileRow  `json:"files,omitempty"`
	Folders []numbered `json:"folders,omitempty"`
}

func (door *Door) lookResult(asked *lookResultAsked) (result, *reason) {
	if asked.Page < 0 {
		return nil, because(codeBadRequest)
	}
	door.looks.lock.Lock()
	defer door.looks.lock.Unlock()
	look := door.looks.open[asked.Look]
	if look == nil {
		return nil, because(codeNoSuchLook)
	}
	look.asked = time.Now()
	switch look.state {
	case looking:
		return &lookAnswer{State: "looking"}, nil
	case missed:
		return &lookAnswer{State: "failed", Why: because(look.why)}, nil
	}
	found := look.found.Res
	page := max(1, asked.Page)
	files, pages := pageOf(found.Files, page, filesPerPage)
	out := &lookAnswer{
		State: "ready", Name: found.Name, Torrent: look.torrent, WebPage: look.found.Page,
		Count: len(found.Files), Page: page, Pages: pages, Folders: folderNames(look.folders),
	}
	if out.Name == "" {
		out.Name = found.Files[0].Name
	}
	out.Name = shown(out.Name)
	for _, file := range found.Files {
		out.Size += max(0, file.Size)
	}
	for i, file := range files {
		out.Files = append(out.Files, fileRow{
			N: (page-1)*filesPerPage + i, Name: shown(file.Name), Folder: lastFolder(file.Path), Size: max(0, file.Size),
		})
	}
	return out, nil
}

// lastFolder shows of a file's place in the download only the folder it is in.
func lastFolder(path string) string {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 || parts[len(parts)-1] == "." {
		return ""
	}
	return shown(parts[len(parts)-1])
}

// folderNames gives each folder its last name only, and tells equal ones apart by the drive,
// or by a number.
func folderNames(folders []string) []numbered {
	plain := func(dir string) string {
		if name := filepath.Base(dir); name != "." && !strings.ContainsAny(name, `/\`) {
			return name
		}
		return strings.Trim(filepath.VolumeName(dir), `\`) // the drive itself
	}
	uses := map[string]int{}
	for _, dir := range folders {
		uses[strings.ToLower(plain(dir))]++
	}
	taken := map[string]bool{}
	names := make([]numbered, 0, len(folders))
	for i, dir := range folders {
		name := plain(dir)
		if drive := filepath.VolumeName(dir); uses[strings.ToLower(name)] > 1 && len(drive) == 2 && drive != name {
			name += " (" + drive + ")"
		}
		for n, first := 2, name; taken[strings.ToLower(name)]; n++ {
			name = first + " " + strconv.Itoa(n)
		}
		taken[strings.ToLower(name)] = true
		names = append(names, numbered{i, shown(name)})
	}
	return names
}

type lookStopAsked struct {
	question
	Look string `json:"look"`
}

func (door *Door) lookStop(asked *lookStopAsked) (result, *reason) {
	if !door.looks.stop(asked.Look) {
		return nil, because(codeNoSuchLook)
	}
	return &done{}, nil
}

type downloadAsked struct {
	question
	Look   string `json:"look"`
	Folder *int   `json:"folder"`
	Files  *[]int `json:"files"`
}

type started struct {
	answer
	IDs     []string `json:"ids"`
	Missing int      `json:"missing,omitempty"`
}

func (door *Door) download(asked *downloadAsked) (result, *reason) {
	l := door.looks
	l.lock.Lock()
	look := l.open[asked.Look]
	if look == nil {
		l.lock.Unlock()
		return nil, because(codeNoSuchLook)
	}
	look.asked = time.Now()
	refused := look.check(asked)
	if refused == nil {
		look.using = true
	}
	l.lock.Unlock()
	if refused != nil {
		return nil, refused
	}

	var files []int
	if asked.Files != nil {
		files = slices.Sorted(slices.Values(*asked.Files))
	}
	ids, missing, err := door.engine.CreateFrom(look.found, look.folders[*asked.Folder], files)

	l.lock.Lock()
	defer l.lock.Unlock()
	look.using = false
	look.asked = time.Now()
	if err != nil {
		l.schedule()
		return nil, failed(err) // it can be tried again, with another folder for example
	}
	delete(l.open, look.id)
	return &started{IDs: ids, Missing: missing}, nil
}

func (look *lookAt) check(asked *downloadAsked) *reason {
	switch {
	case look.using:
		return because(codeBusy)
	case look.state == looking:
		return because(codeNotReady)
	case look.state == missed:
		return because(look.why)
	case asked.Folder == nil || *asked.Folder < 0 || *asked.Folder >= len(look.folders):
		return because(codeBadFolder)
	}
	if asked.Files == nil {
		return nil
	}
	if len(*asked.Files) == 0 {
		return because(codeBadFiles)
	}
	seen := make(map[int]bool, len(*asked.Files))
	for _, n := range *asked.Files {
		if n < 0 || n >= len(look.found.Res.Files) || seen[n] {
			return because(codeBadFiles)
		}
		seen[n] = true
	}
	return nil
}
