package bt

import (
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// deferredFileStorage lets metadata resolve without opening the user's files.
// It binds once. After binding, pieces are supplied directly by file storage.
type deferredFileStorage struct {
	mu          sync.RWMutex
	ctx         context.Context
	info        *metainfo.Info
	hash        metainfo.Hash
	knownHashes []bool
	owner       storage.ClientImplCloser
	torrent     storage.TorrentImpl
	closed      bool

	// Added in this fork: held for reading while a file of the torrent is in use, and for
	// writing while one is renamed or removed that Windows refused to touch for that reason.
	files sync.RWMutex
}

func (s *deferredFileStorage) OpenTorrent(ctx context.Context, info *metainfo.Info, hash metainfo.Hash) (storage.TorrentImpl, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.info != nil {
		return storage.TorrentImpl{}, errors.New("torrent storage already opened or closed")
	}
	s.ctx, s.info, s.hash = ctx, info, hash
	s.knownHashes = make([]bool, info.NumPieces())
	return storage.TorrentImpl{
		PieceWithHash: func(p metainfo.Piece, hash g.Option[[]byte]) storage.PieceImpl {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.closed {
				return metadataPiece{err: os.ErrClosed}
			}
			if s.owner == nil {
				s.knownHashes[p.Index()] = hash.Ok
				// A missing v2 hash must remain unknown until its arrival changes
				// completion and updates the library's piece request priorities.
				return metadataPiece{known: hash.Ok}
			}
			if s.torrent.PieceWithHash != nil {
				return filePiece{s.torrent.PieceWithHash(p, hash), &s.files}
			}
			return filePiece{s.torrent.Piece(p), &s.files}
		},
		Close: s.Close,
	}, nil
}

func (s *deferredFileStorage) bind(opts storage.NewFileClientOpts) ([]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	if s.info == nil {
		return nil, errors.New("torrent metadata is not ready")
	}
	if s.owner != nil {
		return nil, nil
	}
	if opts.FilePathMaker == nil {
		opts.FilePathMaker = func(o storage.FilePathMakerOpts) string { _, name := torrentFileLayout(o.Info, *o.File); return name }
	}
	// Added in this fork: by default the library maps every file of a torrent into memory and
	// keeps it there. Checking or seeding large torrents then fills the memory of the whole PC,
	// so files are read and written the ordinary way instead.
	opts.DisableMmap = true
	owner := storage.NewFileOpts(opts)
	t, err := owner.OpenTorrent(s.ctx, s.info, s.hash)
	if err != nil {
		owner.Close()
		return nil, err
	}
	s.owner, s.torrent = owner, t
	return append([]bool(nil), s.knownHashes...), nil
}

func (s *deferredFileStorage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.owner == nil {
		return nil
	}
	var err error
	if s.torrent.Close != nil {
		err = s.torrent.Close()
	}
	return errors.Join(err, s.owner.Close())
}

// alone runs change while no file of the torrent is open here. Files that are being written
// stay open between two writes, so they are closed first; the next write opens them again.
// Added in this fork.
func (s *deferredFileStorage) alone(change func() error) error {
	s.mu.RLock()
	closeWriters := s.torrent.CloseWriters
	if s.closed {
		closeWriters = nil
	}
	s.mu.RUnlock()
	s.files.Lock()
	defer s.files.Unlock()
	if closeWriters != nil {
		if err := closeWriters(); err != nil && !errors.Is(err, os.ErrClosed) {
			return err
		}
	}
	return change()
}

// filePiece is a piece in the files on the disk. The library renames a file when its last piece
// is complete, and back when a piece turns out to be damaged. Windows refuses that while the
// file is open for a peer or for checking, and the library does not try again: the finished
// file would keep its ".part" name. So the second attempt waits until nothing here uses it.
// Added in this fork.
type filePiece struct {
	storage.PieceImpl
	files *sync.RWMutex
}

func (p filePiece) ReadAt(b []byte, off int64) (int, error) {
	p.files.RLock()
	defer p.files.RUnlock()
	return p.PieceImpl.ReadAt(b, off)
}

func (p filePiece) WriteAt(b []byte, off int64) (int, error) {
	p.files.RLock()
	defer p.files.RUnlock()
	return p.PieceImpl.WriteAt(b, off)
}

// WriteTo is how the library reads a whole piece to check it. File storage always has it.
func (p filePiece) WriteTo(w io.Writer) (int64, error) {
	p.files.RLock()
	defer p.files.RUnlock()
	return p.PieceImpl.(io.WriterTo).WriteTo(w)
}

func (p filePiece) MarkComplete() error { return p.mark(p.PieceImpl.MarkComplete) }

func (p filePiece) MarkNotComplete() error { return p.mark(p.PieceImpl.MarkNotComplete) }

func (p filePiece) mark(do func() error) error {
	err := do()
	// Another program, such as a virus scanner, can have the file open too. It gets a moment.
	for try := 0; try < 5 && fileInUse(err); try++ {
		if try > 0 {
			time.Sleep(100 * time.Millisecond)
		}
		p.files.Lock()
		err = do()
		p.files.Unlock()
	}
	return err
}

func fileInUse(err error) bool {
	const sharingViolation = syscall.Errno(32)
	return runtime.GOOS == "windows" && errors.Is(err, sharingViolation)
}

type metadataPiece struct {
	known bool
	err   error
}

func (p metadataPiece) Completion() storage.Completion {
	return storage.Completion{Ok: p.known, Err: p.err}
}
func (p metadataPiece) ReadAt([]byte, int64) (int, error) {
	return 0, errors.New("download storage is not initialized")
}
func (p metadataPiece) WriteAt([]byte, int64) (int, error) {
	return 0, errors.New("download storage is not initialized")
}
func (p metadataPiece) MarkComplete() error { return errors.New("download storage is not initialized") }
func (p metadataPiece) MarkNotComplete() error {
	return errors.New("download storage is not initialized")
}
