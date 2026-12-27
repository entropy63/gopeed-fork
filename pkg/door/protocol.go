// Package door is a second, narrow way into Gopeed for the program Tether, which shows the
// downloads of this PC on a phone: a named pipe that answers the actions listed in
// protocol.go, and nothing else. docs/tether-door.md describes every message.
//
// Added in this fork of Gopeed (27 December 2026).
package door

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"

	"github.com/GopeedLab/gopeed/pkg/download"
)

// version is in every answer. It changes when an answer changes its meaning.
const version = 1

const (
	maxLine     = 6 << 20 // of a question; a torrent grows by a third as base64
	maxAnswer   = 1 << 20
	maxLink     = 8 << 10
	maxTorrent  = 4 << 20
	maxPassword = 1 << 10
	maxName     = 1 << 10

	rowsPerAnswer = 200
	rowsPerPage   = 50
	filesPerPage  = 100
)

// Codes of a refusal. The reasons of a failed download are in pkg/download/failure.go.
const (
	codeBadRequest    = "bad-request"
	codeUnknownAction = "unknown-action"
	codeTooLarge      = "too-large"
	codeNoSuch        = "no-such"
	codeWrongState    = "wrong-state"
	codeStillWorking  = "still-working"
	codeBusy          = "busy"
	codeClosing       = "closing"
	codeBadLink       = "bad-link"
	codeBadTorrent    = "bad-torrent"
	codeTooManyLooks  = "too-many-looks"
	codeNoSuchLook    = "no-such-look"
	codeNotReady      = "not-ready"
	codeBadFolder     = "bad-folder"
	codeBadFiles      = "bad-files"
	codeNobodyFound   = "nobody-found"
	codeUnknown       = "unknown"
)

// texts has one plain sentence for every code. The text of an error is never sent: it can
// hold addresses and paths.
var texts = map[string]string{
	codeBadRequest:    "The question was not understood.",
	codeUnknownAction: "There is no such action.",
	codeTooLarge:      "The question or its answer is too large.",
	codeNoSuch:        "This download is not in the list any more.",
	codeWrongState:    "This is not possible in the state the download is in.",
	codeStillWorking:  "It takes longer than expected and goes on in the background.",
	codeBusy:          "Something else is still being done. Try again in a moment.",
	codeClosing:       "The PC is closing this connection.",
	codeBadLink:       "This is not a web address or magnet link that can be downloaded.",
	codeBadTorrent:    "This is not a torrent file.",
	codeTooManyLooks:  "Too many links are being looked at. Finish or cancel one first.",
	codeNoSuchLook:    "This link is not being looked at any more. Add it again.",
	codeNotReady:      "The PC is still looking at this link.",
	codeBadFolder:     "There is no folder with this number.",
	codeBadFiles:      "There are no files with these numbers.",
	codeNobodyFound:   "Nobody was found who has this download.",

	string(download.FailNotFound):      "The file is not on the server any more.",
	string(download.FailSignIn):        "The server asks for a sign-in or does not allow the download.",
	string(download.FailServerBusy):    "The server is busy. Try again later.",
	string(download.FailServer):        "The server has a problem of its own.",
	string(download.FailRefused):       "The server refused the download.",
	string(download.FailNoConnection):  "The connection to the server failed.",
	string(download.FailTimeout):       "The server did not answer in time.",
	string(download.FailCertificate):   "The server could not prove who it is.",
	string(download.FailChanged):       "The file on the server has changed, or the server sent something else.",
	string(download.FailDamaged):       "The file is damaged or incomplete.",
	string(download.FailDiskFull):      "The PC's disk is full.",
	string(download.FailNoAccess):      "The PC is not allowed to write to this folder.",
	string(download.FailMissing):       "A file or folder is not there any more.",
	string(download.FailUnsafeName):    "A name in it leads out of its folder, so it was refused.",
	string(download.FailBadName):       "Windows cannot store a file that is called like one in this download.",
	string(download.FailAlreadyThere):  "This torrent is already in the list.",
	string(download.FailUnsupported):   "This is not supported.",
	string(download.FailNeedsPassword): "The archive needs a password.",
	string(download.FailWrongPassword): "The password is wrong.",
	string(download.FailNoArchive):     "There is no archive in this download.",
	string(download.FailArchiveKept):   "It was unpacked, but the archive could not go to the Recycle Bin and was kept.",
	string(download.FailNotFinished):   "A part of the archive has not finished downloading.",
	string(download.FailUnknown):       "It failed for a reason that is not known.",

	string(download.StayNoBin):    "There is no Recycle Bin that takes the files, so they were kept.",
	string(download.StayTooBig):   "The files are too large for the Recycle Bin, so they were kept.",
	string(download.StayInUse):    "Windows did not let go of the files, so they were kept.",
	string(download.StayShared):   "Another download in the list has the same files, so they were kept.",
	string(download.StayFinished): "The download finished just before, so its files were kept.",
	string(download.StayUnsafe):   "The files are not where they belong, so nothing was touched.",
	string(download.StayBefore):   "These files were there before the download, so they were kept.",
	string(download.StayOther):    "The file has changed since it was downloaded, so it was kept.",
}

// reason is a code with its sentence.
type reason struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

func because[T ~string](code T) *reason {
	text, known := texts[string(code)]
	if !known {
		return &reason{codeUnknown, texts[codeUnknown]}
	}
	return &reason{string(code), text}
}

// answer is what every answer starts with.
type answer struct {
	V  int   `json:"v"`
	N  int64 `json:"n"`
	OK bool  `json:"ok"`
}

func (a *answer) top() *answer { return a }

type result interface{ top() *answer }

type refusal struct {
	answer
	reason
}

type done struct{ answer }

// question is what every question starts with.
type question struct {
	Do string `json:"do"`
	N  int64  `json:"n"`
}

type action func(door *Door, line []byte) (result, *reason)

// on reads the fields of a question. One that the action does not know is refused, so that a
// caller never believes something was heeded that was not.
func on[T any](run func(*Door, *T) (result, *reason)) action {
	return func(door *Door, line []byte) (result, *reason) {
		var asked T
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&asked); err != nil {
			return nil, because(codeBadRequest)
		}
		return run(door, &asked)
	}
}

// actions is all there is behind the pipe.
var actions = map[string]action{
	"list":          on((*Door).list),
	"finished":      on((*Door).finished),
	"pause":         on((*Door).pause),
	"go-on":         on((*Door).goOn),
	"try-again":     on((*Door).tryAgain),
	"remove":        on((*Door).remove),
	"remove-file":   on((*Door).removeFile),
	"cancel":        on((*Door).cancel),
	"look":          on((*Door).look),
	"look-result":   on((*Door).lookResult),
	"look-stop":     on((*Door).lookStop),
	"download":      on((*Door).download),
	"unpack":        on((*Door).unpack),
	"unpack-delete": on((*Door).unpackDelete),
	"after":         on((*Door).after),
}

// Answer answers one line. It always returns one, ending with a line break. When closing is
// closed it does not wait for an action any longer.
func (door *Door) Answer(line []byte, closing <-chan struct{}) []byte {
	var asked question
	var got result
	var refused *reason
	if trimmed := bytes.TrimLeft(line, " \t\r\n"); len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(line) ||
		json.Unmarshal(line, &asked) != nil {
		asked.N = 0
		refused = because(codeBadRequest)
	} else if run, known := actions[asked.Do]; !known {
		refused = because(codeUnknownAction)
	} else {
		got, refused = door.within(asked.Do, closing, func() (result, *reason) { return run(door, line) })
	}
	if refused == nil {
		*got.top() = answer{V: version, N: asked.N, OK: true}
		if out := encode(got); len(out) <= maxAnswer {
			return out
		}
		refused = because(codeTooLarge)
	}
	return refuse(asked.N, refused)
}

func refuse(n int64, why *reason) []byte {
	return encode(&refusal{answer{V: version, N: n}, *why})
}

func encode(value any) []byte {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out) // ends with a line break, and has none inside
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return []byte(`{"v":1,"n":0,"ok":false,"code":"unknown","text":"It failed for a reason that is not known."}` + "\n")
	}
	return out.Bytes()
}

// shown makes a name fit for an answer: whole in any alphabet, without control characters.
func shown(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(download.PlainName(name), "\uFFFD"))
	if len(name) <= maxName {
		return name
	}
	cut := maxName
	for cut > 0 && name[cut]&0xC0 == 0x80 { // inside a character
		cut--
	}
	return name[:cut]
}
