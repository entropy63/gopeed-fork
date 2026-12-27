package bt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GopeedLab/gopeed/internal/controller"
	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/protocol/bt"
	"github.com/GopeedLab/gopeed/pkg/util"
	"github.com/RoaringBitmap/roaring/v2"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

var (
	cfg       *torrent.ClientConfig
	client    *torrent.Client
	lock      sync.Mutex
	closeCtx  context.Context
	closeFunc func()

	// Added in this fork: how many pieces are checked at once when torrents start, over all of
	// them. After a restart every torrent checks its files, and a disk gets slower, not faster,
	// when all of them read at the same time.
	pieceChecks = make(chan struct{}, 4)
)

type Fetcher struct {
	mu        sync.Mutex
	closeOnce sync.Once
	storage   *deferredFileStorage

	ctl    *controller.Controller
	config *config

	torrent       *torrent.Torrent
	meta          *fetcher.FetcherMeta
	data          *fetcherData
	seedBaseBytes int64
	// finished (added in this fork): the chosen files are complete. From then on the torrent only
	// uploads: nothing is downloaded any more and the files keep their names.
	finished bool
	// inUseSince (added in this fork): since when another program holds up the end of the download,
	// see finishDownloadLocked.
	inUseSince time.Time

	torrentReady    atomic.Bool
	torrentUpload   atomic.Bool
	torrentDropCtx  context.Context
	torrentDropFunc func()
	uploadDoneCh    chan any
}

func (f *Fetcher) Setup(ctl *controller.Controller) {
	f.ctl = ctl
	if f.meta == nil {
		f.meta = &fetcher.FetcherMeta{}
	}
	if f.data == nil {
		f.data = &fetcherData{}
	}
	f.uploadDoneCh = make(chan any, 1)
	f.torrentDropCtx, f.torrentDropFunc = context.WithCancel(context.Background())
	f.ctl.GetConfig(&f.config)
	return
}

// initClient must be called with lock held.
func (f *Fetcher) initClient() (err error) {
	if client != nil {
		return
	}

	cfg = torrent.NewDefaultClientConfig()
	cfg.Seed = true
	cfg.Bep20 = fmt.Sprintf("-GP%s-", parseBep20())
	cfg.ExtendedHandshakeClientVersion = fmt.Sprintf("Gopeed %s", base.Version)
	cfg.ListenPort = f.config.ListenPort
	cfg.NoDHT = f.config.DisableDHT
	cfg.DisablePEX = f.config.DisablePEX
	cfg.HTTPProxy = f.ctl.GetProxy(f.meta.Req.Proxy)
	dnsResolver := &DnsCacheResolver{RefreshTimeout: 5 * time.Minute}
	cfg.TrackerDialContext = dnsResolver.DialContext
	client, err = torrent.NewClient(cfg)
	if err != nil {
		return
	}

	closeCtx, closeFunc = context.WithCancel(context.Background())
	// closeClient may reset closeCtx before the goroutine runs, so pass it as an argument.
	go dnsResolver.Run(closeCtx)
	return
}

// addTorrentSpec holds lock from client initialization until the torrent is added,
// so closeClient cannot close or reset the client in between.
func (f *Fetcher) addTorrentSpec(spec *torrent.TorrentSpec) (*torrent.Torrent, bool, error) {
	lock.Lock()
	defer lock.Unlock()

	if err := f.initClient(); err != nil {
		return nil, false, err
	}
	return client.AddTorrentSpec(spec)
}

func (f *Fetcher) Resolve(req *base.Request) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.torrent != nil {
		f.safeDrop()
		f.torrent = nil
		f.storage = nil
		f.torrentReady.Store(false)
	}
	if f.meta.Req != req { // changed in this fork: usually it is the same one, which others may be reading
		f.meta.Req = req
	}
	if err := f.addTorrent(req); err != nil {
		return err
	}
	f.updateRes()
	return nil
}

func (f *Fetcher) Start() (err error) {
	return f.start(false)
}

// start opens the torrent on its files. Changed in this fork: finished says that the download has
// ended before, so that it only uploads.
func (f *Fetcher) start(finished bool) (err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.meta.Opts == nil || f.meta.Opts.Path == "" {
		return errors.New("download directory is required when starting a torrent")
	}
	if err := f.torrentDropCtx.Err(); err != nil {
		return err
	}
	if !f.torrentReady.Load() {
		if err = f.addTorrent(f.meta.Req); err != nil {
			return
		}
	}

	f.setFinished(finished)
	var absent []*torrent.File
	if finished {
		absent = f.absentUnselectedFiles()
	}

	path := f.meta.Opts.Path
	if err := os.MkdirAll(path, 0755); err != nil {
		return err
	}
	hashes, err := f.storage.bind(storage.NewFileClientOpts{
		ClientBaseDir: path,
		FilePathMaker: func(opts storage.FilePathMakerOpts) string {
			_, name := torrentFileLayout(opts.Info, *opts.File)
			return name
		},
	})
	if err != nil {
		return err
	}
	if hashes != nil {
		// File storage infers completion from final file names and sizes. Verify
		// before publishing that state, or peers can see an unverified file as
		// complete and disconnect before a damaged piece is discovered.
		// Late v2 hashes schedule their own initial checks through the library.
		changes := f.torrent.SubscribePieceStateChanges()
		defer changes.Close()
		onDisk := f.piecesOnDisk()
		check := func(i int) error {
			// A piece without a file takes no time, so a new torrent does not have to queue.
			if onDisk[i] {
				select {
				case pieceChecks <- struct{}{}:
					defer func() { <-pieceChecks }()
				case <-f.torrentDropCtx.Done():
					return f.torrentDropCtx.Err()
				}
			}
			if err := f.torrent.Piece(i).VerifyDataContext(f.torrentDropCtx); err != nil {
				return err
			}
			// VerifyDataContext can return while the result is still being
			// written to storage. Wait for it before refreshing completion.
			for {
				state := f.torrent.Piece(i).State()
				if !state.Hashing && !state.QueuedForHash && !state.Marking {
					return nil
				}
				select {
				case <-changes.Values:
				case <-f.torrentDropCtx.Done():
					return f.torrentDropCtx.Err()
				case <-f.torrent.Closed():
					return errors.New("torrent closed during verification")
				}
			}
		}
		for i, known := range hashes {
			if !known {
				continue
			}
			if err := f.torrentDropCtx.Err(); err != nil {
				return err
			}
			if err := check(i); err != nil {
				return err
			}
		}
		for i := range hashes {
			f.torrent.Piece(i).UpdateCompletion()
		}
	}
	// The download is good without that, so a failure is only logged.
	if err := f.storage.alone(f.fileChange(absent, hideUnselectedFile)); err != nil {
		f.warn(err, "hide unselected torrent files failed")
	}

	files := f.torrent.Files()
	// If the user does not specify the file to download, all files will be downloaded by default
	if f.data.Progress == nil {
		if len(f.meta.Opts.SelectFiles) == 0 {
			f.meta.Opts.SelectFiles = make([]int, len(files))
			for i := range files {
				f.meta.Opts.SelectFiles[i] = i
			}
		}
		f.data.Progress = make(fetcher.Progress, len(f.meta.Opts.SelectFiles))
	}
	if finished {
		f.logChangedFiles()
	} else {
		if len(f.meta.Opts.SelectFiles) == len(files) {
			f.torrent.DownloadAll()
		} else {
			for _, selectIndex := range f.meta.Opts.SelectFiles {
				file := files[selectIndex]
				file.Download()
			}
		}
		f.torrent.AllowDataDownload()
	}
	go f.doUpload(false)
	return
}

// setFinished must be called with f.mu held. Added in this fork.
func (f *Fetcher) setFinished(finished bool) {
	again := f.finished && !finished
	f.finished = finished
	f.inUseSince = time.Time{}
	if f.storage != nil {
		f.storage.finished.Store(finished)
	}
	if finished {
		f.data.Reselected = false
		f.torrent.DisallowDataDownload()
	}
	if !again {
		return
	}
	// A piece that got lost since then is downloaded again now, which needs the ".part" names.
	files := f.torrent.Files()
	for _, index := range f.meta.Opts.SelectFiles {
		for i := files[index].BeginPieceIndex(); i < files[index].EndPieceIndex(); i++ {
			piece := f.torrent.Piece(i)
			if state := piece.State(); state.Ok && !state.Complete {
				if err := piece.Storage().MarkNotComplete(); err != nil {
					f.warn(err, "prepare torrent files for downloading failed")
				}
			}
		}
	}
}

// warn logs what went wrong without stopping the torrent. Added in this fork.
func (f *Fetcher) warn(err error, message string) {
	if f.ctl != nil && f.ctl.Logger != nil {
		f.ctl.Logger.Warn().Err(err).Msg(message)
	}
}

// logChangedFiles writes one line if files of a finished download are gone or have another size.
// Nothing downloads them again, and otherwise only the piece map would show it. Added in this fork.
func (f *Fetcher) logChangedFiles() {
	if f.ctl == nil || f.ctl.Logger == nil {
		return
	}
	files := f.torrent.Files()
	changed := 0
	for _, index := range f.meta.Opts.SelectFiles {
		_, name := torrentFileLayout(f.torrent.Info(), files[index].FileInfo())
		info, err := os.Stat(filepath.Join(f.meta.Opts.Path, name))
		if err != nil || info.Size() != files[index].Length() {
			changed++
		}
	}
	if changed > 0 {
		f.ctl.Logger.Warn().Msgf("%d of %d files of a finished torrent are missing or have another size, torrent: %s",
			changed, len(f.meta.Opts.SelectFiles), f.torrent.InfoHash())
	}
}

// piecesOnDisk tells for every piece whether one of its files exists. Added in this fork.
func (f *Fetcher) piecesOnDisk() []bool {
	pieces := make([]bool, f.torrent.NumPieces())
	for _, file := range f.torrent.Files() {
		if file.Length() == 0 {
			continue
		}
		_, name := torrentFileLayout(f.torrent.Info(), file.FileInfo())
		name = filepath.Join(f.meta.Opts.Path, name)
		if _, err := os.Stat(name); os.IsNotExist(err) {
			if _, err := os.Stat(name + ".part"); os.IsNotExist(err) {
				continue
			}
		}
		for i := file.BeginPieceIndex(); i < file.EndPieceIndex(); i++ {
			pieces[i] = true
		}
	}
	return pieces
}

func (f *Fetcher) Pause() (err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.torrent == nil {
		return nil
	}
	f.torrent.DisallowDataDownload()
	return
}

func (f *Fetcher) Close() (err error) {
	f.closeOnce.Do(func() {
		f.torrentDropFunc()
		// Changed in this fork: see unselectedFiles.
		files, removeParts := f.drop()
		if err := files.alone(removeParts); err != nil {
			f.warn(err, "remove unselected torrent files failed")
		}
		close(f.uploadDoneCh)
	})
	return nil
}

// drop closes the torrent and returns what is left to do with its files. That can take some
// seconds, and by then f.mu is free: the progress of all tasks waits for it. Added in this fork.
func (f *Fetcher) drop() (files *deferredFileStorage, removeParts func() error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finished && f.torrentReady.Load() {
		kept, _ := f.unselectedFiles()
		removeParts = f.fileChange(kept, removeUnselectedPart)
	}
	f.safeDrop()
	f.torrentReady.Store(false)
	return f.storage, removeParts
}

func (f *Fetcher) safeDrop() {
	defer func() {
		// ignore panic
		_ = recover()
	}()

	f.torrent.Drop()
}

func (f *Fetcher) Meta() *fetcher.FetcherMeta {
	return f.meta
}

func (f *Fetcher) Stats() *fetcher.Stats {
	f.mu.Lock()
	defer f.mu.Unlock()
	var stats torrent.TorrentStats
	var pieceMap *base.PieceMap
	pieceMapReady := false
	peers := make([]*base.PeerStats, 0)
	if f.torrent != nil {
		stats = f.torrent.Stats()
		pieceMap, pieceMapReady = buildBTPieceMap(f.torrent)
		peers = buildBTPeers(f.torrent)
	} else {
		stats = torrent.TorrentStats{}
	}
	var snapshot any
	if pieceMapReady {
		snapshot = &bt.StatsSnapshot{
			SeedBytes: f.data.SeedBytes,
			SeedRatio: f.seedRadio(),
			SeedTime:  f.data.SeedTime,
			PieceMap:  pieceMap.Clone(),
		}
	}
	// When completion is temporarily unknown while anacrolix restores storage
	// or verifies pieces, the nil Snapshot tells Downloader to retain the last
	// trusted bitset instead of replacing it with an all-empty map.
	return &fetcher.Stats{
		Snapshot: snapshot,
		Runtime: &bt.StatsRuntime{
			TotalPeers:        stats.TotalPeers,
			ActivePeers:       stats.ActivePeers,
			ConnectedSeeders:  stats.ConnectedSeeders,
			ConnectedLeechers: stats.ActivePeers - stats.ConnectedSeeders,
			Peers:             peers,
		},
	}
}

// buildBTPieceMap converts anacrolix's ordered completion runs to Gopeed's
// one-bit map. ready is false until storage knows the completion state of every
// piece; this prevents initial hash checking from briefly replacing a restored
// map with an all-empty value.
func buildBTPieceMap(t *torrent.Torrent) (pieceMap *base.PieceMap, ready bool) {
	info := t.Info()
	if info == nil {
		return nil, false
	}
	pieceMap = base.NewPieceMap(info.NumPieces(), info.PieceLength)
	ready = applyBTPieceRuns(pieceMap, t.PieceStateRuns())
	return pieceMap, ready
}

func applyBTPieceRuns(pieceMap *base.PieceMap, runs []torrent.PieceStateRun) (ready bool) {
	ready = true
	pieceIndex := 0
	for _, run := range runs {
		if !run.Ok {
			ready = false
		}
		completed := run.Ok && run.Complete
		for range run.Length {
			if pieceIndex >= pieceMap.PieceCount() {
				return ready
			}
			_ = pieceMap.Update(pieceIndex, completed)
			pieceIndex++
		}
	}
	return ready && pieceIndex == pieceMap.PieceCount()
}

func buildBTPeers(t *torrent.Torrent) []*base.PeerStats {
	connections := t.PeerConns()
	totalPieces := 0
	var missingWantedPieces *roaring.Bitmap
	// Magnet torrents can connect to peers before their metadata arrives. Keep
	// those runtime peer stats, but leave completion and relevance unavailable
	// until the metadata provides a trusted total piece count.
	if info := t.Info(); info != nil {
		totalPieces = info.NumPieces()
		missingWantedPieces = btMissingWantedPieces(t.PieceStateRuns(), totalPieces)
	}
	peers := make([]*base.PeerStats, 0, len(connections))
	for _, connection := range connections {
		peerStats := connection.Stats()
		peers = append(peers, &base.PeerStats{
			Address:       safeBTPeerAddress(connection),
			Client:        btPeerClient(connection),
			DownloadSpeed: int64(peerStats.DownloadRate),
			UploadSpeed:   int64(peerStats.LastWriteUploadRate),
			PieceCount:    peerStats.RemotePieceCount,
			Completion:    btPeerCompletion(peerStats.RemotePieceCount, totalPieces),
			Relevance:     btPeerRelevance(connection.PeerPieces(), missingWantedPieces),
			Source:        normalizeBTPeerSource(connection.Discovery),
			Transport:     normalizeBTTransport(connection.Network),
		})
	}
	return peers
}

// btPeerCompletion converts anacrolix's remote piece count into the ratio the
// API exposes. A nil value distinguishes unavailable metadata from a real 0%.
func btPeerCompletion(pieceCount, totalPieces int) *float64 {
	if totalPieces <= 0 {
		return nil
	}
	if pieceCount < 0 {
		pieceCount = 0
	} else if pieceCount > totalPieces {
		pieceCount = totalPieces
	}
	completion := float64(pieceCount) / float64(totalPieces)
	return &completion
}

// btMissingWantedPieces builds the denominator used by peer relevance. Pieces
// belonging only to skipped files are excluded because their priority is none.
func btMissingWantedPieces(runs []torrent.PieceStateRun, totalPieces int) *roaring.Bitmap {
	if totalPieces <= 0 {
		return nil
	}
	missing := roaring.New()
	pieceIndex := 0
	for _, run := range runs {
		for range run.Length {
			if pieceIndex >= totalPieces {
				return nil
			}
			if run.Priority != torrent.PiecePriorityNone && !(run.Ok && run.Complete) {
				missing.Add(uint32(pieceIndex))
			}
			pieceIndex++
		}
	}
	if pieceIndex != totalPieces {
		return nil
	}
	return missing
}

// btPeerRelevance reports how much of the local wanted, missing set the remote
// peer can provide. A zero value is meaningful; nil means there is no denominator.
func btPeerRelevance(peerPieces, missingWantedPieces *roaring.Bitmap) *float64 {
	if peerPieces == nil || missingWantedPieces == nil || missingWantedPieces.IsEmpty() {
		return nil
	}
	relevantPieces := roaring.And(peerPieces, missingWantedPieces).GetCardinality()
	relevance := float64(relevantPieces) / float64(missingWantedPieces.GetCardinality())
	return &relevance
}

// A uTP socket may close between PeerConns and this snapshot. Some uTP address
// implementations panic after close, so one disappearing address must not make
// the entire stats endpoint fail.
func safeBTPeerAddress(connection *torrent.PeerConn) (address string) {
	defer func() {
		if recover() != nil {
			address = ""
		}
	}()
	if connection.RemoteAddr == nil {
		return ""
	}
	return connection.RemoteAddr.String()
}

func btPeerClient(connection *torrent.PeerConn) string {
	value := connection.PeerClientName.Load()
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

func normalizeBTPeerSource(source torrent.PeerSource) string {
	switch source {
	case torrent.PeerSourceTracker:
		return "tracker"
	case torrent.PeerSourceDhtGetPeers, torrent.PeerSourceDhtAnnouncePeer:
		return "dht"
	case torrent.PeerSourcePex:
		return "pex"
	case torrent.PeerSourceIncoming:
		return "incoming"
	case torrent.PeerSourceDirect:
		return "direct"
	case torrent.PeerSourceUtHolepunch:
		return "holepunch"
	default:
		return "unknown"
	}
}

func normalizeBTTransport(network string) string {
	network = strings.ToLower(network)
	switch {
	case strings.Contains(network, "webrtc"):
		return "webrtc"
	case strings.Contains(network, "udp"):
		// anacrolix labels uTP sockets with their underlying udp network.
		return "utp"
	case strings.Contains(network, "tcp"):
		return "tcp"
	default:
		return "unknown"
	}
}

func (f *Fetcher) Progress() fetcher.Progress {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.torrentReady.Load() {
		return append(fetcher.Progress(nil), f.data.Progress...)
	}
	pieceSize := f.torrent.Info().PieceLength
	var offset int64
	var verified []verifiedByteRange
	for _, run := range f.torrent.PieceStateRuns() {
		end := offset + int64(run.Length)*pieceSize
		if pieceVerified(run.PieceState) {
			verified = append(verified, verifiedByteRange{start: offset, end: end})
		}
		offset = end
	}
	files := f.torrent.Files()
	for i := range f.data.Progress {
		selectIndex := f.meta.Opts.SelectFiles[i]
		file := files[selectIndex]
		if f.finished {
			// Added in this fork: a piece that can no longer be uploaded does not undo this.
			f.data.Progress[i] = file.Length()
			continue
		}
		f.data.Progress[i] = verifiedFileBytes(verified, file.Offset(), file.Length())
	}
	return append(fetcher.Progress(nil), f.data.Progress...)
}

type verifiedByteRange struct {
	start, end int64
}

func verifiedFileBytes(verified []verifiedByteRange, offset, length int64) int64 {
	first := sort.Search(len(verified), func(i int) bool { return verified[i].end > offset })
	fileEnd := offset + length
	var completed int64
	for _, run := range verified[first:] {
		if run.start >= fileEnd {
			break
		}
		completed += min(fileEnd, run.end) - max(offset, run.start)
	}
	return completed
}

func pieceVerified(state torrent.PieceState) bool {
	return state.Ok && state.Complete && !state.Hashing && !state.QueuedForHash
}

func (f *Fetcher) Wait() error {
	f.mu.Lock()
	var closed <-chan struct{}
	if f.torrent != nil {
		closed = f.torrent.Closed()
	}
	f.mu.Unlock()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-f.torrentDropCtx.Done():
			return nil
		case <-closed:
			return nil
		case <-ticker.C:
			done, err := f.finishDownload()
			if done || err != nil {
				return err
			}
		}
	}
}

func (f *Fetcher) finishDownload() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.finishDownloadLocked()
}

func (f *Fetcher) finishDownloadLocked() (bool, error) {
	if !f.torrentReady.Load() || f.meta.Opts == nil || len(f.meta.Opts.SelectFiles) == 0 || !f.isDoneLocked() {
		return false, nil
	}
	if f.finished {
		return true, nil
	}
	// Changed in this fork: see unselectedFiles. There is one attempt each time, because the progress
	// of all tasks waits for f.mu. If another program has a file open, the download is not finished
	// yet: Wait and doUpload come back within a second, and give up after inUseLimit.
	kept, unneeded := f.unselectedFiles()
	var hideErr error
	err := f.storage.tryAlone(f.fileChange(unneeded, removeUnselectedFile))
	if err == nil {
		hideErr = f.storage.tryAlone(f.fileChange(kept, hideUnselectedFile))
	}
	if fileInUse(err) || fileInUse(hideErr) {
		if f.inUseSince.IsZero() {
			f.inUseSince = time.Now()
		}
		if time.Since(f.inUseSince) < inUseLimit {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	f.setFinished(true)
	if hideErr != nil {
		f.warn(hideErr, "hide unselected torrent files failed")
	}
	return true, nil
}

// unselectedFiles returns the files that the user did not choose. A piece can hold the end of one
// file and the beginning of the next, so a chosen file can bring a part of its neighbour with it.
// The piece can only be uploaded as long as that part is there. So those files are kept as ".part"
// while the torrent is open here and removed when it is closed. The others are not needed once the
// download has finished. Added in this fork.
func (f *Fetcher) unselectedFiles() (kept, unneeded []*torrent.File) {
	if f.meta.Opts == nil || len(f.meta.Opts.SelectFiles) == 0 {
		return nil, nil
	}
	files := f.torrent.Files()
	selected := make(map[int]bool, len(f.meta.Opts.SelectFiles))
	// Only the first and the last piece of a file can hold something of another file.
	outer := make(map[int]bool)
	for _, i := range f.meta.Opts.SelectFiles {
		selected[i] = true
		if files[i].Length() > 0 {
			outer[files[i].BeginPieceIndex()] = true
			outer[files[i].EndPieceIndex()-1] = true
		}
	}
	// What was there before another choice belongs to the user.
	for _, i := range f.data.Earlier {
		selected[i] = true
	}
	for i, file := range files {
		switch {
		case selected[i]:
		case file.Length() > 0 && (outer[file.BeginPieceIndex()] || outer[file.EndPieceIndex()-1]):
			kept = append(kept, file)
		default:
			unneeded = append(unneeded, file)
		}
	}
	return kept, unneeded
}

// absentUnselectedFiles returns the unselected files that do not exist under their final name.
// Opening a finished torrent creates its empty files, and checking it gives a small neighbour its
// final name. Only those are hidden again: a file that was there already can be the user's own.
// Added in this fork.
func (f *Fetcher) absentUnselectedFiles() (absent []*torrent.File) {
	kept, unneeded := f.unselectedFiles()
	for _, file := range append(kept, unneeded...) {
		_, name := torrentFileLayout(f.torrent.Info(), file.FileInfo())
		if _, err := os.Stat(filepath.Join(f.meta.Opts.Path, name)); os.IsNotExist(err) {
			absent = append(absent, file)
		}
	}
	return absent
}

// finalFiles returns the numbers of the files that exist under their final name. In a finished
// torrent those are the chosen ones and whatever the user put there himself. Added in this fork.
func (f *Fetcher) finalFiles() (present []int) {
	for i, file := range f.torrent.Files() {
		_, name := torrentFileLayout(f.torrent.Info(), file.FileInfo())
		if _, err := os.Stat(filepath.Join(f.meta.Opts.Path, name)); err == nil {
			present = append(present, i)
		}
	}
	return present
}

// fileChange returns a function that runs change for files of the torrent, or nil if there are
// none. It is for alone and tryAlone of the storage, because Windows does not rename or remove an
// open file. It needs f.mu only now, not when it runs. Added in this fork.
func (f *Fetcher) fileChange(files []*torrent.File, change func(downloadDir, torrentRoot, torrentPath string) error) func() error {
	if len(files) == 0 {
		return nil
	}
	info, downloadDir := f.torrent.Info(), f.meta.Opts.Path
	return func() error {
		for _, file := range files {
			root, name := torrentFileLayout(info, file.FileInfo())
			if err := change(downloadDir, root, name); err != nil {
				return err
			}
		}
		return nil
	}
}

// Match the file storage layout, including its NoName convention for rootless
// torrents. File.Path() always prepends BestName, even when storage omits it.
func torrentFileLayout(info *metainfo.Info, file metainfo.FileInfo) (root, name string) {
	parts := file.BestPath()
	if info.BestName() != metainfo.NoName {
		if len(parts) > 0 {
			root = info.BestName()
		}
		parts = append([]string{info.BestName()}, parts...)
	}
	// A v2 file tree can itself have a named root without an extra name wrapper.
	if root == "" && info.HasV2() && len(info.FileTree.Dir) == 1 {
		for dir, tree := range info.FileTree.Dir {
			if tree.IsDir() {
				root = dir
			}
		}
	}
	return root, filepath.Join(parts...)
}

// removeUnselectedFile removes a file under its final and its ".part" name.
func removeUnselectedFile(downloadDir, torrentRoot, torrentPath string) error {
	return removeTorrentFile(downloadDir, torrentRoot, torrentPath, "", ".part")
}

// removeUnselectedPart leaves a file with the final name alone. Added in this fork.
func removeUnselectedPart(downloadDir, torrentRoot, torrentPath string) error {
	return removeTorrentFile(downloadDir, torrentRoot, torrentPath, ".part")
}

// hideUnselectedFile renames a file to its ".part" name. Reading the torrent finds it under both
// names. An empty file, or one that exists under both names, is removed. Added in this fork.
func hideUnselectedFile(downloadDir, torrentRoot, torrentPath string) error {
	if !filepath.IsLocal(torrentPath) {
		return fmt.Errorf("invalid torrent file path %q", torrentPath)
	}
	name := filepath.Join(downloadDir, torrentPath)
	info, err := os.Lstat(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if _, err := os.Lstat(name + ".part"); err == nil || info.Size() == 0 {
		return removeTorrentFile(downloadDir, torrentRoot, torrentPath, "")
	}
	return os.Rename(name, name+".part")
}

// removeTorrentFile removes a file under its name with each of the suffixes.
// Preserve the actual torrent root, or the download directory for rootless
// torrents. Only prune empty directories strictly below that boundary.
func removeTorrentFile(downloadDir, torrentRoot, torrentPath string, suffixes ...string) error {
	if !filepath.IsLocal(torrentPath) || (torrentRoot != "" && !filepath.IsLocal(torrentRoot)) {
		return fmt.Errorf("invalid torrent file path %q", torrentPath)
	}
	root := filepath.Join(downloadDir, torrentRoot)
	name := filepath.Join(downloadDir, torrentPath)
	rel, err := filepath.Rel(root, name)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return fmt.Errorf("torrent file %q is outside cleanup root %q", name, root)
	}
	for _, suffix := range suffixes {
		candidate := name + suffix
		if err := util.SafeRemove(candidate); err != nil {
			return fmt.Errorf("remove unselected torrent file %q: %w", candidate, err)
		}
	}
	for dir := filepath.Dir(name); dir != root && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read torrent directory %q: %w", dir, err)
		}
		if len(entries) != 0 {
			break
		}
		if err := util.SafeRemove(dir); err != nil {
			return fmt.Errorf("remove empty torrent directory %q: %w", dir, err)
		}
	}
	return nil
}

func (f *Fetcher) isDone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isDoneLocked()
}

func (f *Fetcher) isDoneLocked() bool {
	if f.meta.Opts == nil || f.torrent == nil {
		return false
	}
	if f.finished {
		return true
	}
	for _, index := range f.meta.Opts.SelectFiles {
		file := f.torrent.Files()[index]
		for i := file.BeginPieceIndex(); i < file.EndPieceIndex(); i++ {
			state := f.torrent.Piece(i).State()
			if !pieceVerified(state) {
				return false
			}
		}
	}
	return true
}

// Patch modifies the BT task settings.
// Invalid file indices are silently ignored.
func (f *Fetcher) Patch(req *base.Request, opts *base.Options) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.meta.Opts == nil {
		f.meta.Opts = &base.Options{}
	}
	if opts == nil {
		return nil
	}

	if opts.SelectFiles != nil {
		selectFiles := opts.SelectFiles

		// Get file count from resource metadata
		fileCount := 0
		if f.meta.Res != nil {
			fileCount = len(f.meta.Res.Files)
		}

		// Filter out invalid indices (silently ignore)
		validSelectFiles := make([]int, 0, len(selectFiles))
		for _, idx := range selectFiles {
			if idx >= 0 && idx < fileCount {
				validSelectFiles = append(validSelectFiles, idx)
			}
		}

		if f.torrent != nil {
			files := f.torrent.Files()

			// Added in this fork: another choice makes a finished torrent download again.
			if f.finished {
				f.data.Earlier = f.finalFiles()
				f.setFinished(false)
				f.data.Reselected = true
				f.torrent.AllowDataDownload()
			}

			// Cancel all current file downloads first
			f.torrent.CancelPieces(0, f.torrent.NumPieces())

			// Apply new file selection
			if len(validSelectFiles) == len(files) {
				f.torrent.DownloadAll()
			} else {
				for _, selectIndex := range validSelectFiles {
					file := files[selectIndex]
					file.Download()
				}
			}
		}

		f.meta.Opts.SelectFiles = validSelectFiles
		// Recalculate the resource size based on new selection
		if f.meta.Res != nil {
			f.meta.Res.CalcSize(validSelectFiles)
		}
		// Reset progress tracking for new file selection
		f.data.Progress = make(fetcher.Progress, len(validSelectFiles))
	}

	return nil
}

func (f *Fetcher) updateRes() {
	res := &base.Resource{
		Range: true,
		Files: make([]*base.FileInfo, len(f.torrent.Files())),
		Hash:  f.torrent.InfoHash().String(),
	}
	// Use the same root classification as storage (v2 single files have Length == 0).
	if files := f.torrent.Files(); len(files) > 0 {
		res.Name, _ = torrentFileLayout(f.torrent.Info(), files[0].FileInfo())
	}
	for i, file := range f.torrent.Files() {
		res.Files[i] = &base.FileInfo{
			Name: filepath.Base(file.DisplayPath()),
			Path: util.Dir(file.DisplayPath()),
			Size: file.Length(),
		}
	}
	res.CalcSize(nil)
	f.meta.Res = res
	if f.meta.Opts != nil {
		f.meta.Opts.InitSelectFiles(len(res.Files))
	}
}

// Upload is called for a download that has finished before.
func (f *Fetcher) Upload() (err error) {
	return f.start(!f.data.Reselected)
}

func (f *Fetcher) doUpload(fromUpload bool) {
	f.mu.Lock()
	if !f.torrentUpload.CompareAndSwap(false, true) {
		f.mu.Unlock()
		return
	}
	f.seedBaseBytes = f.data.SeedBytes
	initialTime := f.data.SeedTime
	torrentClosed := f.torrent.Closed()
	f.mu.Unlock()
	var doneTime int64
	tidyFailed := false
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-f.torrentDropCtx.Done():
			return
		case <-torrentClosed:
			return
		case <-ticker.C:
			f.mu.Lock()
			if !f.torrentReady.Load() {
				f.mu.Unlock()
				continue
			}
			f.refreshSeedBytesLocked()
			// Changed in this fork: what follows the end of a download happens here if Wait has
			// not done it yet. The seed limit can be reached already, and Close removes the parts
			// of unselected files only from a finished torrent; and after another choice for a
			// finished task nobody calls Wait. If it fails, Wait reports that, and it is not
			// tried here again.
			done := fromUpload || tidyFailed && f.isDoneLocked()
			if !done {
				var err error
				if done, err = f.finishDownloadLocked(); err != nil {
					f.warn(err, "tidy up after the torrent download failed")
				}
				tidyFailed = err != nil
			}
			if !done {
				f.mu.Unlock()
				continue
			}
			if doneTime == 0 {
				doneTime = time.Now().Unix()
			}
			f.data.SeedTime = initialTime + time.Now().Unix() - doneTime
			stop := !f.config.SeedKeep && ((f.config.SeedRatio > 0 && f.seedRadio() >= f.config.SeedRatio) || (f.config.SeedTime > 0 && f.data.SeedTime >= f.config.SeedTime))
			f.mu.Unlock()
			if stop {
				f.Close()
				return
			}
		}
	}
}

// Get torrent stats maybe panic, see https://github.com/anacrolix/torrent/issues/972
func (f *Fetcher) torrentStats() torrent.TorrentStats {
	defer func() {
		if r := recover(); r != nil {
			// ignore panic
		}
	}()

	return f.torrent.Stats()
}

func (f *Fetcher) UploadedBytes() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.torrentReady.Load() && f.torrentUpload.Load() {
		f.refreshSeedBytesLocked()
	}
	return f.data.SeedBytes
}

func (f *Fetcher) refreshSeedBytesLocked() {
	stats := f.torrentStats()
	f.data.SeedBytes = max(f.data.SeedBytes, f.seedBaseBytes+stats.BytesWrittenData.Int64())
}

func (f *Fetcher) ReceivedBytes() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.torrentReady.Load() {
		return 0
	}
	stats := f.torrentStats()
	return stats.BytesReadUsefulData.Int64()
}

func (f *Fetcher) WaitUpload() (err error) {
	<-f.uploadDoneCh
	return nil
}

// TypeRequest and TypeOptions are for fetcher.MetaTyper. Added in this fork.
func (f *Fetcher) TypeRequest() {
	if f.meta.Req != nil {
		_ = base.ParseReqExtra[bt.ReqExtra](f.meta.Req)
	}
}

func (f *Fetcher) TypeOptions() {}

func (f *Fetcher) addTorrent(req *base.Request) (err error) {
	f.ctl.GetConfig(&f.config)
	if err = base.ParseReqExtra[bt.ReqExtra](req); err != nil {
		return
	}
	schema := util.ParseSchema(req.URL)
	privateTorrent := false
	var spec *torrent.TorrentSpec
	if schema == "MAGNET" {
		spec, err = torrent.TorrentSpecFromMagnetUri(req.URL)
		if err != nil {
			return
		}
	} else {
		var reader io.Reader
		if schema == "FILE" {
			fileUrl, _ := url.Parse(req.URL)
			filePath := fileUrl.Path
			if runtime.GOOS == "windows" && len(filePath) > 2 && filePath[0] == '/' && filePath[2] == ':' {
				filePath = filePath[1:]
			}
			filePath = filepath.FromSlash(filePath)
			reader, err = os.Open(filePath)
			if err != nil {
				return
			}
			defer reader.(io.Closer).Close()
		} else if schema == "DATA" {
			_, data := util.ParseDataUri(req.URL)
			reader = bytes.NewBuffer(data)
		} else {
			reader, err = os.Open(req.URL)
			if err != nil {
				return
			}
			defer reader.(io.Closer).Close()
		}

		var metaInfo *metainfo.MetaInfo
		metaInfo, err = metainfo.Load(reader)
		// Hotfix for https://github.com/anacrolix/torrent/issues/992, ignore "expected EOF" error
		// TODO remove this after the issue is fixed
		// Changed in this fork: a torrent that is cut off says "unexpected EOF" and there is
		// nothing to go on with. Only what comes after a whole torrent is let through.
		if metaInfo == nil || (err != nil && (!strings.Contains(err.Error(), "expected EOF") ||
			strings.Contains(err.Error(), "unexpected EOF"))) {
			return fmt.Errorf("%w: %w", fetcher.ErrDamagedTorrent, err)
		}

		info, er := metaInfo.UnmarshalInfo()
		if er != nil {
			return fmt.Errorf("%w: %w", fetcher.ErrDamagedTorrent, er)
		}

		if info.Private != nil && *info.Private {
			privateTorrent = true
		}
		spec, err = torrent.TorrentSpecFromMetaInfoErr(metaInfo)
		if err != nil {
			return fmt.Errorf("%w: %w", fetcher.ErrDamagedTorrent, err)
		}
	}
	// Do not add external tracker to a private torrent.
	if !privateTorrent {
		// use map to deduplicate
		trackers := make(map[string]bool)
		if req.Extra != nil {
			extra := req.Extra.(*bt.ReqExtra)
			if len(extra.Trackers) > 0 {
				for _, tracker := range extra.Trackers {
					trackers[tracker] = true
				}
			}
		}
		for _, tracker := range f.config.effectiveTrackers() {
			trackers[tracker] = true
		}
		if len(trackers) > 0 {
			for tracker := range trackers {
				spec.Trackers = append(spec.Trackers, []string{tracker})
			}
		}
	}
	s := &deferredFileStorage{}
	spec.Storage = s
	var added bool
	f.torrent, added, err = f.addTorrentSpec(spec)
	if err != nil {
		return err
	}
	if !added {
		f.torrent = nil
		return errors.New("torrent is already active")
	}
	f.storage = s
	f.torrent.DisallowDataDownload()
	// Extra trackers must be available while magnet metadata is still missing;
	// they may be the only way to discover a peer that can provide it.
	select {
	case <-f.torrent.GotInfo():
	case <-f.torrentDropCtx.Done():
		f.safeDrop()
		return f.torrentDropCtx.Err()
	case <-f.torrent.Closed():
		return errors.New("torrent closed during resolution")
	}
	// Added in this fork: a torrent decides nothing outside its own folder.
	if err := checkTorrentNames(f.torrent); err != nil {
		f.safeDrop()
		f.torrent = nil
		f.storage = nil
		return err
	}
	f.torrentReady.Store(true)

	return
}

// checkTorrentNames looks at the names as they are in the torrent. Joining them would
// already have resolved a ".." that leaves the folder of the torrent.
func checkTorrentNames(t *torrent.Torrent) error {
	check := func(name string) error {
		if util.LeavesFolder(name) {
			return fetcher.ErrUnsafeName
		}
		if runtime.GOOS == "windows" && util.WindowsMisreads(name) {
			return fetcher.ErrWindowsName
		}
		return nil
	}
	info := t.Info()
	if name := info.BestName(); name != metainfo.NoName {
		if err := check(name); err != nil {
			return err
		}
	}
	for _, file := range t.Files() {
		fileInfo := file.FileInfo()
		for _, part := range fileInfo.BestPath() {
			if err := check(part); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *Fetcher) seedRadio() float64 {
	var bytesRead int64
	if f.Meta().Res != nil {
		bytesRead = f.Meta().Res.Size
	} else {
		bytesRead = 0
	}
	if bytesRead <= 0 {
		return 0
	}

	return float64(f.data.SeedBytes) / float64(bytesRead)
}

type fetcherData struct {
	Progress  fetcher.Progress
	SeedBytes int64
	// SeedTime is the time in seconds to seed after downloading is complete.
	SeedTime int64
	// Reselected (added in this fork): other files were chosen after the download had finished, so
	// some of them can still be missing at the next start. Over once all of them are complete.
	Reselected bool
	// Earlier (added in this fork): the numbers of the files that were on the disk before that.
	// They stay there even if they are not chosen any more.
	Earlier []int `json:",omitempty"`
}

func closeClient() error {
	lock.Lock()
	defer lock.Unlock()

	if closeFunc != nil {
		closeFunc()
	}
	if client != nil {
		errs := client.Close()
		if len(errs) > 0 {
			return errs[0]
		}
		client = nil
		closeCtx = nil
		closeFunc = nil
	}
	return nil
}

type FetcherManager struct {
}

func (fm *FetcherManager) Name() string {
	return "bt"
}

func (fm *FetcherManager) Filters() []*fetcher.SchemeFilter {
	return []*fetcher.SchemeFilter{
		{
			Type:    fetcher.FilterTypeUrl,
			Pattern: "MAGNET",
		},
		{
			Type:    fetcher.FilterTypeFile,
			Pattern: "TORRENT",
		},
		{
			Type:    fetcher.FilterTypeBase64,
			Pattern: "APPLICATION/X-BITTORRENT",
		},
	}
}

func (fm *FetcherManager) Build() fetcher.Fetcher {
	return &Fetcher{}
}

func (fm *FetcherManager) ParseName(u string) string {
	var name string
	url, err := url.Parse(u)
	if err != nil {
		return ""
	}

	params := url.Query()
	if params.Get("dn") != "" {
		return params.Get("dn")
	}
	if params.Get("xt") != "" {
		xt := strings.Split(params.Get("xt"), ":")
		return xt[len(xt)-1]
	}
	return name
}

func (fm *FetcherManager) AutoRename() bool {
	return false
}

func (fm *FetcherManager) DefaultConfig() any {
	return &config{
		TrackerSubscribeURLs: append([]string{}, defaultTrackerSubscribeURLs...),
		AutoUpdateTrackers:   true,
		CustomTrackers:       []string{},
		ConfigState: fetcher.ConfigState[state]{State: state{
			TrackerSources:              map[string][]string{},
			TrackerSubscriptionStatuses: map[string]trackerSubscriptionStatus{},
		}},
		ListenPort: 0,
		SeedKeep:   false,
		SeedRatio:  1.0,
		SeedTime:   120 * 60,
		SeedOff:    false,
		DisableDHT: false,
		DisablePEX: false,
	}
}

func (fm *FetcherManager) Store(f fetcher.Fetcher) (data any, err error) {
	_f := f.(*Fetcher)
	_f.mu.Lock()
	defer _f.mu.Unlock()
	snapshot := *_f.data
	snapshot.Progress = append(fetcher.Progress(nil), snapshot.Progress...)
	return &snapshot, nil
}

func (fm *FetcherManager) Restore() (v any, f func(meta *fetcher.FetcherMeta, v any) fetcher.Fetcher) {
	return &fetcherData{}, func(meta *fetcher.FetcherMeta, v any) fetcher.Fetcher {
		return &Fetcher{
			meta: meta,
			data: v.(*fetcherData),
		}
	}
}

func (fm *FetcherManager) Close() error {
	return closeClient()
}

// parse version to bep20 format, fixed length 4, if not enough, fill 0
func parseBep20() string {
	s := strings.ReplaceAll(base.Version, ".", "")
	if len(s) < 4 {
		s += strings.Repeat("0", 4-len(s))
	}
	return s
}
