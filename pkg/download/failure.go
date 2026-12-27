package download

// Added in this fork of Gopeed (27 December 2026): a short code for why a download, or its
// unpacking, failed. The error's own text can hold addresses and paths, so it stays inside.

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/textproto"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/GopeedLab/gopeed/internal/fetcher"
	enginehttp "github.com/GopeedLab/gopeed/internal/protocol/http"
)

// FailCode says why a download, a look at an address or an unpacking failed.
type FailCode string

const (
	FailNotFound      FailCode = "not-found"
	FailSignIn        FailCode = "needs-sign-in"
	FailServerBusy    FailCode = "server-busy"
	FailServer        FailCode = "server-error"
	FailRefused       FailCode = "refused"
	FailNoConnection  FailCode = "no-connection"
	FailTimeout       FailCode = "timeout"
	FailCertificate   FailCode = "bad-certificate"
	FailChanged       FailCode = "changed"
	FailDamaged       FailCode = "damaged"
	FailDiskFull      FailCode = "disk-full"
	FailNoAccess      FailCode = "no-access"
	FailMissing       FailCode = "missing"
	FailUnsafeName    FailCode = "unsafe-name"
	FailBadName       FailCode = "bad-name" // Windows cannot store a file that is called so
	FailAlreadyThere  FailCode = "already-there"
	FailUnsupported   FailCode = "unsupported"
	FailNeedsPassword FailCode = "needs-password"
	FailWrongPassword FailCode = "wrong-password"
	FailNoArchive     FailCode = "no-archive"
	FailArchiveKept   FailCode = "archive-kept"
	FailNotFinished   FailCode = "not-finished"
	FailBusy          FailCode = "busy"
	FailUnknown       FailCode = "unknown"
)

// errStartBroken stands for a panic while a download was starting.
var errStartBroken = errors.New("starting the download failed")

// httpStatusText finds the answer of a server in errors that kept only its text.
var httpStatusText = regexp.MustCompile(`(?:status=|code:|unexpected status )(\d{3})\b`)

// CodeOf puts an error of a download into one word. A nil error has none.
func CodeOf(err error) FailCode {
	if err == nil {
		return ""
	}
	if code := codeOfDisk(err); code != "" {
		return code
	}
	if errors.Is(err, fetcher.ErrUnsafeName) {
		return FailUnsafeName
	}
	if errors.Is(err, fetcher.ErrWindowsName) {
		return FailBadName
	}
	if errors.Is(err, fetcher.ErrDamagedTorrent) {
		return FailDamaged
	}
	var request *enginehttp.RequestError
	if errors.As(err, &request) {
		return codeOfStatus(request.Code)
	}
	var reply *textproto.Error // the answer of an FTP server
	if errors.As(err, &reply) {
		switch {
		case reply.Code == 530:
			return FailSignIn
		case reply.Code == 550:
			return FailNotFound
		case reply.Code == 552:
			return FailRefused
		case reply.Code >= 400 && reply.Code < 500:
			return FailServerBusy
		}
		return FailServer
	}
	text := err.Error()
	if match := httpStatusText.FindStringSubmatch(text); match != nil {
		status, _ := strconv.Atoi(match[1])
		return codeOfStatus(status)
	}
	var certificate *tls.CertificateVerificationError
	if errors.As(err, &certificate) {
		return FailCertificate
	}
	var network net.Error
	timedOut := errors.As(err, &network) && network.Timeout()
	if timedOut || errors.Is(err, context.DeadlineExceeded) || strings.Contains(text, "timed out") {
		return FailTimeout
	}
	switch {
	case strings.Contains(text, "checksum mismatch"):
		return FailDamaged
	case strings.Contains(text, "HTTP range re"), strings.Contains(text, "changed size"):
		return FailChanged
	case strings.Contains(text, "torrent is already active"):
		return FailAlreadyThere
	case strings.Contains(text, "white list"):
		return FailNoAccess
	case strings.Contains(text, "not supported"), strings.Contains(text, "unsupported"):
		return FailUnsupported
	}
	var operation *net.OpError
	var name *net.DNSError
	if errors.As(err, &operation) || errors.As(err, &name) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) || strings.Contains(text, "incomplete HTTP response") {
		return FailNoConnection
	}
	return FailUnknown
}

func codeOfStatus(status int) FailCode {
	switch {
	case status == 404 || status == 410:
		return FailNotFound
	case status == 401 || status == 403 || status == 407:
		return FailSignIn
	case status == 408 || status == 504:
		return FailTimeout
	case status == 429 || status == 503:
		return FailServerBusy
	case status >= 500:
		return FailServer
	case status >= 400:
		return FailRefused
	}
	return FailUnknown
}

// codeOfDisk recognises what the disk itself refused.
func codeOfDisk(err error) FailCode {
	const (
		errorHandleDiskFull = syscall.Errno(39)
		errorDiskFull       = syscall.Errno(112)
		errorInvalidName    = syscall.Errno(123)
	)
	if errors.Is(err, syscall.ENOSPC) {
		return FailDiskFull
	}
	if runtime.GOOS == "windows" && (errors.Is(err, errorDiskFull) || errors.Is(err, errorHandleDiskFull)) {
		return FailDiskFull
	}
	if runtime.GOOS == "windows" && errors.Is(err, errorInvalidName) {
		return FailBadName
	}
	// Only when it came from a file: a refused connection is a permission error too.
	var path *fs.PathError
	if errors.As(err, &path) {
		switch {
		case errors.Is(path.Err, fs.ErrPermission):
			return FailNoAccess
		case errors.Is(path.Err, fs.ErrNotExist):
			return FailMissing
		}
	}
	return ""
}

// CodeOfUnpack puts an error of unpacking into one word.
func CodeOfUnpack(err error) FailCode {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrUnpackPasswordNeeded):
		return FailNeedsPassword
	case errors.Is(err, ErrUnpackWrongPassword):
		return FailWrongPassword
	case errors.Is(err, ErrUnpackUnsafe):
		return FailUnsafeName
	case errors.Is(err, ErrUnpackUnsupported), strings.Contains(err.Error(), "not supported"):
		return FailUnsupported
	case errors.Is(err, ErrUnpackNoArchive):
		return FailNoArchive
	case errors.Is(err, ErrUnpackBusy):
		return FailBusy
	case strings.HasSuffix(err.Error(), "is missing"):
		return FailMissing
	case strings.HasSuffix(err.Error(), "has not finished downloading"):
		return FailNotFinished
	}
	if code := codeOfDisk(err); code != "" {
		return code
	}
	return FailDamaged
}
