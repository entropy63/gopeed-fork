package fetcher

// Added in this fork of Gopeed (27 December 2026).

import (
	"errors"

	"github.com/GopeedLab/gopeed/pkg/util"
)

var (
	// ErrUnsafeName is the answer to a name from outside that leads out of its folder.
	ErrUnsafeName = errors.New("a name in this download leads out of its folder")
	// ErrWindowsName is the answer to a name that means something else than a file to Windows.
	ErrWindowsName = errors.New("Windows cannot store a file with a name that is in this torrent")
	// ErrDamagedTorrent is the answer to a torrent file that cannot be read.
	ErrDamagedTorrent = errors.New("the torrent file is damaged")
)

// CheckNames refuses a download with a name that would put or remove something outside
// the folder the download belongs in.
func (m *FetcherMeta) CheckNames() error {
	if m == nil || m.Res == nil {
		return nil
	}
	names := []string{m.Res.Name}
	if m.Opts != nil {
		names = append(names, m.Opts.Name)
	}
	for _, file := range m.Res.Files {
		if file != nil {
			names = append(names, file.Path, file.Name)
		}
	}
	for _, name := range names {
		if util.LeavesFolder(name) {
			return ErrUnsafeName
		}
	}
	return nil
}
