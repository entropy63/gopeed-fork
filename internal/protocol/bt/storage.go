package bt

import (
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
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
	// Added in this fork: which pieces are complete. The library keeps this in memory as well.
	completion storage.PieceCompletion
	// Added in this fork: the chosen files are complete, so they keep their names from now on.
	finished atomic.Bool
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
				return filePiece{s.torrent.PieceWithHash(p, hash), s, p.Index()}
			}
			return filePiece{s.torrent.Piece(p), s, p.Index()}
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
	if opts.PieceCompletion == nil {
		opts.PieceCompletion = storage.NewMapPieceCompletion()
	}
	opts.PieceCompletion = lastingCompletion{opts.PieceCompletion}
	s.completion = opts.PieceCompletion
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
	err = errors.Join(err, s.owner.Close())
	// Added in this fork: a block that is being read for a peer still has its file open. Whoever
	// closes this storage may delete the files next, which Windows refuses until that is over.
	s.files.Lock()
	s.files.Unlock() //nolint:staticcheck // only waits
	return err
}

// alone runs change while no file of the torrent is open here. If another program has one open, it
// tries again for up to three seconds, so change can run more than once, and the caller should
// hold no lock that others wait for. Added in this fork.
func (s *deferredFileStorage) alone(change func() error) error {
	return untilFree(func() error { return s.tryAlone(change) })
}

// tryAlone is alone with one attempt only. Files that are being written stay open between two
// writes, so they are closed first; the next write opens them again. Added in this fork.
func (s *deferredFileStorage) tryAlone(change func() error) error {
	if change == nil {
		return nil
	}
	if s == nil { // nothing is open here
		return change()
	}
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

// lastingCompletion knows which pieces are complete, also after the storage has been closed.
//
// Closing a torrent waits until no piece is being read, but not until the result of a check has
// been written down. So the library can be in the middle of MarkComplete when the storage closes,
// and it then asks for all pieces of the file. The library's own memory is emptied by Close and
// answers for fewer pieces than it was asked for. The library takes that for a mistake in itself
// and panics, in a goroutine of its own, which ends the whole program.
//
// Here Close leaves everything as it is, and the memory goes with the torrent. GetRange of the
// memory inside is hidden on purpose: without it the library asks for one piece after the other,
// so it always gets as many answers as it wants. Added in this fork.
type lastingCompletion struct {
	storage.PieceCompletion
}

func (lastingCompletion) Close() error { return nil }

// Persistent has to be there: a memory that does not say so counts as kept on the disk, and then
// the files are flushed after every piece.
func (lastingCompletion) Persistent() bool { return false }

// filePiece is a piece in the files on the disk. The library renames a file when its last piece
// is complete, and back when a piece turns out to be damaged. Windows refuses that while the
// file is open for a peer or for checking, and the library does not try again: the finished
// file would keep its ".part" name. So the second attempt waits until nothing here uses it.
// Added in this fork.
type filePiece struct {
	storage.PieceImpl
	store *deferredFileStorage
	index int
}

func (p filePiece) ReadAt(b []byte, off int64) (int, error) {
	p.store.files.RLock()
	defer p.store.files.RUnlock()
	return p.PieceImpl.ReadAt(b, off)
}

func (p filePiece) WriteAt(b []byte, off int64) (int, error) {
	p.store.files.RLock()
	defer p.store.files.RUnlock()
	return p.PieceImpl.WriteAt(b, off)
}

// WriteTo is how the library reads a whole piece to check it. File storage always has it.
func (p filePiece) WriteTo(w io.Writer) (int64, error) {
	p.store.files.RLock()
	defer p.store.files.RUnlock()
	return p.PieceImpl.(io.WriterTo).WriteTo(w)
}

func (p filePiece) MarkComplete() error { return p.mark(p.PieceImpl.MarkComplete) }

// MarkNotComplete is also called for a piece that can no longer be read, by a peer's request or
// by the check at a start. The library then takes the final name from every file of the piece.
// Once the download has finished, the piece is only no longer offered to peers.
func (p filePiece) MarkNotComplete() error {
	if p.store.finished.Load() {
		return p.store.completion.Set(metainfo.PieceKey{InfoHash: p.store.hash, Index: p.index}, g.Some(false))
	}
	return p.mark(p.PieceImpl.MarkNotComplete)
}

func (p filePiece) mark(do func() error) error {
	err := do()
	if !fileInUse(err) {
		return err
	}
	return untilFree(func() error {
		p.store.files.Lock()
		defer p.store.files.Unlock()
		return do()
	})
}

// inUseLimit is how long a file that another program has open, such as a virus scanner, holds up
// what is to be done with it.
const inUseLimit = 3 * time.Second

// untilFree tries again until inUseLimit while Windows refuses because a file is open.
func untilFree(do func() error) error {
	begun := time.Now()
	err := do()
	for fileInUse(err) && time.Since(begun) < inUseLimit {
		time.Sleep(100 * time.Millisecond)
		err = do()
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
