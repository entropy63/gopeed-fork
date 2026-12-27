package fetcher

// Added in this fork of Gopeed (27 December 2026).

import (
	"errors"

	"github.com/GopeedLab/gopeed/pkg/util"
)

// ErrUnsafeName is the answer to a name from outside that leads out of its folder.
var ErrUnsafeName = errors.New("a name in this download leads out of its folder")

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
