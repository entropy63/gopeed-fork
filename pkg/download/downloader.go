package download

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	gohttp "net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	internalblob "github.com/GopeedLab/gopeed/internal/blob"
	"github.com/GopeedLab/gopeed/internal/controller"
	"github.com/GopeedLab/gopeed/internal/fetcher"
	"github.com/GopeedLab/gopeed/internal/logger"
	"github.com/GopeedLab/gopeed/internal/tempfiles"
	webviewproxy "github.com/GopeedLab/gopeed/internal/webview/proxy"
	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/protocol/ftp"
	"github.com/GopeedLab/gopeed/pkg/protocol/http"
	"github.com/GopeedLab/gopeed/pkg/util"
	gonanoid "github.com/matoous/go-nanoid/v2"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/pkgerrors"
)

const (
	uploadCheckpointInterval = 30 * time.Second

	// task info bucket
	bucketTask      = "task"
	bucketTaskGroup = "task_group"
	// task download data bucket
	bucketSave = "save"
	// task statistics snapshot bucket
	bucketTaskStats = "task_stats"
	// protocol-level shared client state bucket
	bucketProtocolState = "protocol_state"
	bucketProtocolJobs  = "protocol_jobs"
	// downloader config bucket
	bucketConfig = "config"
	// downloader extension bucket
	bucketExtension = "extension"
	// downloader extension storage bucket
	bucketExtensionStorage = "extension_storage"
)

var (
	ErrTaskNotFound        = errors.New("task not found")
	ErrUnSupportedProtocol = errors.New("unsupported protocol")
)

type Listener func(event *Event)

// ExtractStatus represents the current status of archive extraction
type ExtractStatus string

const (
	// ExtractStatusNone indicates extraction has not started
	ExtractStatusNone ExtractStatus = ""
	// ExtractStatusQueued indicates extraction is waiting in the queue
	ExtractStatusQueued ExtractStatus = "queued"
	// ExtractStatusWaitingParts indicates waiting for other multi-part archive parts to complete
	ExtractStatusWaitingParts ExtractStatus = "waitingParts"
	// ExtractStatusExtracting indicates extraction is in progress
	ExtractStatusExtracting ExtractStatus = "extracting"
	// ExtractStatusDone indicates extraction completed successfully
	ExtractStatusDone ExtractStatus = "done"
	// ExtractStatusError indicates extraction failed
	ExtractStatusError ExtractStatus = "error"
)

type Progress struct {
	// Total download time(ns)
	Used int64 `json:"used"`
	// Download speed(bytes/s)
	Speed int64 `json:"speed"`
	// Downloaded size(bytes)
	Downloaded int64 `json:"downloaded"`
	// Uploaded speed(bytes/s)
	UploadSpeed int64 `json:"uploadSpeed"`
	// Uploaded size(bytes)
	Uploaded int64 `json:"uploaded"`
	// ExtractStatus indicates the current status of archive extraction
	ExtractStatus ExtractStatus `json:"extractStatus"`
	// ExtractProgress is the percentage of extraction completed (0-100)
	ExtractProgress int `json:"extractProgress"`
	// ExtractMessage says why unpacking failed or why the archive was kept (added in this fork)
	ExtractMessage string `json:"extractMessage,omitempty"`
	// ExtractCode is ExtractMessage in one word (added in this fork)
	ExtractCode FailCode `json:"extractCode,omitempty"`
	// MultiPartBaseName is set for multi-part archives to group related parts
	MultiPartBaseName string `json:"multiPartBaseName,omitempty"`
	// MultiPartNumber is the part number for multi-part archives (1-indexed)
	MultiPartNumber int `json:"multiPartNumber,omitempty"`
	// MultiPartIsFirst indicates if this is the first part of a multi-part archive
	MultiPartIsFirst bool `json:"multiPartIsFirst,omitempty"`
}

type Downloader struct {
	backgroundCtx       context.Context
	cancelBackground    context.CancelFunc
	protocolJobs        *protocolScheduler
	tempFiles           *tempfiles.Scope
	webviewProfilesLock sync.Mutex
	webviewProfiles     map[string]*extensionWebViewProfile
	webviewProxyLock    sync.Mutex
	webviewProxy        *webviewproxy.Server
	Logger              *logger.Logger
	ExtensionLogger     *logger.Logger

	cfg            *DownloaderConfig
	fetcherCache   map[string]fetcher.Fetcher
	resolveStates  map[string]*resolveState
	storage        Storage
	tasks          []*Task
	waitTasks      []*Task
	groups         map[string]*TaskGroup
	creatingGroups map[string]struct{}
	deletingTasks  map[string]*Task
	watchedTasks   sync.Map
	listener       atomic.Pointer[Listener]

	// The order in which locks are taken (written down in this fork). Whoever holds one may
	// only take those further down:
	//
	//	d.lock (the list and the queue), task.lock, task.lifetime.mu, task.statusLock
	//	what a protocol locks itself, such as Fetcher.mu of a torrent
	//	d.configLock (one change of the settings at a time, also while they are stored)
	//	d.settingsLock, d.extensionsLock, d.after.lock (nothing else is locked while they are held)
	//
	// d.unpackLock is taken with none of them held, and only task.statusLock while it is.
	//
	// With d.lock held the lock of a task is only tried, never waited for: it can be in use
	// for as long as a server takes to answer. For the same reason d.configLock, which is
	// held over the disk, is not taken with d.lock held; settings() does not need it.
	//
	// task.statusLock is also held while the metadata of a task is changed or written out, as
	// the list of tasks is. What a protocol itself finds out, such as the size or the files, it
	// still writes under its own lock only: a list can show an old number for a moment.
	//
	// One thing goes against the order: an extension's onError may continue the task, which
	// takes d.lock with task.lock held. That cannot lock up, because of the rule above.
	//
	// A torrent that ends or is closed holds its own lock until none of its files is being
	// read here, but not while it waits for another program that has one open. Pausing it to
	// make room, which is done with d.lock held, and reading its progress, with
	// task.statusLock held, wait for that. Checking files takes longer, but then task.lock is
	// held as well, and both leave the task alone.
	lock               *sync.Mutex
	configLock         *sync.RWMutex
	settingsLock       sync.RWMutex // added in this fork, see settings
	extensionsLock     sync.RWMutex // added in this fork, see extensionList
	fetcherMapLock     *sync.RWMutex
	checkDuplicateLock *sync.Mutex
	closed             atomic.Bool
	after              afterState             // added in this fork, see after.go
	doorChanged        atomic.Pointer[func()] // added in this fork, see door.go
	unpackLock         sync.Mutex             // added in this fork, see claimUnpack

	// claimedExtractions tracks which multi-part archives have been claimed for extraction
	// Key: fullBaseName (e.g., "/path/archive.7z"), Value: taskID that claimed it
	claimedExtractions sync.Map

	extensions       []*Extension
	extensionGitLock sync.Mutex
	extensionGitWG   sync.WaitGroup
	blob             *internalblob.Registry
}

func NewDownloader(cfg *DownloaderConfig) *Downloader {
	if cfg == nil {
		cfg = &DownloaderConfig{}
	}
	cfg.Init()

	backgroundCtx, cancelBackground := context.WithCancel(context.Background())
	d := &Downloader{
		backgroundCtx:    backgroundCtx,
		cancelBackground: cancelBackground,
		cfg:              cfg,
		fetcherCache:     make(map[string]fetcher.Fetcher),
		resolveStates:    make(map[string]*resolveState),
		waitTasks:        make([]*Task, 0),
		groups:           make(map[string]*TaskGroup),
		creatingGroups:   make(map[string]struct{}),
		deletingTasks:    make(map[string]*Task),
		storage:          cfg.Storage,

		lock:               &sync.Mutex{},
		configLock:         &sync.RWMutex{},
		fetcherMapLock:     &sync.RWMutex{},
		checkDuplicateLock: &sync.Mutex{},

		extensions: make([]*Extension, 0),
	}

	zerolog.ErrorStackMarshaler = pkgerrors.MarshalStack
	d.Logger = logger.NewLogger(cfg.ProductionMode, filepath.Join(cfg.StorageDir, "logs", "core.log"))
	d.ExtensionLogger = logger.NewLogger(cfg.ProductionMode, filepath.Join(cfg.StorageDir, "logs", "extension.log"))
	if cfg.ProductionMode {
		logPanic(filepath.Join(cfg.StorageDir, "logs"))
	}
	return d
}

func (d *Downloader) Setup() error {
	if err := d.setupTempDir(); err != nil {
		return err
	}
	d.blob = internalblob.NewRegistry("")

	// setup storage
	if err := d.storage.Setup([]string{bucketTask, bucketTaskGroup, bucketSave, bucketTaskStats, bucketProtocolState, bucketProtocolJobs, bucketConfig, bucketExtension, bucketExtensionStorage}); err != nil {
		return err
	}
	// load config from storage
	var cfg base.DownloaderStoreConfig
	exist, err := d.storage.Get(bucketConfig, "config", &cfg)
	if err != nil {
		return err
	}
	if exist {
		d.cfg.DownloaderStoreConfig = &cfg
	} else {
		d.cfg.DownloaderStoreConfig = &base.DownloaderStoreConfig{
			FirstLoad: true,
		}
	}
	// Move the legacy extra.downloadCategories list written by v2.0.0-beta
	// builds into the top level categories field and persist the cleared key,
	// before Init seeds the built-in categories. The config is written
	// directly, PutConfig would validate a config that is not initialized yet.
	if d.cfg.DownloaderStoreConfig.MigrateLegacyExtraCategories() {
		if err := d.storage.Put(bucketConfig, "config", d.cfg.DownloaderStoreConfig); err != nil {
			return err
		}
	}
	// Initialize the current backend configuration schema and defaults.
	if err := d.initProtocolConfigs(); err != nil {
		return err
	}
	// Attach optional protocol state stores after configuration initialization.
	for _, fm := range d.cfg.FetchManagers {
		protocol := fm.Name()
		if sfm, ok := fm.(fetcher.StatefulFetcherManager); ok {
			sfm.SetStateStore(&protocolStateStore{
				storage:  d.storage,
				protocol: protocol,
			})
		}
	}

	if err := d.setupProtocolJobs(); err != nil {
		return err
	}

	// Group metadata is independent of task/fetcher recovery records.
	var groups []*TaskGroup
	if err := d.storage.List(bucketTaskGroup, &groups); err != nil {
		return err
	}
	for _, group := range groups {
		d.groups[group.ID] = group
	}

	// load tasks from storage
	var tasks []*Task
	if err = d.storage.List(bucketTask, &tasks); err != nil {
		return err
	}
	if tasks == nil {
		tasks = make([]*Task, 0)
	} else {
		for i := len(tasks) - 1; i >= 0; i-- {
			task := tasks[i]
			// Remove broken tasks
			if task.Meta == nil {
				tasks = append(tasks[:i], tasks[i+1:]...)
				continue
			}
			task.group = d.groups[task.ParentID]
			d.assignFetcherManager(task)
			initTask(task)
			if task.Status != base.DownloadStatusDone && task.Status != base.DownloadStatusError {
				task.Status = base.DownloadStatusPause
			}
		}
	}
	for _, task := range tasks { // added in this fork
		task.known = task.look()
	}
	d.tasks = tasks
	groupIDs := make([]string, 0, len(d.groups))
	for id := range d.groups {
		groupIDs = append(groupIDs, id)
	}
	d.cleanupEmptyGroups(groupIDs)
	// sort by create time
	sort.Slice(d.tasks, func(i, j int) bool {
		return d.tasks[i].CreatedAt.Before(d.tasks[j].CreatedAt)
	})

	// load extensions from storage
	var extensions []*Extension
	if err = d.storage.List(bucketExtension, &extensions); err != nil {
		return err
	}
	if extensions == nil {
		extensions = make([]*Extension, 0)
	}
	d.extensions = extensions

	// Auto-cleanup non-existing tasks on startup
	d.cleanupNonExistingTasks()

	// handle upload
	go func() {
		d.lock.Lock()
		tasks := append([]*Task(nil), d.tasks...)
		d.lock.Unlock()
		for _, task := range tasks {
			func() {
				task.lock.Lock()
				defer task.lock.Unlock()
				if d.closed.Load() {
					return
				}
				if d.taskStatus(task) != base.DownloadStatusDone || !task.Uploading {
					return
				}
				// Changed in this fork: with seeding turned off, nothing seeds again.
				if task.Protocol == "bt" && d.seedingOff() {
					d.markNotUploading(task)
					return
				}
				if err := d.restoreTask(task); err != nil {
					d.Logger.Error().Err(err).Msgf("task upload restore fetcher failed, task id: %s", task.ID)
					return
				}
				typeRequest(task)
				if uploader, ok := task.fetcher.(fetcher.Uploader); ok {
					if err := uploader.Upload(); err != nil {
						d.Logger.Error().Err(err).Msgf("task upload failed, task id: %s", task.ID)
					}
				}
			}()
		}
	}()

	// calculate download speed every tick
	go func() {
		lastUploadCheckpoint := time.Now()
		for !d.closed.Load() {
			uploadCheckpointDue := time.Since(lastUploadCheckpoint) >= uploadCheckpointInterval
			d.lock.Lock()
			tasks := append([]*Task(nil), d.tasks...)
			d.lock.Unlock()
			if len(tasks) > 0 {
				for _, task := range tasks {
					func() {
						// Do not acquire d.lock (via GetTask) while holding
						// statusLock; scheduling uses the opposite lock order.
						if d.GetTask(task.ID) == nil {
							return
						}
						// Startup can replace resource metadata while resolving a Blob.
						// Skip that short transition instead of reading half-initialized state.
						if !task.lock.TryLock() {
							return
						}
						task.statusLock.Lock()
						if !task.Uploading && task.Progress != nil && task.Progress.UploadSpeed != 0 {
							task.Progress.UploadSpeed = 0
						}
						if task.Status != base.DownloadStatusRunning && !task.Uploading {
							task.statusLock.Unlock()
							task.lock.Unlock()
							return
						}
						if task.fetcher == nil {
							task.statusLock.Unlock()
							task.lock.Unlock()
							return
						}

						current := task.fetcher.Progress().TotalDownloaded()
						delta := max(0, current-task.Progress.Downloaded)
						if counter, ok := task.fetcher.(fetcher.DownloadCounter); ok && task.Status == base.DownloadStatusRunning {
							received := counter.ReceivedBytes()
							delta = received - task.receivedBytes
							task.receivedBytes = received
						}
						if task.Meta != nil && task.Meta.Req != nil {
							if producer := d.blob.Production(task.Meta.Req.URL); producer != nil {
								downloaded, received := producer.Progress()
								if task.producer != producer {
									task.producer = producer
									task.producerReceived = 0
									task.speedArr = nil
									task.downloadSampledAt = time.Time{}
								}
								current = downloaded
								delta = max(0, received-task.producerReceived)
								task.producerReceived = received
							}
						}
						downloadDataChanged := false
						uploading := task.Uploading
						if task.Status == base.DownloadStatusRunning {
							downloadDataChanged = current != task.Progress.Downloaded
							task.Progress.Used = task.timer.Used()
							elapsed := sampleSeconds(&task.downloadSampledAt, time.Now())
							task.Progress.Speed = task.updateSpeed(delta, elapsed)
							task.Progress.Downloaded = current
						}

						uploadDataChanged := false
						if uploading {
							uploader := task.fetcher.(fetcher.Uploader)
							currentUploaded := uploader.UploadedBytes()
							uploadDataChanged = currentUploaded != task.Progress.Uploaded
							elapsed := sampleSeconds(&task.uploadSampledAt, time.Now())
							task.Progress.UploadSpeed = task.updateUploadSpeed(currentUploaded-task.Progress.Uploaded, elapsed)
							task.Progress.Uploaded = currentUploaded
						}
						task.statusLock.Unlock()
						// Stats are pulled on the same cadence as speed so fetchers stay
						// storage-agnostic. Runtime is refreshed in memory every tick, while
						// only a changed durable Snapshot reaches bucketTaskStats.
						if err := d.captureTaskStats(task, true, false); err != nil {
							d.Logger.Warn().Err(err).Msgf("persist task stats failed, task id: %s", task.ID)
						}
						task.lock.Unlock()
						// Listener callbacks may Pause/Continue and acquire statusLock.
						d.emit(EventKeyProgress, task)

						// Store active upload state periodically even without traffic so
						// protocol-owned values such as BT seed time remain durable.
						if !shouldSaveTaskCheckpoint(
							downloadDataChanged,
							uploadDataChanged,
							uploading,
							uploadCheckpointDue,
						) {
							return
						}
						if err := d.saveTask(task); err != nil {
							d.Logger.Warn().Err(err).Msgf("persist task checkpoint failed, task id: %s", task.ID)
						}
					}()
				}
			}
			if uploadCheckpointDue {
				lastUploadCheckpoint = time.Now()
			}
			time.Sleep(time.Millisecond * time.Duration(d.cfg.RefreshInterval))
		}
	}()
	d.protocolJobs.start()
	return nil
}

func shouldSaveTaskCheckpoint(downloadChanged, uploadChanged, uploading, uploadCheckpointDue bool) bool {
	return downloadChanged || uploadChanged || uploading && uploadCheckpointDue
}

// cleanupNonExistingTasks checks for tasks whose files are missing on disk
// and removes them if the AutoCleanMissingFiles config is enabled.
func (d *Downloader) cleanupNonExistingTasks() {
	cfg, err := d.GetConfig()
	if err != nil {
		return
	}

	// If the feature is disabled, do nothing
	if !cfg.AutoDeleteMissingFileTasks {
		return
	}

	var tasksToDelete []string

	for _, task := range d.tasks {
		if task.Meta == nil || task.Meta.Res == nil {
			continue
		}

		var targetPath string
		// Determine if it is a single file or a directory (multi-file torrent)
		if task.Meta.Res.Name != "" {
			targetPath = task.Meta.FolderPath()
		} else {
			targetPath = task.Meta.SingleFilepath()
		}

		// Skip if path is empty
		if targetPath == "" {
			continue
		}

		// Check if file/folder exists
		if _, err := os.Stat(targetPath); os.IsNotExist(err) {
			d.Logger.Info().Msgf("Auto-cleanup: task %s file not found at %s, removing from list", task.ID, targetPath)
			tasksToDelete = append(tasksToDelete, task.ID)
		}
	}

	if len(tasksToDelete) > 0 {
		d.Delete(&TaskFilter{IDs: tasksToDelete}, false)
	}
}

func (d *Downloader) parseFm(url string) (fetcher.FetcherManager, error) {
	for _, fm := range d.cfg.FetchManagers {
		for _, filter := range fm.Filters() {
			if filter.Match(url) {
				return fm, nil
			}
		}
	}
	return nil, ErrUnSupportedProtocol
}

func (d *Downloader) setupFetcher(fm fetcher.FetcherManager, fetcher fetcher.Fetcher) {
	ctl := controller.NewController()
	ctl.TempDir = d.cfg.TempDir
	ctl.TempFiles = d.tempFiles
	ctl.ManagedProduction = func(raw string) bool { return d.blob.Production(raw) != nil }
	ctl.GetConfig = func(v any) {
		d.getProtocolConfig(fm.Name(), v)
	}
	if d.Logger != nil {
		ctl.Logger = &d.Logger.Logger
	}
	// Get proxy config, task request proxy config has higher priority, then use global proxy config
	ctl.GetProxy = func(requestProxy *base.RequestProxy) func(*gohttp.Request) (*url.URL, error) {
		// Registry-backed blob URLs are loopback capability URLs and must never be
		// sent through a configured proxy. Only exact, currently registered URLs
		// take this path; everything else keeps normal HTTP proxy behavior.
		if d.blob != nil && fetcher != nil && fetcher.Meta() != nil && fetcher.Meta().Req != nil && d.blob.IsURL(fetcher.Meta().Req.URL) {
			return nil
		}
		if requestProxy == nil {
			return d.settings().Proxy.ToHandler()
		}
		switch requestProxy.Mode {
		case base.RequestProxyModeNone:
			return nil
		case base.RequestProxyModeCustom:
			return requestProxy.ToHandler()
		default:
			return d.settings().Proxy.ToHandler()
		}
	}
	fetcher.Setup(ctl)
}

// putTaskValue serializes late progress/completion callbacks with deletion.
// A snapshot may have been captured before Delete removed the task.
func (d *Downloader) putTaskValue(task *Task, bucket string, value any) error {
	if task.lifetime != nil {
		task.lifetime.mu.Lock()
		defer task.lifetime.mu.Unlock()
		if task.lifetime.deleted.Load() {
			return nil
		}
	}
	return d.storage.Put(bucket, task.ID, value)
}

func (d *Downloader) putTaskRecord(task *Task, snapshot *Task) error {
	return d.putTaskValue(task, bucketTask, snapshot)
}

func (d *Downloader) saveTask(task *Task) error {
	if task.lifetime != nil {
		task.lifetime.mu.Lock()
		defer task.lifetime.mu.Unlock()
		if task.lifetime.deleted.Load() {
			return nil
		}
	}
	return d.saveTaskLocked(task)
}

// saveTaskLocked requires the lifetime mutex when the task has one.
func (d *Downloader) saveTaskLocked(task *Task) error {
	data, err := task.fetcherManager.Store(task.fetcher)
	if err != nil {
		d.Logger.Error().Stack().Err(err).Msgf("serialize fetcher failed: %s", task.ID)
		return err
	}
	if data != nil {
		if err := d.storage.Put(bucketSave, task.ID, data); err != nil {
			d.Logger.Error().Stack().Err(err).Msgf("persist fetcher failed: %s", task.ID)
			return err
		}
	} else {
		if err := d.storage.Delete(bucketSave, task.ID); err != nil {
			d.Logger.Error().Stack().Err(err).Msgf("clear fetcher state failed: %s", task.ID)
			return err
		}
	}
	if err := d.storage.Put(bucketTask, task.ID, task.snapshot()); err != nil {
		d.Logger.Error().Stack().Err(err).Msgf("persist task failed: %s", task.ID)
		return err
	}
	return nil
}

func ensureRequestRawURL(req *base.Request) {
	if req == nil {
		return
	}
	if req.RawURL == "" {
		req.RawURL = req.URL
	}
}

func ensureResourceRequestRawURLs(parentReq *base.Request, res *base.Resource) {
	if res == nil {
		return
	}
	for _, file := range res.Files {
		if file == nil || file.Req == nil {
			continue
		}
		ensureRequestRawURL(file.Req)
		if parentReq != nil && parentReq.RawURL != "" && file.Req.RawURL == file.Req.URL {
			file.Req.RawURL = parentReq.RawURL
		}
	}
}

// resolveState owns a Fetcher until Create transfers it to a task.
// State transitions are protected by fetcherMapLock; closeOnce serializes cleanup.
type resolveState struct {
	fetcher   fetcher.Fetcher
	cancelled bool
	claimed   bool
	closeOnce sync.Once
	closeErr  error
}

func (s *resolveState) close(f fetcher.Fetcher) error {
	if f == nil {
		return nil
	}
	s.closeOnce.Do(func() { s.closeErr = f.Close() })
	return s.closeErr
}

func (d *Downloader) Resolve(req *base.Request) (*ResolveResult, error) {
	return d.ResolveWithID("", req)
}

// ResolveWithID lets a preview cancel before metadata is available. Clients
// that do not supply an ID retain the server-generated resource ID behavior.
func (d *Downloader) ResolveWithID(id string, req *base.Request) (rr *ResolveResult, err error) {
	return d.resolveWithID(id, req, true)
}

// LookWithID is ResolveWithID without fetching any of the content in advance. Added in this
// fork.
func (d *Downloader) LookWithID(id string, req *base.Request) (*ResolveResult, error) {
	return d.resolveWithID(id, req, false)
}

func (d *Downloader) resolveWithID(id string, req *base.Request, prefetch bool) (rr *ResolveResult, err error) {
	if id == "" {
		id, err = gonanoid.New()
		if err != nil {
			return nil, err
		}
	}
	if req == nil {
		return nil, errors.New("resolve request is required")
	}
	state := &resolveState{}
	d.fetcherMapLock.Lock()
	if d.closed.Load() {
		d.fetcherMapLock.Unlock()
		return nil, errors.New("downloader is closed")
	}
	if d.resolveStates[id] != nil || d.fetcherCache[id] != nil {
		d.fetcherMapLock.Unlock()
		return nil, errors.New("resource id is already in use")
	}
	d.resolveStates[id] = state
	d.fetcherMapLock.Unlock()
	defer func() {
		if err != nil || state.fetcher == nil {
			d.fetcherMapLock.Lock()
			if d.resolveStates[id] == state {
				delete(d.resolveStates, id)
			}
			d.fetcherMapLock.Unlock()
			_ = state.close(state.fetcher)
		}
	}()
	ensureRequestRawURL(req)
	res, err := d.triggerOnResolve(req)
	if err != nil {
		return nil, err
	}
	if res != nil && len(res.Files) > 0 {
		return &ResolveResult{Res: res, SuggestedDownloadDir: d.suggestedDownloadDir(res)}, nil
	}
	f, err := d.buildFetcher(req.URL)
	if err != nil {
		return nil, err
	}
	d.fetcherMapLock.Lock()
	state.fetcher = f
	cancelled := state.cancelled || d.closed.Load()
	d.fetcherMapLock.Unlock()
	if cancelled {
		return nil, errors.New("resource resolution cancelled")
	}
	if quiet, ok := f.(interface{ WithoutPrefetch() }); ok && !prefetch {
		quiet.WithoutPrefetch()
	}
	err = f.Resolve(req)
	if err != nil {
		return nil, err
	}
	d.fetcherMapLock.Lock()
	defer d.fetcherMapLock.Unlock()
	if state.cancelled || d.closed.Load() {
		return nil, errors.New("resource resolution cancelled")
	}
	d.fetcherCache[id] = f
	rr = &ResolveResult{ID: id, Res: f.Meta().Res, SuggestedDownloadDir: d.suggestedDownloadDir(f.Meta().Res)}
	if answer, ok := f.(interface{ AnsweredWithPage() bool }); ok { // added in this fork
		rr.Page = answer.AnsweredWithPage()
	}
	return rr, nil
}

// ReleaseResolve is idempotent. A resource already transferred to a task is
// never closed by a late preview cancellation.
// Pending resolution is interrupted according to the Fetcher's Close semantics.
func (d *Downloader) ReleaseResolve(id string) error {
	d.fetcherMapLock.Lock()
	state := d.resolveStates[id]
	f := d.fetcherCache[id]
	delete(d.fetcherCache, id)
	delete(d.resolveStates, id)
	if state != nil {
		state.cancelled = true
		if state.claimed {
			f = nil
		} else {
			f = state.fetcher
		}
	}
	d.fetcherMapLock.Unlock()
	if state != nil {
		return state.close(f)
	}
	if f != nil {
		return f.Close()
	}
	return nil
}

func (d *Downloader) closeResolvedResources() {
	d.fetcherMapLock.Lock()
	ids := make(map[string]struct{}, len(d.resolveStates)+len(d.fetcherCache))
	for id := range d.resolveStates {
		ids[id] = struct{}{}
	}
	for id := range d.fetcherCache {
		ids[id] = struct{}{}
	}
	d.fetcherMapLock.Unlock()
	for id := range ids {
		if err := d.ReleaseResolve(id); err != nil {
			d.Logger.Warn().Err(err).Msg("close resolved resource failed")
		}
	}
}

func (d *Downloader) notifyRunning() {
	go func() {
		d.lock.Lock()
		defer d.lock.Unlock()

		// Changed in this fork: there can be more than the limit, see Continue.
		remainRunningCount := d.remainRunningCount()
		if remainRunningCount <= 0 {
			return
		}
		if len(d.waitTasks) > 0 {
			wt := d.waitTasks[0]
			d.waitTasks = d.waitTasks[1:]
			d.doStart(wt)
		}
	}()
}

func (d *Downloader) remainRunningCount() int {
	runningCount := 0
	for _, t := range d.tasks {
		if d.taskStatus(t) == base.DownloadStatusRunning {
			runningCount++
		}
	}
	return d.settings().MaxRunning - runningCount
}

func (d *Downloader) CreateDirect(req *base.Request, opts *base.Options) (taskId string, err error) {
	defaultPath, err := d.prepareDefaultPath(opts)
	if err != nil {
		return "", err
	}
	taskId, err = d.createDirect(req, opts, "")
	if err == nil {
		d.persistDefaultPathBestEffort(defaultPath)
	}
	return
}

func (d *Downloader) createDirect(req *base.Request, opts *base.Options, groupID string) (taskId string, err error) {
	ensureRequestRawURL(req)
	var fetcher fetcher.Fetcher
	fetcher, err = d.buildFetcher(req.URL)
	if err != nil {
		return
	}
	fetcher.Meta().Req = req
	initOpt, err := d.initOptions(opts, req.URL)
	if err != nil {
		return
	}
	return d.doCreate(fetcher, initOpt, groupID)
}

// CreateDirectBatch retains the original Go API for callers that only need
// the task IDs. APIs that expose group metadata use CreateDirectBatchWithResult.
func (d *Downloader) CreateDirectBatch(req *base.CreateTaskBatch) ([]string, error) {
	result, err := d.CreateDirectBatchWithResult(req)
	if err != nil || result == nil {
		return nil, err
	}
	return result.TaskIDs, nil
}

func (d *Downloader) CreateDirectBatchWithResult(req *base.CreateTaskBatch) (*CreateTaskBatchResult, error) {
	if req == nil || len(req.Reqs) == 0 {
		return nil, errors.New("batch requires at least one task")
	}
	defaultPath, err := d.prepareDefaultPath(req.Opts)
	if err != nil {
		return nil, err
	}
	result := &CreateTaskBatchResult{TaskIDs: make([]string, 0)}
	var group *TaskGroup
	if req.Group {
		parentPath := ""
		if req.Opts != nil {
			parentPath = req.Opts.Path
		}
		group, err = d.createTaskGroup(req.GroupName, parentPath)
		if err != nil {
			return nil, err
		}
		result.ParentID = group.ID
		defer func() {
			d.lock.Lock()
			delete(d.creatingGroups, group.ID)
			d.lock.Unlock()
			d.cleanupEmptyGroups([]string{group.ID})
		}()
	}
	var failures []error
	for _, item := range req.Reqs {
		var taskID string
		var opts *base.Options
		if item != nil {
			opts = item.Opts
		}
		if opts == nil {
			opts = req.Opts
		}
		if opts == nil {
			opts = &base.Options{}
		} else {
			opts = opts.Clone()
		}
		var itemErr error
		groupID := ""
		if group != nil {
			groupID = group.ID
			parentPath := filepath.Dir(group.Path)
			relative := "."
			if item != nil && item.Opts != nil && opts.Path != "" {
				requestedPath := util.ReplacePathPlaceholders(opts.Path)
				if !filepath.IsAbs(requestedPath) {
					requestedPath = filepath.Join(parentPath, requestedPath)
				}
				requested, pathErr := filepath.Abs(requestedPath)
				if pathErr != nil {
					itemErr = pathErr
				} else {
					relative, itemErr = filepath.Rel(parentPath, requested)
					if itemErr == nil && !filepath.IsLocal(relative) {
						itemErr = errors.New("task path is outside the group directory")
					}
				}
			}
			opts.Path = filepath.Join(group.Path, relative)
			opts.SkipAutoCategorize = true
		}
		if itemErr == nil {
			switch {
			case item == nil:
				itemErr = errors.New("task request or rid is required")
			case item.Rid != "":
				taskID, itemErr = d.createResolved(item.Rid, opts, groupID)
			case item.Req != nil:
				taskID, itemErr = d.createDirect(item.Req, opts, groupID)
			default:
				itemErr = errors.New("task request or rid is required")
			}
		}
		if taskID != "" {
			result.TaskIDs = append(result.TaskIDs, taskID)
		} else if itemErr != nil {
			failures = append(failures, itemErr)
		}
	}
	if len(result.TaskIDs) == 0 {
		return nil, fmt.Errorf("all batch tasks failed: %w", errors.Join(failures...))
	}
	d.persistDefaultPathBestEffort(defaultPath)
	return result, nil
}

const maxTaskGroupDirSuffix = 1000

func (d *Downloader) createTaskGroup(name, parentPath string) (*TaskGroup, error) {
	parentOpts, err := d.initOptions(&base.Options{Path: parentPath}, "")
	if err != nil {
		return nil, err
	}
	parentPath = util.ReplacePathPlaceholders(strings.TrimSpace(parentOpts.Path))
	if parentPath == "" {
		return nil, errors.New("download directory is empty")
	}
	parentPath, err = filepath.Abs(parentPath)
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if strings.ContainsAny(name, "/\\\x00") || filepath.IsAbs(name) {
		return nil, errors.New("invalid task group name")
	}
	if strings.ContainsAny(name, `:*?"<>|`) || strings.HasSuffix(name, ".") {
		return nil, errors.New("invalid task group name")
	}
	name = util.SafeFilename(name)
	if name == "" || name == "." || name == ".." {
		return nil, errors.New("invalid task group name")
	}
	d.lock.Lock()
	defer d.lock.Unlock()
	requested := filepath.Join(parentPath, name)
	var dir string
	for suffix := 0; suffix <= maxTaskGroupDirSuffix; suffix++ {
		candidate := requested
		if suffix > 0 {
			candidate = fmt.Sprintf("%s (%d)", requested, suffix)
		}
		if !d.isDownloadPathAllowed(candidate) {
			return nil, errors.New("task group directory is outside the white list")
		}
		reserved := false
		for _, existing := range d.groups {
			if existing.Path == candidate {
				reserved = true
				break
			}
		}
		if reserved {
			continue
		}
		if err := os.MkdirAll(parentPath, 0755); err != nil {
			return nil, err
		}
		if err := os.Mkdir(candidate, 0755); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, err
		}
		dir = candidate
		break
	}
	if dir == "" {
		return nil, errors.New("too many duplicate task group directories")
	}
	group := &TaskGroup{ID: NewTask().ID, Name: filepath.Base(dir), Path: dir, CreatedAt: time.Now()}
	if err := d.storage.Put(bucketTaskGroup, group.ID, group); err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	d.groups[group.ID] = group
	d.creatingGroups[group.ID] = struct{}{}
	return group, nil
}

// Group IDs expand through parentId, even when metadata is unavailable.
// The caller holds d.lock.
func (d *Downloader) expandGroupTaskIDsLocked(ids []string) []string {
	selected := make(map[string]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	expanded := make([]string, 0, len(ids))
	for _, task := range d.tasks {
		if selected[task.ID] || (task.ParentID != "" && selected[task.ParentID]) {
			expanded = append(expanded, task.ID)
		}
	}
	return expanded
}

func (d *Downloader) expandGroupTaskIDs(ids []string) []string {
	d.lock.Lock()
	defer d.lock.Unlock()
	return d.expandGroupTaskIDsLocked(ids)
}

func (d *Downloader) Create(rrId string) (taskId string, err error) {
	return d.CreateWithOptions(rrId, nil)
}

// CreateWithOptions creates a resolved task using the submitted options, or the
// default download options when opts is nil.
func (d *Downloader) CreateWithOptions(rrId string, opts *base.Options) (string, error) {
	defaultPath, err := d.prepareDefaultPath(opts)
	if err != nil {
		return "", err
	}
	taskID, err := d.createResolved(rrId, opts, "")
	if taskID != "" {
		d.persistDefaultPathBestEffort(defaultPath)
	}
	return taskID, err
}

func (d *Downloader) createResolved(rrId string, opts *base.Options, groupID string) (taskId string, err error) {
	d.fetcherMapLock.Lock()
	fetcher, ok := d.fetcherCache[rrId]
	state := d.resolveStates[rrId]
	if ok && state != nil {
		state.claimed = true
	}
	delete(d.fetcherCache, rrId)
	d.fetcherMapLock.Unlock()
	if !ok {
		return "", errors.New("invalid resource id")
	}
	// Failed creation returns ownership to the preview unless it was cancelled.
	defer func() {
		d.fetcherMapLock.Lock()
		cancelled := d.closed.Load() || (state != nil && state.cancelled)
		if taskId == "" && !cancelled {
			d.fetcherCache[rrId] = fetcher
			if state != nil {
				state.claimed = false
			}
		} else if d.resolveStates[rrId] == state {
			delete(d.resolveStates, rrId)
		}
		d.fetcherMapLock.Unlock()
		if taskId == "" && cancelled {
			if state != nil {
				_ = state.close(fetcher)
			} else {
				_ = fetcher.Close()
			}
		}
	}()
	if opts == nil {
		opts = &base.Options{}
	}
	taskOpts, err := d.initOptions(opts.Clone(), fetcher.Meta().Req.URL)
	if err != nil {
		return "", err
	}
	if res := fetcher.Meta().Res; res != nil {
		for _, index := range taskOpts.SelectFiles {
			if index < 0 || index >= len(res.Files) {
				return "", fmt.Errorf("invalid selected file index: %d", index)
			}
		}
		taskOpts.InitSelectFiles(len(res.Files))
	}
	fetcher.Meta().Opts = taskOpts
	if res := fetcher.Meta().Res; res != nil {
		res.CalcSize(fetcher.Meta().Opts.SelectFiles)
	}
	// Resolve has no creation options. Publish a submitted HTTP estimate now
	// while preserving any size already confirmed by the response.
	if taskOpts.Size > 0 {
		if err := fetcher.Patch(nil, &base.Options{Size: taskOpts.Size}); err != nil {
			return "", err
		}
	}
	taskId, err = d.doCreate(fetcher, nil, groupID)
	return
}

// Patch modifies task-specific data based on the protocol.
// For HTTP protocol, it can modify Request info.
// For BT protocol, it can modify SelectFiles.
func (d *Downloader) Patch(id string, req *base.Request, opts *base.Options) error {
	task := d.GetTask(id)
	if task == nil {
		return ErrTaskNotFound
	}
	if err := func() error {
		task.lock.Lock()
		defer task.lock.Unlock()

		// Restore fetcher if not loaded
		if task.fetcher == nil {
			err := func() error {
				task.statusLock.Lock()
				defer task.statusLock.Unlock()

				return d.restoreFetcher(task)
			}()
			if err != nil {
				return err
			}
		}

		// Call the fetcher's Patch method
		if err := patchTask(task, req, httpSizeOptions(opts, task.Protocol)); err != nil {
			return err
		}

		// Update task meta from fetcher and transfer any live Blob lease.
		task.statusLock.Lock() // added in this fork: others may be reading it
		task.Meta = task.fetcher.Meta()
		task.statusLock.Unlock()
		if err := d.syncBlobTaskLease(task); err != nil {
			return err
		}

		return d.saveTask(task)
	}(); err != nil {
		return err
	}

	// Emit outside task.lock so listeners may safely call back into Patch/Pause.
	d.emit(EventKeyProgress, task)

	return nil
}

// patchTask changes the metadata while nobody else reads it. The caller holds task.lock. Added in
// this fork.
func patchTask(task *Task, req *base.Request, opts *base.Options) error {
	task.statusLock.Lock()
	defer task.statusLock.Unlock()
	return task.fetcher.Patch(req, opts)
}

// typeRequest is explained at fetcher.MetaTyper. The caller holds task.lock. Added in this fork.
func typeRequest(task *Task) {
	if typer, ok := task.fetcher.(fetcher.MetaTyper); ok {
		task.statusLock.Lock()
		defer task.statusLock.Unlock()
		typer.TypeRequest()
	}
}

// TaskMeta is a copy of the metadata of a task that others may be changing. Added in this fork.
func (d *Downloader) TaskMeta(task *Task) *fetcher.FetcherMeta {
	task.statusLock.Lock()
	defer task.statusLock.Unlock()
	return util.DeepClone(task.Meta)
}

func (d *Downloader) Pause(filter *TaskFilter) (err error) {
	if filter == nil || filter.IsEmpty() {
		return d.pauseAll()
	}

	if len(filter.IDs) > 0 {
		filter.IDs = d.expandGroupTaskIDs(filter.IDs)
		if len(filter.IDs) == 0 {
			return ErrTaskNotFound
		}
	}
	filter.NotStatuses = []base.Status{base.DownloadStatusPause, base.DownloadStatusError, base.DownloadStatusDone}
	pauseTasks := d.GetTasksByFilter(filter)
	if len(pauseTasks) == 0 {
		return ErrTaskNotFound
	}
	d.lock.Lock()
	pausedIDs := make(map[string]struct{}, len(pauseTasks))
	for _, task := range pauseTasks {
		pausedIDs[task.ID] = struct{}{}
	}
	queued := d.waitTasks[:0]
	for _, task := range d.waitTasks {
		if _, paused := pausedIDs[task.ID]; !paused {
			queued = append(queued, task)
		}
	}
	d.waitTasks = queued
	d.lock.Unlock()

	for _, task := range pauseTasks {
		if err = d.doPause(task); err != nil {
			return
		}
	}
	d.notifyRunning()

	return
}

func (d *Downloader) pauseAll() (err error) {
	func() {
		d.lock.Lock()
		defer d.lock.Unlock()

		// Clear wait tasks
		d.waitTasks = d.waitTasks[:0]
	}()

	for _, task := range d.GetTasks() {
		if err = d.doPause(task); err != nil {
			return
		}
	}

	return
}

// Continue specific tasks, if continue tasks will exceed maxRunning, it needs pause some running tasks before that
func (d *Downloader) Continue(filter *TaskFilter) (err error) {
	if filter == nil || filter.IsEmpty() {
		return d.continueAll()
	}

	if len(filter.IDs) > 0 {
		filter.IDs = d.expandGroupTaskIDs(filter.IDs)
		if len(filter.IDs) == 0 {
			return ErrTaskNotFound
		}
	}
	filter.NotStatuses = []base.Status{base.DownloadStatusRunning, base.DownloadStatusDone}

	// Changed in this fork. A download that is just starting (it looks for its content, waits
	// for its server or checks its files) holds its own lock, perhaps for minutes. Waiting
	// for that with d.lock held would stop everything, so such a download is left alone and
	// one more runs than the limit. Most locks are held for a moment only: try a few times.
	tasks := slices.Clone(d.GetTasksByFilter(filter))
	if len(tasks) == 0 {
		return ErrTaskNotFound
	}
	var pausedTasks []*Task
	for try := 1; ; try++ {
		paused, again, tryErr := d.continueOnce(tasks, try < schedulingTries)
		pausedTasks = append(pausedTasks, paused...)
		err = tryErr
		if !again {
			break
		}
		time.Sleep(schedulingPause)
	}
	// Scheduling pauses run while d.lock is held, but events must not: listeners
	// are allowed to call back into Downloader methods that acquire d.lock.
	for _, task := range pausedTasks {
		d.emit(EventKeyPause, task)
	}
	if len(pausedTasks) > 0 {
		d.notifyRunning() // in case the room is not needed any more
	}
	return
}

const (
	schedulingTries = 6
	schedulingPause = 20 * time.Millisecond
)

// continueOnce makes room, starts what fits and queues the rest, all under one lock, so that
// two callers never take the same place. With mayRetry it starts nothing and asks to be
// called again if room is missing only because a download could not be paused at once.
func (d *Downloader) continueOnce(wanted []*Task, mayRetry bool) (paused []*Task, again bool, err error) {
	d.lock.Lock()
	defer d.lock.Unlock()

	// Somebody else may have started or deleted some of them meanwhile.
	tasks := make([]*Task, 0, len(wanted))
	for _, task := range wanted {
		status := d.taskStatus(task)
		if status != base.DownloadStatusRunning && status != base.DownloadStatusDone && slices.Contains(d.tasks, task) {
			tasks = append(tasks, task)
		}
	}
	starting := max(0, min(d.settings().MaxRunning, len(tasks)))
	missing := 0
	if starting > 0 {
		missing = starting - d.remainRunningCount()
	}
	busy := false
	for _, task := range d.tasks {
		if missing <= 0 {
			break
		}
		if d.taskStatus(task) != base.DownloadStatusRunning {
			continue
		}
		queued, inUse, err := d.doPauseForScheduling(task)
		if err != nil {
			return paused, false, err
		}
		if inUse {
			busy = true
		} else if queued {
			d.waitTasks = append(d.waitTasks, task)
			paused = append(paused, task)
			missing--
		}
	}
	if missing > 0 && busy && mayRetry {
		return paused, true, nil
	}

	// Whatever starts now must not stay in the queue: it would start once more later.
	d.waitTasks = slices.DeleteFunc(slices.Clone(d.waitTasks), func(task *Task) bool {
		return slices.Contains(tasks, task)
	})
	for _, task := range tasks[starting:] {
		d.queueLocked(task)
	}
	for i, task := range tasks[:starting] {
		if err := d.doStart(task); err != nil {
			for _, left := range tasks[i:starting] {
				if d.taskStatus(left) == base.DownloadStatusWait {
					d.waitTasks = append(d.waitTasks, left)
				}
			}
			return paused, false, err
		}
	}
	return paused, false, nil
}

// queueLocked lets a download wait for its turn. The caller holds d.lock.
func (d *Downloader) queueLocked(task *Task) {
	task.statusLock.Lock()
	task.Status = base.DownloadStatusWait
	task.statusLock.Unlock()
	d.waitTasks = append(d.waitTasks, task)
}

// continueAll continue all tasks but does not affect tasks already running
func (d *Downloader) continueAll() (err error) {
	// Changed in this fork: all under one lock, see continueOnce, and nothing is queued twice.
	d.lock.Lock()
	defer d.lock.Unlock()
	continuedTasks := make([]*Task, 0)
	// calculate how many tasks can be continued, can't exceed maxRunning
	remainCount := d.remainRunningCount()
	d.waitTasks = nil
	for _, task := range d.tasks {
		status := d.taskStatus(task)
		if status != base.DownloadStatusRunning && status != base.DownloadStatusDone {
			if len(continuedTasks) < remainCount {
				continuedTasks = append(continuedTasks, task)
			} else {
				d.queueLocked(task)
			}
		}
	}

	for i, task := range continuedTasks {
		if err = d.doStart(task); err != nil {
			for _, left := range continuedTasks[i:] {
				if d.taskStatus(left) == base.DownloadStatusWait {
					d.waitTasks = append(d.waitTasks, left)
				}
			}
			return
		}
	}

	return
}

func (d *Downloader) ContinueBatch(filter *TaskFilter) (err error) {
	if filter == nil || filter.IsEmpty() {
		return d.continueAll()
	}

	if len(filter.IDs) > 0 {
		filter.IDs = d.expandGroupTaskIDs(filter.IDs)
		if len(filter.IDs) == 0 {
			return ErrTaskNotFound
		}
	}
	continueTasks := d.GetTasksByFilter(filter)
	for _, task := range continueTasks {
		if err = d.doStart(task); err != nil {
			return
		}
	}
	return
}

// ContinueOnStartup applies the persisted startup policy after the backend is
// ready to accept connections. Continue(nil) intentionally preserves the same
// continue-all semantics exposed by the API, including retrying failed tasks.
func (d *Downloader) ContinueOnStartup() error {
	if !d.settings().AutoStartTasks {
		return nil
	}
	return d.Continue(nil)
}

func (d *Downloader) Delete(filter *TaskFilter, force bool) error {
	_, err := d.deleteTasks(filter, force, false)
	return err
}

// deleteTasks also returns the tasks that this call took off the list: when two delete the
// same one, only one of them gets it. With keepParts the parts of an unfinished video stream stay
// on the disk too, which Delete removes also without force. Split from Delete in this fork.
func (d *Downloader) deleteTasks(filter *TaskFilter, force, keepParts bool) ([]*Task, error) {
	d.lock.Lock()
	groups := make(map[string]*TaskGroup)
	if filter == nil || filter.IsEmpty() {
		for id, group := range d.groups {
			groups[id] = group
		}
	} else if len(filter.IDs) > 0 {
		copyFilter := *filter
		copyFilter.IDs = d.expandGroupTaskIDsLocked(filter.IDs)
		for _, id := range filter.IDs {
			if group := d.groups[id]; group != nil {
				groups[id] = group
			}
		}
		if len(copyFilter.IDs) == 0 {
			if len(groups) == 0 {
				d.lock.Unlock()
				return nil, nil
			}
			// An empty ID filter means all tasks; retain a nonmatching sentinel.
			copyFilter.IDs = []string{""}
		}
		filter = &copyFilter
	}
	for id := range groups {
		if _, creating := d.creatingGroups[id]; creating {
			d.lock.Unlock()
			return nil, errors.New("task group is being created")
		}
	}
	tasks := append([]*Task(nil), d.getTasksByFilter(filter)...)
	deleted := make(map[string]bool, len(tasks))
	groupIDs := make([]string, 0, len(groups))
	for id := range groups {
		groupIDs = append(groupIDs, id)
	}
	for _, task := range tasks {
		d.deletingTasks[task.ID] = task
		deleted[task.ID] = true
		if task.ParentID != "" {
			groupIDs = append(groupIDs, task.ParentID)
		}
	}
	kept := d.tasks[:0]
	for _, task := range d.tasks {
		if !deleted[task.ID] {
			kept = append(kept, task)
		}
	}
	d.tasks = kept
	wasQueued := make(map[string]bool)
	queued := d.waitTasks[:0]
	for _, task := range d.waitTasks {
		if deleted[task.ID] {
			wasQueued[task.ID] = true
		}
		if !deleted[task.ID] {
			queued = append(queued, task)
		}
	}
	d.waitTasks = queued
	d.lock.Unlock()
	var firstErr error
	for _, task := range tasks {
		if err := d.doDelete(task, force, keepParts); err != nil {
			// Deletion can fail after removing bucketTask. Keep recovery durable.
			if saveErr := d.putTaskRecord(task, task.snapshot()); saveErr != nil {
				d.Logger.Error().Err(saveErr).Msg("restore failed task deletion failed")
				if firstErr == nil {
					firstErr = saveErr
				}
			}
			d.lock.Lock()
			d.tasks = append(d.tasks, task)
			if wasQueued[task.ID] {
				d.waitTasks = append(d.waitTasks, task)
			}
			d.lock.Unlock()
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	d.lock.Lock()
	for _, task := range tasks {
		delete(d.deletingTasks, task.ID)
	}
	d.lock.Unlock()
	if !force {
		groups = nil
	}
	if err := d.cleanupTaskGroups(groupIDs, groups); err != nil && firstErr == nil {
		firstErr = err
	}
	d.notifyRunning()
	return tasks, firstErr
}

// Active batches keep their metadata until the final creation attempt finishes.
func (d *Downloader) cleanupEmptyGroups(groupIDs []string) {
	if err := d.cleanupTaskGroups(groupIDs, nil); err != nil {
		d.Logger.Error().Err(err).Msg("cleanup empty task group failed")
	}
}

func (d *Downloader) cleanupTaskGroups(groupIDs []string, forceGroups map[string]*TaskGroup) error {
	d.lock.Lock()
	defer d.lock.Unlock()
	candidates := make(map[string]bool, len(groupIDs))
	for _, id := range groupIDs {
		candidates[id] = true
	}
	for _, task := range d.tasks {
		delete(candidates, task.ParentID)
	}
	for _, task := range d.deletingTasks {
		delete(candidates, task.ParentID)
	}
	var firstErr error
	for id := range candidates {
		group := d.groups[id]
		if group == nil {
			continue
		}
		if _, creating := d.creatingGroups[id]; creating {
			continue
		}
		// Reserve the path until its final filesystem operation finishes.
		if forceGroups[id] != nil {
			if err := os.RemoveAll(group.Path); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
		} else {
			removeEmptyGroupDirectories(group.Path)
		}
		if err := d.storage.Delete(bucketTaskGroup, id); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		delete(d.groups, id)
	}
	return firstErr
}

// Remove empty directory trees without touching retained files or symlinks.
func removeEmptyGroupDirectories(root string) {
	if root == "" {
		return
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			removeEmptyGroupDirectories(filepath.Join(root, entry.Name()))
		}
	}
	_ = os.Remove(root)
}

func (d *Downloader) Stats(id string) (sr any, err error) {
	task := d.GetTask(id)
	if task == nil {
		return sr, ErrTaskNotFound
	}

	// A loaded fetcher is authoritative. Query it directly without restoring a
	// paused fetcher from bucketSave: statistics reads must never consume or
	// otherwise mutate download recovery state.
	task.lock.Lock()
	if task.fetcher != nil {
		status := d.taskStatus(task)
		live := status == base.DownloadStatusRunning || task.Uploading
		if captureErr := d.captureTaskStats(task, live, false); captureErr != nil {
			d.Logger.Warn().Err(captureErr).Msgf("capture task stats failed, task id: %s", task.ID)
		}
	}
	task.lock.Unlock()

	stats, err := d.loadTaskStats(task)
	if err != nil || stats == nil {
		return nil, err
	}
	return stats, nil
}

type storedTaskStats struct {
	Snapshot json.RawMessage `json:"snapshot"`
}

// captureTaskStats updates the task-level cache from a loaded fetcher and
// persists only the stable Snapshot payload. Runtime telemetry is deliberately
// discarded as soon as a task is no longer active.
func (d *Downloader) captureTaskStats(task *Task, live, force bool) error {
	if task == nil || task.fetcher == nil {
		return nil
	}
	stats := task.fetcher.Stats()
	if stats == nil {
		return nil
	}
	if !live {
		stats = &fetcher.Stats{Snapshot: stats.Snapshot}
	}

	hasSnapshotUpdate := stats.Snapshot != nil
	var snapshot json.RawMessage
	if hasSnapshotUpdate {
		encoded, err := json.Marshal(stats.Snapshot)
		if err != nil {
			return err
		}
		if !bytes.Equal(encoded, []byte("null")) {
			snapshot = encoded
		} else {
			hasSnapshotUpdate = false
		}
	}

	task.statsLock.Lock()
	defer task.statsLock.Unlock()
	if err := d.loadStoredTaskStatsLocked(task); err != nil {
		return err
	}
	if !hasSnapshotUpdate {
		// A nil Snapshot means the protocol is temporarily unable to provide a
		// trustworthy stable view (for example while BT verifies restored
		// storage). Keep the previous Snapshot and refresh Runtime only.
		var previousSnapshot any
		if task.stats != nil {
			previousSnapshot = task.stats.Snapshot
		}
		if previousSnapshot == nil && len(task.statsSnapshot) > 0 {
			previousSnapshot = append(json.RawMessage(nil), task.statsSnapshot...)
		}
		if previousSnapshot == nil && stats.Runtime == nil {
			task.stats = nil
		} else {
			task.stats = &fetcher.Stats{Snapshot: previousSnapshot, Runtime: stats.Runtime}
		}
		return nil
	}

	task.stats = stats
	if !force && bytes.Equal(snapshot, task.statsSnapshot) {
		return nil
	}

	if err := d.putTaskValue(task, bucketTaskStats, &storedTaskStats{Snapshot: snapshot}); err != nil {
		return err
	}
	task.statsSnapshot = append(task.statsSnapshot[:0], snapshot...)
	return nil
}

// loadTaskStats lazily restores a task snapshot. The protocol payload stays as
// json.RawMessage so Downloader remains independent from HTTP, BT, and ED2K
// schemas and can return it without a second decode/encode cycle.
func (d *Downloader) loadTaskStats(task *Task) (*fetcher.Stats, error) {
	task.statsLock.Lock()
	defer task.statsLock.Unlock()
	if err := d.loadStoredTaskStatsLocked(task); err != nil {
		return nil, err
	}
	return task.stats, nil
}

// loadStoredTaskStatsLocked initializes the cache from storage once. Caller
// must hold statsLock. It is shared by reads and nil-Snapshot refreshes so the
// latter can retain a trusted snapshot after process restart.
func (d *Downloader) loadStoredTaskStatsLocked(task *Task) error {
	if task.statsLoaded {
		return nil
	}
	var stored storedTaskStats
	exists, err := d.storage.Get(bucketTaskStats, task.ID, &stored)
	if err != nil {
		return err
	}
	task.statsLoaded = true
	if !exists || len(stored.Snapshot) == 0 {
		return nil
	}
	task.statsSnapshot = append(json.RawMessage(nil), stored.Snapshot...)
	task.stats = &fetcher.Stats{
		Snapshot: append(json.RawMessage(nil), stored.Snapshot...),
	}
	return nil
}

// RuntimeStatus returns the small task snapshot used by high-frequency detail
// polling. Reading task.lock before statusLock follows the same lock order as
// pause and patch operations, while also keeping fetcher and resource metadata
// stable while file progress is collected.
func (d *Downloader) RuntimeStatus(id string) (*TaskRuntimeStatus, error) {
	task := d.GetTask(id)
	if task == nil {
		return nil, ErrTaskNotFound
	}

	task.lock.Lock()
	defer task.lock.Unlock()
	task.statusLock.Lock()
	defer task.statusLock.Unlock()

	result := &TaskRuntimeStatus{
		Status: task.Status,
		Files:  make([]FileRuntimeStatus, 0),
	}
	if task.Progress != nil {
		result.Used = task.Progress.Used
		result.Speed = task.Progress.Speed
		result.Downloaded = task.Progress.Downloaded
		result.UploadSpeed = task.Progress.UploadSpeed
		result.Uploaded = task.Progress.Uploaded
		result.ExtractStatus = task.Progress.ExtractStatus
		result.ExtractProgress = task.Progress.ExtractProgress
	}
	if task.Meta == nil || task.Meta.Res == nil {
		if task.Meta != nil && task.Meta.Opts != nil && task.Protocol == "http" {
			result.Total = max(0, task.Meta.Opts.Size)
		}
		return result, nil
	}

	result.Total = task.Meta.Res.Size
	if task.fetcher == nil {
		return result, nil
	}

	fileProgress := task.fetcher.Progress()
	var selectedFiles []int
	if task.Meta.Opts != nil {
		selectedFiles = task.Meta.Opts.SelectFiles
	}
	resourceFiles := task.Meta.Res.Files
	for progressIndex, downloaded := range fileProgress {
		resourceIndex := progressIndex
		if progressIndex < len(selectedFiles) {
			resourceIndex = selectedFiles[progressIndex]
		}
		if resourceIndex < 0 || resourceIndex >= len(resourceFiles) {
			continue
		}
		result.Files = append(result.Files, FileRuntimeStatus{
			Index:      resourceIndex,
			Size:       resourceFiles[resourceIndex].Size,
			Downloaded: downloaded,
		})
	}
	return result, nil
}

func (d *Downloader) doDelete(task *Task, force, keepParts bool) (err error) {
	task.lifetime.deleted.Store(true)
	task.statusLock.Lock()
	task.runGeneration++
	if task.Status == base.DownloadStatusRunning {
		// Close/Pause can wake the completion watcher. Make it observe a
		// stopped run before touching the fetcher, including on deletion errors.
		task.updateStatus(base.DownloadStatusPause)
		task.Progress.Speed = 0
	}
	task.statusLock.Unlock()
	task.lifetime.mu.Lock()
	defer task.lifetime.mu.Unlock()
	defer d.releaseBlobTask(task)
	defer func() {
		if err != nil {
			// The startup generation stays invalid. Stop any physical transfer
			// before restoring a state that Continue is allowed to restart.
			var pauseErr error
			if task.fetcher != nil {
				pauseErr = task.fetcher.Pause()
			}
			task.statusLock.Lock()
			if pauseErr != nil {
				task.updateStatus(base.DownloadStatusError)
				err = errors.Join(err, pauseErr)
			}
			task.statusLock.Unlock()
			task.lifetime.deleted.Store(false)
		}
	}()
	err = func() error {
		if err := d.storage.Delete(bucketTask, task.ID); err != nil {
			return err
		}
		if err := d.storage.Delete(bucketTaskStats, task.ID); err != nil {
			return err
		}

		if task.fetcher != nil {
			task.lifetime.restoreFetcher.Store(true)
			if keeper, ok := task.fetcher.(fetcher.PartsKeeper); ok && keepParts { // added in this fork
				keeper.KeepParts()
			}
			if err := task.fetcher.Close(); err != nil {
				return err
			}
		} else if keepParts {
			d.tidyKeptParts(task)
		}
		// Retain recovery state through Close, which can make the fetcher
		// unusable even on failure. Clear it before removing any file bytes.
		if err := d.storage.Delete(bucketSave, task.ID); err != nil {
			return err
		}
		// Added in this fork: a name that leads out of its folder deletes nothing.
		if force && task.Meta.Res != nil && task.Meta.CheckNames() == nil {
			if task.Meta.Res.Name != "" {
				if err := os.RemoveAll(task.Meta.FolderPath()); err != nil {
					return err
				}
			} else {
				if err := util.SafeRemove(task.Meta.SingleFilepath()); err != nil {
					return err
				}
			}
		}
		d.emit(EventKeyDelete, task)
		task = nil
		return nil
	}()

	if err != nil {
		d.Logger.Error().Stack().Err(err).Msgf("delete task failed, task id: %s", task.ID)
	}
	return
}

func (d *Downloader) Close() error {
	if d.closed.Swap(true) {
		return nil
	}
	d.cancelBackground()
	d.closeResolvedResources()
	d.waitForExtensionGit()
	if d.protocolJobs != nil {
		d.protocolJobs.close()
	}
	d.webviewProxyLock.Lock()
	if d.webviewProxy != nil {
		_ = d.webviewProxy.Close()
	}
	d.webviewProxyLock.Unlock()

	closeArr := []func() error{
		d.pauseAll,
	}
	for _, fm := range d.cfg.FetchManagers {
		closeArr = append(closeArr, fm.Close)
	}
	if d.blob != nil {
		closeArr = append(closeArr, d.blob.Close)
	}
	closeArr = append(closeArr, d.storage.Close, d.tempFiles.Close)
	// Make sure all resources are released, if had error, return the last error
	var lastErr error
	for i, close := range closeArr {
		if err := close(); err != nil {
			lastErr = err
			d.Logger.Error().Stack().Err(err).Msgf("downloader close failed, index: %d", i)
		}
	}
	return lastErr
}

func (d *Downloader) Clear() error {
	if !d.closed.Load() {
		if err := d.Close(); err != nil {
			return err
		}
	}
	d.lock.Lock()
	d.tasks = make([]*Task, 0)
	d.lock.Unlock()
	d.extensionsLock.Lock()
	d.extensions = make([]*Extension, 0)
	d.extensionsLock.Unlock()
	if err := d.storage.Clear(); err != nil {
		return err
	}
	return nil
}

type protocolStateStore struct {
	storage  Storage
	protocol string
}

func (s *protocolStateStore) Load(v any) (bool, error) {
	return s.storage.Get(bucketProtocolState, s.protocol, v)
}

func (s *protocolStateStore) Save(v any) error {
	if v == nil {
		return s.Delete()
	}
	return s.storage.Put(bucketProtocolState, s.protocol, v)
}

func (s *protocolStateStore) Delete() error {
	return s.storage.Delete(bucketProtocolState, s.protocol)
}

func (d *Downloader) Listener(fn Listener) {
	d.listener.Store(&fn)
}

func (d *Downloader) emit(eventKey EventKey, task *Task, errs ...error) {
	if listener := d.listener.Load(); listener != nil && *listener != nil {
		var err error
		if len(errs) > 0 {
			err = errs[0]
		}
		(*listener)(&Event{
			Key:  eventKey,
			Task: task,
			Err:  err,
		})
	}
}

func (d *Downloader) GetTask(id string) *Task {
	d.lock.Lock()
	defer d.lock.Unlock()

	for _, task := range d.tasks {
		if task.ID == id {
			return task
		}
	}
	return nil
}

// GetTasks returns a list of its own (changed in this fork): deleting moves the tasks in d.tasks.
func (d *Downloader) GetTasks() []*Task {
	d.lock.Lock()
	defer d.lock.Unlock()

	return slices.Clone(d.tasks)
}

// GetTasksByFilter get tasks by filter, if filter is nil, return all tasks
// return tasks and if match all tasks
func (d *Downloader) GetTasksByFilter(filter *TaskFilter) []*Task {
	d.lock.Lock()
	defer d.lock.Unlock()

	return d.getTasksByFilter(filter)
}

// The caller holds d.lock.
func (d *Downloader) getTasksByFilter(filter *TaskFilter) []*Task {
	if filter == nil || filter.IsEmpty() {
		return slices.Clone(d.tasks) // changed in this fork, see GetTasks
	}

	idMatch := func(task *Task) bool {
		if len(filter.IDs) == 0 {
			return true
		}
		for _, id := range filter.IDs {
			if task.ID == id {
				return true
			}
		}
		return false
	}
	statusMatch := func(task *Task) bool {
		if len(filter.Statuses) == 0 {
			return true
		}
		current := d.taskStatus(task)
		for _, status := range filter.Statuses {
			if current == status {
				return true
			}
		}
		return false
	}
	notStatusMatch := func(task *Task) bool {
		if len(filter.NotStatuses) == 0 {
			return true
		}
		current := d.taskStatus(task)
		for _, status := range filter.NotStatuses {
			if current == status {
				return false
			}
		}
		return true
	}

	tasks := make([]*Task, 0)
	for _, task := range d.tasks {
		if idMatch(task) && statusMatch(task) && notStatusMatch(task) {
			tasks = append(tasks, task)
		}
	}
	return tasks
}

// settings returns the settings as they are now, for reading only: a change replaces them as a
// whole and never touches what was returned here. Added in this fork.
func (d *Downloader) settings() *base.DownloaderStoreConfig {
	d.settingsLock.RLock()
	defer d.settingsLock.RUnlock()
	return d.cfg.DownloaderStoreConfig
}

// replaceSettings requires d.configLock, so that no change is lost.
func (d *Downloader) replaceSettings(next *base.DownloaderStoreConfig) {
	d.settingsLock.Lock()
	defer d.settingsLock.Unlock()
	d.cfg.DownloaderStoreConfig = next
}

func (d *Downloader) GetConfig() (*base.DownloaderStoreConfig, error) {
	return util.DeepClone(d.settings()), nil // changed in this fork: does not wait for the disk
}

// IsFirstLoad reports whether Setup created the config instead of loading it
// from storage. FirstLoad is not serialized, so the clone GetConfig returns
// always reports false.
func (d *Downloader) IsFirstLoad() bool {
	d.configLock.RLock()
	defer d.configLock.RUnlock()
	return d.cfg.FirstLoad
}

func (d *Downloader) PutConfig(v *base.DownloaderStoreConfig) error {
	if v == nil {
		return errors.New("config is nil")
	}
	next := util.DeepClone(v)
	changedProtocols := []string{}
	d.configLock.Lock()
	if d.closed.Load() {
		d.configLock.Unlock()
		return errors.New("downloader is closed")
	}
	if next.GithubMirror == nil {
		next.GithubMirror = util.DeepClone(d.cfg.GithubMirror)
	}
	// Added in this fork: Gopeed's window does not know this setting and leaves it out.
	if next.TetherDoor == nil {
		next.TetherDoor = d.cfg.TetherDoor
	}
	if err := next.GithubMirror.Validate(); err != nil {
		d.configLock.Unlock()
		return err
	}
	if next.ProtocolConfig == nil {
		next.ProtocolConfig = map[string]any{}
	}
	for name := range next.ProtocolConfig {
		if _, err := d.protocolManager(name); err != nil {
			d.configLock.Unlock()
			return err
		}
	}
	for _, fm := range d.cfg.FetchManagers {
		name := fm.Name()
		value, exists := next.ProtocolConfig[name]
		if !exists {
			value = d.cfg.ProtocolConfig[name]
		}
		value, err := preserveProtocolState(value, d.cfg.ProtocolConfig[name])
		if err == nil {
			value, err = normalizeProtocol(fm, value)
		}
		if err != nil {
			d.configLock.Unlock()
			return err
		}
		next.ProtocolConfig[name] = value
		oldJSON, _ := json.Marshal(d.cfg.ProtocolConfig[name])
		newJSON, _ := json.Marshal(value)
		if !bytes.Equal(oldJSON, newJSON) {
			changedProtocols = append(changedProtocols, name)
		}
	}
	if err := d.storage.Put(bucketConfig, "config", next); err != nil {
		d.configLock.Unlock()
		return err
	}
	d.replaceSettings(next)
	d.configLock.Unlock()
	if d.protocolJobs != nil {
		for _, name := range changedProtocols {
			d.protocolJobs.changed(name)
		}
	}
	// Added in this fork: turning seeding off stops the torrents that are seeding now.
	if slices.Contains(changedProtocols, "bt") && d.seedingOff() {
		go d.endAllSeeding()
	}
	if changed := d.doorChanged.Load(); changed != nil {
		(*changed)()
	}
	return nil
}

func (d *Downloader) prepareDefaultPath(opts *base.Options) (string, error) {
	// Only a directory the user named explicitly becomes the global default
	// download directory. A task that keeps the auto categorize decision owns
	// its directory, the backend must not turn it into the global default.
	if opts == nil || !opts.SkipAutoCategorize || !opts.AsDefaultPath || strings.TrimSpace(opts.Path) == "" {
		return "", nil
	}
	selectedPath := strings.TrimSpace(opts.Path)
	selectedPath, err := d.initDownloadPath(selectedPath)
	if err != nil {
		return "", err
	}
	return selectedPath, nil
}

func (d *Downloader) persistDefaultPathBestEffort(defaultPath string) {
	if defaultPath == "" {
		return
	}
	if err := d.persistDefaultPath(defaultPath); err != nil {
		d.Logger.Warn().Err(err).Msg("persist default download path failed")
	}
}

func (d *Downloader) persistDefaultPath(defaultPath string) error {
	d.configLock.Lock()
	defer d.configLock.Unlock()

	next := util.DeepClone(d.cfg.DownloaderStoreConfig)
	if next.DownloadDir == defaultPath {
		return nil
	}
	next.DownloadDir = defaultPath
	if err := d.storage.Put(bucketConfig, "config", next); err != nil {
		return err
	}
	d.replaceSettings(next)
	return nil
}

func (d *Downloader) getProtocolConfig(name string, v any) bool {
	cfg, err := d.GetConfig()
	if err != nil {
		return false
	}
	if cfg.ProtocolConfig == nil || cfg.ProtocolConfig[name] == nil {
		return false
	}
	if err := util.MapToStruct(cfg.ProtocolConfig[name], v); err != nil {
		d.Logger.Warn().Err(err).Msgf("get protocol config failed")
		return false
	}
	return true
}

type taskWatcher struct {
	fetcher fetcher.Fetcher
	done    chan struct{}
}

// A replacement fetcher needs its own watcher even if Close has not yet
// returned the previous fetcher's final notification.
func (d *Downloader) watch(task *Task, f fetcher.Fetcher) {
	task.lock.Lock()
	if task.fetcher != f {
		task.lock.Unlock()
		return
	}
	if existing, loaded := d.watchedTasks.Load(task.ID); loaded && existing.(*taskWatcher).fetcher == f {
		task.lock.Unlock()
		return
	}
	watcher := &taskWatcher{fetcher: f, done: make(chan struct{})}
	d.watchedTasks.Store(task.ID, watcher)
	uploading := task.Uploading
	task.lock.Unlock()
	defer func() {
		d.watchedTasks.CompareAndDelete(task.ID, watcher)
		close(watcher.done)
	}()

	// wait task upload done
	if uploading {
		if uploader, ok := f.(fetcher.Uploader); ok {
			go func() {
				err := uploader.WaitUpload()
				if err != nil {
					d.Logger.Warn().Err(err).Msgf("task wait upload failed, task id: %s", task.ID)
				}

				// Check if the task is deleted
				listed := d.GetTask(task.ID) != nil
				task.lock.Lock()
				task.statusLock.Lock()
				current := task.fetcher == f && listed
				var snapshot *Task
				if current {
					task.Uploading = false
					snapshot = task.clone()
				}
				task.statusLock.Unlock()
				task.lock.Unlock()
				if current {
					d.putTaskRecord(task, snapshot)
				}
			}()
		}
	}

	if d.taskStatus(task) == base.DownloadStatusDone {
		return
	}

	for {
		task.lock.Lock()
		current := task.fetcher == f
		task.lock.Unlock()
		if !current {
			return
		}
		err := f.Wait()
		if err != nil {
			status := d.taskStatus(task)
			if status == base.DownloadStatusPause || status == base.DownloadStatusWait {
				return
			}
			var sourceErr error
			if d.blob != nil && task.Meta != nil && task.Meta.Req != nil {
				sourceErr = d.blob.SourceError(task.Meta.Req.URL)
			}
			if sourceErr != nil {
				d.handleOnErrorForFetcher(task, sourceErr, true, f)
			} else {
				d.handleOnErrorForFetcher(task, err, false, f)
			}
			if d.taskStatus(task) == base.DownloadStatusRunning {
				continue
			}
			return
		}

		// When delete a not resolved task, need check if the task resource is nil
		if d.GetTask(task.ID) == nil {
			return
		}
		if d.blob != nil && task.Meta.Req != nil {
			if err := d.blob.SourceError(task.Meta.Req.URL); err != nil {
				d.handleOnErrorForFetcher(task, err, true, f)
				if d.taskStatus(task) == base.DownloadStatusRunning {
					continue
				}
				return
			}
		}

		if !d.markTaskDoneForFetcher(task, f) {
			return
		}
		if err := d.captureTaskStats(task, false, true); err != nil {
			d.Logger.Error().Stack().Err(err).Msgf("persist completed task stats failed, task id: %s", task.ID)
		}
		d.putTaskRecord(task, task.snapshot())
		d.endSeeding(task) // added in this fork
		d.emit(EventKeyDone, task)
		d.emit(EventKeyFinally, task, err)
		d.notifyRunning()
		d.releaseBlobTask(task)
		d.triggerOnDone(task)
		d.triggerWebhooks(WebhookEventDownloadDone, task, nil)
		d.triggerScripts(ScriptEventDownloadDone, task, nil)

		if e := postDownloadExtra(task.Meta); e != nil {
			downloadFilePath := task.Meta.SingleFilepath()

			cfg, _ := d.GetConfig()

			// Determine if auto-torrent is enabled (use global config if not explicitly set)
			autoTorrentEnabled := false
			if e.AutoTorrent != nil {
				autoTorrentEnabled = *e.AutoTorrent
			} else if cfg != nil && cfg.AutoTorrent != nil {
				autoTorrentEnabled = cfg.AutoTorrent.Enable
			}

			if autoTorrentEnabled && strings.HasSuffix(downloadFilePath, ".torrent") {
				// Determine if should delete torrent file after creating BT task
				shouldDelete := false
				if e.DeleteTorrentAfterDownload != nil {
					shouldDelete = *e.DeleteTorrentAfterDownload
				} else if cfg != nil && cfg.AutoTorrent != nil {
					shouldDelete = cfg.AutoTorrent.DeleteAfterDownload
				}

				go func() {
					_, err2 := d.CreateDirect(
						&base.Request{
							URL: downloadFilePath,
						},
						&base.Options{
							Path:        task.Meta.Opts.Path,
							SelectFiles: make([]int, 0),
						})
					if err2 != nil {
						d.Logger.Error().Err(err2).Msgf("auto create torrent task failed, task id: %s", task.ID)
						return
					}

					if shouldDelete {
						d.Delete(&TaskFilter{IDs: []string{task.ID}}, true)
					}
				}()
			}

			// Determine if auto-extract is enabled (use global config if not explicitly set)
			autoExtractEnabled := false
			if e.AutoExtract != nil {
				autoExtractEnabled = *e.AutoExtract
			} else if cfg != nil && cfg.Archive != nil {
				autoExtractEnabled = cfg.Archive.AutoExtract
			}

			// Auto-extract archive files using the extraction queue
			// This ensures only one extraction runs at a time to prevent resource exhaustion
			if autoExtractEnabled && isArchiveFile(downloadFilePath) {
				d.enqueueExtraction(task, downloadFilePath, e)
			}
		}
		return
	}
}

// postDownloadExtra returns the auto-torrent and auto-extract options of a
// finished single-file task, in the HTTP options shape the extraction code
// takes. FTP options carry the same fields. An FTP folder has no single file
// to act on, so it gets nil, as does any other protocol.
func postDownloadExtra(meta *fetcher.FetcherMeta) *http.OptsExtra {
	if meta == nil || meta.Opts == nil {
		return nil
	}
	switch e := meta.Opts.Extra.(type) {
	case *http.OptsExtra:
		return e
	case *ftp.OptsExtra:
		if meta.Res == nil || meta.Res.Name != "" || len(meta.Res.Files) != 1 {
			return nil
		}
		return &http.OptsExtra{
			Connections:                e.Connections,
			AutoTorrent:                e.AutoTorrent,
			DeleteTorrentAfterDownload: e.DeleteTorrentAfterDownload,
			AutoExtract:                e.AutoExtract,
			ArchivePassword:            e.ArchivePassword,
			DeleteAfterExtract:         e.DeleteAfterExtract,
		}
	}
	return nil
}

func (d *Downloader) doOnError(task *Task, err error) {
	d.handleOnError(task, err, false)
}

func (d *Downloader) doOnBlobSourceError(task *Task, err error) {
	d.handleOnError(task, err, true)
}

func (d *Downloader) handleOnError(task *Task, err error, resetFetcher bool) {
	d.handleOnErrorForFetcher(task, err, resetFetcher, nil)
}

func (d *Downloader) handleOnErrorForFetcher(task *Task, err error, resetFetcher bool, expected fetcher.Fetcher) {
	if task == nil || task.lock == nil {
		return
	}
	task.lock.Lock()
	if expected != nil && task.fetcher != expected {
		task.lock.Unlock()
		return
	}
	if !d.markTaskError(task) {
		task.lock.Unlock()
		return
	}
	task.statusLock.Lock()
	task.FailCode = CodeOf(err) // added in this fork
	task.statusLock.Unlock()
	d.Logger.Warn().Err(err).Msgf("task download failed, task id: %s", task.ID)
	oldURL := ""
	if task.Meta != nil && task.Meta.Req != nil {
		oldURL = task.Meta.Req.URL
	}
	d.triggerOnError(task, err)
	newURL := ""
	if task.Meta != nil && task.Meta.Req != nil {
		newURL = task.Meta.Req.URL
	}
	if oldURL != "" && newURL != oldURL {
		// Extensions are allowed to replace an expired URL from onError. Patch the
		// existing fetcher through its public API so protocol-owned redirect state
		// is reset without teaching the HTTP fetcher about blob URLs.
		if task.fetcher != nil {
			if patchErr := patchTask(task, &base.Request{URL: newURL}, nil); patchErr != nil {
				d.Logger.Warn().Err(patchErr).Msgf("patch recovered task url failed, task id: %s", task.ID)
			}
		}
		d.releaseBlobTaskURL(task, oldURL)
	}
	if resetFetcher && d.taskStatus(task) == base.DownloadStatusRunning {
		if resetErr := d.resetTaskFetcher(task); resetErr != nil {
			d.Logger.Warn().Err(resetErr).Msgf("reset recovered task fetcher failed, task id: %s", task.ID)
		}
	}
	if statsErr := d.captureTaskStats(task, false, true); statsErr != nil {
		d.Logger.Warn().Err(statsErr).Msgf("persist failed task stats failed, task id: %s", task.ID)
	}
	if d.taskStatus(task) == base.DownloadStatusError {
		if persistErr := d.putTaskRecord(task, task.snapshot()); persistErr != nil {
			d.Logger.Error().Stack().Err(persistErr).Msgf("persist failed task failed, task id: %s", task.ID)
		}
	}
	task.lock.Unlock()
	if d.taskStatus(task) == base.DownloadStatusError {
		d.releaseBlobTask(task)
		d.emit(EventKeyError, task, err)
		d.emit(EventKeyFinally, task, err)
		d.notifyRunning()
		d.triggerWebhooks(WebhookEventDownloadError, task, err)
	}
}

func (d *Downloader) resetTaskFetcher(task *Task) error {
	if task == nil || task.Meta == nil || task.Meta.Req == nil {
		return errors.New("task request is unavailable")
	}
	fm, err := d.parseFm(task.Meta.Req.URL)
	if err != nil {
		return err
	}
	opts := task.Meta.Opts
	f := fm.Build()
	d.setupFetcher(fm, f)
	// A fresh source must never inherit bytes or preallocation from the failed
	// source. HTTP opens existing targets without truncating them, so remove the
	// old single-file target before installing a fresh fetcher.
	if task.Meta.Res != nil && task.Meta.Opts != nil && len(task.Meta.Res.Files) > 0 {
		if err := util.SafeRemove(task.Meta.SingleFilepath()); err != nil {
			return err
		}
	}
	f.Meta().Req = task.Meta.Req
	f.Meta().Opts = opts
	task.fetcherManager = fm
	task.fetcher = f
	task.statusLock.Lock() // added in this fork: others may be reading it
	task.Meta = f.Meta()
	if task.Progress != nil {
		task.Progress.Downloaded = 0
		task.Progress.Speed = 0
	}
	task.statusLock.Unlock()
	task.statsLock.Lock()
	task.statsLoaded = true
	task.stats = nil
	task.statsSnapshot = nil
	task.statsLock.Unlock()
	if err := d.storage.Delete(bucketTaskStats, task.ID); err != nil {
		return err
	}
	return d.storage.Delete(bucketSave, task.ID)
}

func (d *Downloader) restoreTask(task *Task) error {
	if task.fetcher == nil || task.lifetime.restoreFetcher.Load() {
		if err := d.restoreFetcher(task); err != nil {
			return err
		}
		task.lifetime.restoreFetcher.Store(false)
	}
	return nil
}

func (d *Downloader) restoreFetcher(task *Task) error {
	v, f := task.fetcherManager.Restore()
	if v != nil {
		present, err := d.storage.Get(bucketSave, task.ID, v)
		if err != nil {
			return err
		}
		if !present && task.lifetime.restoreFetcher.Load() {
			// File cleanup can fail after the checkpoint was removed. Resolve
			// afresh rather than starting a closed protocol with empty state.
			task.Meta.Res = nil
			task.Progress.Downloaded = 0
		}
	}
	task.fetcher = f(task.Meta, v)
	if task.fetcher == nil {
		task.fetcher = task.fetcherManager.Build()
	}
	d.setupFetcher(task.fetcherManager, task.fetcher)
	if task.fetcher.Meta().Req == nil {
		task.fetcher.Meta().Req = task.Meta.Req
	}
	if task.fetcher.Meta().Res == nil {
		task.fetcher.Meta().Res = task.Meta.Res
	}
	if task.fetcher.Meta().Opts == nil {
		task.fetcher.Meta().Opts = task.Meta.Opts
	}
	return nil
}

func (d *Downloader) doCreate(f fetcher.Fetcher, opts *base.Options, groupID string) (taskId string, err error) {
	if f.Meta().Opts == nil {
		f.Meta().Opts = opts
	}
	ensureRequestRawURL(f.Meta().Req)

	fm, err := d.parseFm(f.Meta().Req.URL)
	if err != nil {
		return
	}
	task := NewTask()
	task.ParentID = groupID
	task.fetcherManager = fm
	task.fetcher = f
	task.Protocol = fm.Name()
	task.Meta = f.Meta()
	task.Progress = &Progress{}
	_, task.Uploading = f.(fetcher.Uploader)
	// A new task still needs its first preparation, it decides the download
	// directory and the final name of the task.
	task.NeedsPreparation = true
	initTask(task)
	task.known = task.look() // added in this fork
	if err = d.syncBlobTaskLease(task); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			d.releaseBlobTask(task)
		}
	}()
	func() {
		d.lock.Lock()
		defer d.lock.Unlock()

		if groupID != "" {
			task.group = d.groups[groupID]
			if task.group == nil {
				err = ErrTaskNotFound
				return
			}
		}
		if err = d.putTaskRecord(task, task.clone()); err != nil {
			return
		}
		taskId = task.ID
		d.tasks = append(d.tasks, task)

		if d.remainRunningCount() <= 0 { // changed in this fork, see Continue
			d.queueLocked(task)
			return
		}

		err = d.doStart(task)
	}()

	return
}

// httpSizeOptions keeps estimates out of other protocols, including HLS URLs
// served over HTTP. Clone before filtering because batch tasks may share options.
func httpSizeOptions(opts *base.Options, protocol string) *base.Options {
	if opts != nil && opts.Size != 0 && (protocol != "http" || opts.Size < 0) {
		opts = opts.Clone()
		opts.Size = 0
	}
	return opts
}

// initOptions makes sure the option set is usable: a nil option set becomes
// an empty one, the selection is never nil and the base download directory
// falls back to the configured one. The directory is decided and checked
// against the white list when the task starts.
func (d *Downloader) initOptions(opts *base.Options, requestURL string) (*base.Options, error) {
	if opts == nil {
		opts = &base.Options{}
	}
	if opts.Size != 0 {
		fm, err := d.parseFm(requestURL)
		if err != nil {
			return nil, err
		}
		opts = httpSizeOptions(opts, fm.Name())
	}
	if opts.SelectFiles == nil {
		opts.SelectFiles = make([]int, 0)
	}
	if opts.Path == "" {
		cfg, err := d.GetConfig()
		if err != nil {
			return nil, err
		}
		opts.Path = cfg.DownloadDir
	}
	return opts, nil
}

func (d *Downloader) initDownloadPath(path string) (string, error) {
	// Replace placeholders in download path (e.g., %year%, %month%, %day%, %date%)
	path = util.ReplacePathPlaceholders(path)
	if !d.isDownloadPathAllowed(path) {
		return "", errors.New("download directory is not in white list")
	}
	return path, nil
}

func (d *Downloader) initDownloadPathForTask(path string, group *TaskGroup) (string, error) {
	if group == nil {
		return d.initDownloadPath(path)
	}
	// Group paths are finalized at creation; validate the reserved root and
	// containment without expanding placeholders again.
	relative, err := filepath.Rel(filepath.Clean(group.Path), filepath.Clean(path))
	if err != nil || !filepath.IsLocal(relative) {
		return "", errors.New("task path is outside the group directory")
	}
	if !d.isDownloadPathAllowed(group.Path) {
		return "", errors.New("task group directory is outside the white list")
	}
	return path, nil
}

// isDownloadPathAllowed reports whether the white list accepts this exact
// path. With no white list configured every path is allowed.
func (d *Downloader) isDownloadPathAllowed(path string) bool {
	if len(d.cfg.WhiteDownloadDirs) == 0 {
		return true
	}
	for _, dir := range d.cfg.WhiteDownloadDirs {
		if match, err := filepath.Match(dir, path); match && err == nil {
			return true
		}
	}
	return false
}

func (d *Downloader) statusMut(task *Task, fn func() (bool, error)) (bool, error) {
	task.statusLock.Lock()
	defer task.statusLock.Unlock()

	return fn()
}

// prepareTask runs the first preparation of a task: it decides the download
// directory, resolves a duplicate name in it and persists both. The task keeps
// its NeedsPreparation flag when the preparation fails, so a retry prepares it
// again. The caller holds checkDuplicateLock when the fetcher manager renames
// duplicates, the lock has to stay held until the fetcher created the file.
func (d *Downloader) prepareTask(task *Task) error {
	if task.Meta.Res == nil {
		return errors.New("task resource is not resolved")
	}
	preparedMeta := *task.Meta
	preparedOpts := *task.Meta.Opts
	preparedMeta.Opts = &preparedOpts
	preparedMeta.Res = util.DeepClone(task.Meta.Res)
	dir, err := d.decideDownloadDirForTask(preparedMeta.Opts, preparedMeta.Res, task.group)
	if err != nil {
		return err
	}
	preparedMeta.Opts.Path = dir

	if task.fetcherManager.AutoRename() {
		preparedMeta.Opts.Name = util.SafeFilename(preparedMeta.Opts.Name)
		// check if the download file is duplicated and rename it automatically.
		if preparedMeta.Res.Name != "" {
			preparedMeta.Res.Name = util.SafeFilename(preparedMeta.Res.Name)
			fullDirPath := preparedMeta.FolderPath()
			newName, err := util.CheckDuplicateAndRename(fullDirPath)
			if err != nil {
				return err
			}
			preparedMeta.Opts.Name = newName
		} else {
			preparedMeta.Res.Files[0].Name = util.SafeFilename(preparedMeta.Res.Files[0].Name)
			fullFilePath := preparedMeta.SingleFilepath()
			newName, err := util.CheckDuplicateAndRename(fullFilePath)
			if err != nil {
				return err
			}
			preparedMeta.Opts.Name = newName
		}
	}
	if err := preparedMeta.CheckNames(); err != nil { // added in this fork
		return err
	}

	preparedMeta.Res.CalcSize(preparedMeta.Opts.SelectFiles)

	// Save a candidate task before publishing its metadata. The fetcher keeps
	// its resolved protocol state, so a failed save cannot change the live
	// directory, name or preparation flag.
	//
	// Changed in this fork: a clone with what saving needs. A copy of the whole struct also
	// read what is guarded by other locks, such as the lease a cancelled task gives back.
	preparedTask, generation := func() (*Task, uint64) {
		task.statusLock.Lock()
		defer task.statusLock.Unlock() // also if cloning breaks: doStart goes on after that
		return task.clone(), task.runGeneration
	}()
	preparedTask.statusLock = &sync.Mutex{}
	preparedTask.fetcherManager = task.fetcherManager
	preparedTask.fetcher = task.fetcher
	preparedTask.Meta = &preparedMeta
	preparedTask.NeedsPreparation = false
	if !task.fetcherManager.AutoRename() { // added in this fork
		preparedTask.FilesBefore = filesBefore(preparedTask)
	}
	// The candidate save and publication are one operation with respect to
	// deletion, which reads the live metadata to decide which files to remove.
	task.lifetime.mu.Lock()
	defer task.lifetime.mu.Unlock()
	task.statusLock.Lock()
	current := !task.lifetime.deleted.Load() && task.runGeneration == generation
	task.statusLock.Unlock()
	if !current {
		return nil
	}
	if err := d.saveTaskLocked(preparedTask); err != nil {
		return err
	}
	task.statusLock.Lock()
	*task.Meta = preparedMeta
	task.NeedsPreparation = false
	task.FilesBefore = preparedTask.FilesBefore
	task.statusLock.Unlock()
	return nil
}

// orStop takes a step of starting the task. If that fails, the fetcher stops: a failed download
// would go on in the background with what it fetches in advance, and hold its temporary file open,
// which Windows then cannot remove. The next start begins from nothing. The caller holds task.lock,
// but not statusLock or lifetime.mu. Added in this fork.
func (d *Downloader) orStop(task *Task, step func() error) error {
	succeeded := false
	defer func() { // also if the step breaks: doStart goes on after that
		if succeeded || task.fetcher == nil {
			return
		}
		if err := task.fetcher.Pause(); err != nil {
			d.Logger.Warn().Err(err).Msgf("stop the fetcher of a failed task failed, task id: %s", task.ID)
		}
	}()
	if err := step(); err != nil {
		return err
	}
	succeeded = true
	return nil
}

func (d *Downloader) doStart(task *Task) (err error) {
	var generation uint64
	isReturn, err := d.statusMut(task, func() (isReturn bool, err error) {
		if task.lifetime.deleted.Load() || task.Status == base.DownloadStatusRunning || task.Status == base.DownloadStatusDone {
			isReturn = true
			return
		}

		err = d.restoreTask(task)
		if err != nil {
			d.Logger.Error().Stack().Err(err).Msgf("restore fetcher failed, task id: %s", task.ID)
			return
		}
		task.updateStatus(base.DownloadStatusRunning)
		task.runGeneration++
		generation = task.runGeneration

		return
	})
	if err != nil {
		d.Logger.Error().Stack().Err(err).Msgf("start task failed, task id: %s", task.ID)
		return
	}
	if isReturn {
		return
	}

	started := false
	var startedFetcher fetcher.Fetcher
	handler := func() error {
		task.lock.Lock()
		defer task.lock.Unlock()
		if !d.taskIsRunningGeneration(task, generation) {
			return nil
		}

		if task.fetcher == nil {
			if err := d.restoreFetcher(task); err != nil {
				return err
			}
		}
		if err := d.triggerOnStart(task); err != nil {
			return err
		}
		if !d.taskIsRunningGeneration(task, generation) {
			return nil
		}
		// Changed in this fork: usually it is the same object, which others may be reading.
		if task.fetcher != nil && task.fetcher.Meta() != task.Meta {
			task.fetcher.Meta().Req = task.Meta.Req
			task.fetcher.Meta().Res = task.Meta.Res
			task.fetcher.Meta().Opts = task.Meta.Opts
		}
		typeRequest(task) // added in this fork
		if err := d.syncBlobTaskLease(task); err != nil {
			return err
		}
		resolvedHere := task.Meta.Res == nil
		if resolvedHere {
			err := task.fetcher.Resolve(task.Meta.Req)
			if err != nil {
				return err
			}
			if !d.taskIsRunningGeneration(task, generation) {
				return nil
			}
			found := task.fetcher.Meta().Res
			task.statusLock.Lock() // added in this fork: others may be looking at it
			task.Meta.Res = found
			task.statusLock.Unlock()
		}

		if task.NeedsPreparation {
			if task.fetcherManager.AutoRename() {
				// The duplicate name is resolved from the files on disk, but
				// the file only appears when the fetcher starts, so the lock
				// has to cover the start as well.
				d.checkDuplicateLock.Lock()
				defer d.checkDuplicateLock.Unlock()
			}
			// The first preparation decides the download directory and the
			// final name of the task. It runs for every task that has not
			// been prepared yet, no matter whether the task waited in the
			// queue, was paused or failed before.
			if err := d.orStop(task, func() error { return d.prepareTask(task) }); err != nil {
				return err
			}
		} else if err := d.orStop(task, func() error { // changed in this fork: stops, checks the names
			// A prepared task keeps its directory, but the directory still has
			// to pass the white list on every start.
			if _, err := d.initDownloadPathForTask(task.Meta.Opts.Path, task.group); err != nil {
				return err
			}
			return task.Meta.CheckNames()
		}); err != nil {
			return err
		}

		task.lifetime.mu.Lock()
		if task.lifetime.deleted.Load() {
			task.lifetime.mu.Unlock()
			return nil
		}
		task.statusLock.Lock()
		if task.Status != base.DownloadStatusRunning || task.runGeneration != generation {
			task.lifetime.mu.Unlock()
			task.statusLock.Unlock()
			return nil
		}
		task.Progress.Speed = 0
		task.speedArr = nil
		task.downloadSampledAt = time.Time{}
		task.timer.Start()
		if typer, ok := task.fetcher.(fetcher.MetaTyper); ok { // added in this fork
			typer.TypeOptions()
		}
		task.statusLock.Unlock()
		// Changed in this fork: unlocks even if it breaks, and stops if it fails.
		if err := d.orStop(task, func() error {
			defer task.lifetime.mu.Unlock()
			return task.fetcher.Start()
		}); err != nil {
			return err
		}
		started = true
		startedFetcher = task.fetcher
		if err := d.captureTaskStats(task, true, true); err != nil {
			// Statistics are auxiliary. A storage or serialization failure must not
			// turn an already-started download into a failed task.
			d.Logger.Warn().Err(err).Msgf("persist started task stats failed, task id: %s", task.ID)
		}
		// Changed in this fork: stops, as nobody would watch a download that counts as failed.
		return d.orStop(task, func() error { return d.saveTask(task) })
	}
	go func() {
		// Added in this fork: what a stranger's link or torrent holds may fail this one
		// download, but never end the program with all the others.
		guarded := func() (err error) {
			defer func() {
				if broken := recover(); broken != nil {
					d.Logger.Error().Msgf("start failed, task id: %s: %v\n%s", task.ID, broken, debug.Stack())
					err = errStartBroken
				}
			}()
			return handler()
		}
		if err := guarded(); err != nil {
			if d.taskIsRunningGeneration(task, generation) {
				d.doOnError(task, err)
			}
			return
		}
		if started {
			if d.taskIsRunningGeneration(task, generation) {
				d.emit(EventKeyStart, task)
			}
			go d.watch(task, startedFetcher)
		}
	}()

	return
}

func (d *Downloader) doPause(task *Task) (err error) {
	generation, isReturn, err := d.preparePause(task)
	if err != nil || isReturn {
		return err
	}
	handled, err := d.runPauseHandler(task, generation, true)
	if err != nil {
		d.Logger.Error().Stack().Err(err).Msgf("pause task handle failed, task id: %s", task.ID)
		return err
	}
	if handled {
		d.emit(EventKeyPause, task)
		d.triggerWebhooks(WebhookEventDownloadPause, task, nil)
	}
	return nil
}

// doPauseForScheduling physically pauses a running task without emitting while
// the caller holds d.lock, then atomically moves it to the wait queue state.
//
// Changed in this fork: it never waits for the lock of the task. If that is in use, nothing
// was done.
func (d *Downloader) doPauseForScheduling(task *Task) (queued, inUse bool, err error) {
	if !task.lock.TryLock() {
		return false, true, nil
	}
	defer task.lock.Unlock()
	generation, isReturn, err := d.preparePause(task)
	if err != nil || isReturn {
		return false, false, err
	}
	handled, err := d.runPauseHandlerLocked(task, generation, true)
	if err != nil || !handled {
		return false, false, err
	}
	task.statusLock.Lock()
	queued = task.Status == base.DownloadStatusPause && task.runGeneration == generation
	if queued {
		task.Status = base.DownloadStatusWait
	}
	task.statusLock.Unlock()
	return queued, false, nil
}

func (d *Downloader) preparePause(task *Task) (generation uint64, isReturn bool, err error) {
	isReturn, err = d.statusMut(task, func() (isReturn bool, err error) {
		if task.Status == base.DownloadStatusPause || task.Status == base.DownloadStatusDone || task.Status == base.DownloadStatusError {
			isReturn = true
			return
		}

		task.updateStatus(base.DownloadStatusPause)
		task.runGeneration++
		generation = task.runGeneration
		task.timer.Pause()
		return
	})
	if err != nil {
		d.Logger.Error().Stack().Err(err).Msgf("pause task failed, task id: %s", task.ID)
	}
	return generation, isReturn, err
}

func (d *Downloader) runPauseHandler(task *Task, generation uint64, pauseFetcher bool) (bool, error) {
	task.lock.Lock()
	defer task.lock.Unlock()
	return d.runPauseHandlerLocked(task, generation, pauseFetcher)
}

// runPauseHandlerLocked requires the lock of the task.
func (d *Downloader) runPauseHandlerLocked(task *Task, generation uint64, pauseFetcher bool) (bool, error) {
	if !d.taskIsPausedGeneration(task, generation) {
		return false, nil
	}

	if pauseFetcher && task.fetcher != nil {
		if err := task.fetcher.Pause(); err != nil {
			return false, err
		}
	}
	if task.fetcher != nil {
		if err := d.captureTaskStats(task, false, true); err != nil {
			// The fetcher is already paused at this point. Keep the task lifecycle
			// successful even if its optional statistics snapshot cannot be stored.
			d.Logger.Warn().Err(err).Msgf("persist paused task stats failed, task id: %s", task.ID)
		}
	}
	if task.fetcherManager != nil && task.fetcher != nil {
		if err := d.saveTask(task); err != nil {
			return false, err
		}
	} else {
		if err := d.putTaskRecord(task, task.snapshot()); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (d *Downloader) taskIsRunningGeneration(task *Task, generation uint64) bool {
	if task == nil || task.statusLock == nil {
		return false
	}
	task.statusLock.Lock()
	defer task.statusLock.Unlock()
	return !task.lifetime.deleted.Load() && task.Status == base.DownloadStatusRunning && task.runGeneration == generation
}

func (d *Downloader) taskIsPausedGeneration(task *Task, generation uint64) bool {
	if task == nil || task.statusLock == nil {
		return false
	}
	task.statusLock.Lock()
	defer task.statusLock.Unlock()
	return !task.lifetime.deleted.Load() && (task.Status == base.DownloadStatusPause || task.Status == base.DownloadStatusWait) && task.runGeneration == generation
}

func (d *Downloader) taskStatus(task *Task) base.Status {
	if task == nil || task.statusLock == nil {
		return ""
	}
	task.statusLock.Lock()
	defer task.statusLock.Unlock()
	return task.Status
}

func (d *Downloader) markTaskDone(task *Task) bool {
	return d.markTaskDoneForFetcher(task, nil)
}

func (d *Downloader) markTaskDoneForFetcher(task *Task, expected fetcher.Fetcher) bool {
	if task == nil || task.statusLock == nil {
		return false
	}
	task.lock.Lock()
	defer task.lock.Unlock()
	if expected != nil && task.fetcher != expected {
		return false
	}
	task.statusLock.Lock()
	defer task.statusLock.Unlock()
	if task.lifetime.deleted.Load() || task.Status != base.DownloadStatusRunning || task.Meta.Res == nil {
		return false
	}
	task.Progress.Used = task.timer.Used()
	if task.Meta.Res.Size == 0 {
		task.Meta.Res.Size = task.fetcher.Progress().TotalDownloaded()
	}
	used := task.Progress.Used / int64(time.Second)
	if used == 0 {
		used = 1
	}
	totalSize := task.Meta.Res.Size
	task.Progress.Speed = totalSize / used
	task.Progress.Downloaded = totalSize

	task.producer = nil
	task.producerReceived = 0
	task.updateStatus(base.DownloadStatusDone)
	task.runGeneration++
	return true
}

func (d *Downloader) markTaskError(task *Task) bool {
	if task == nil || task.statusLock == nil {
		return false
	}
	task.statusLock.Lock()
	defer task.statusLock.Unlock()
	if task.lifetime.deleted.Load() || task.Status != base.DownloadStatusRunning {
		return false
	}
	task.updateStatus(base.DownloadStatusError)
	task.runGeneration++
	return true
}

// redirect stderr to log file, when panic happened log it
func logPanic(logDir string) {
	if err := util.CreateDirIfNotExist(logDir); err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(logDir, "crash.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	defer f.Close() // SetCrashOutput duplicates the descriptor.
	_ = debug.SetCrashOutput(f, debug.CrashOptions{})
}

func (d *Downloader) assignFetcherManager(task *Task) error {
	fm, err := d.parseFm(task.Meta.Req.URL)
	if err != nil {
		return err
	}
	task.fetcherManager = fm
	return nil
}

func (d *Downloader) buildFetcher(url string) (fetcher.Fetcher, error) {
	fm, err := d.parseFm(url)
	if err != nil {
		return nil, err
	}
	fetcher := fm.Build()
	d.setupFetcher(fm, fetcher)
	return fetcher, nil
}

// enqueueExtraction adds an extraction job to the global extraction queue
// This ensures only one extraction (or one multi-part archive extraction) runs at a time
// to prevent resource exhaustion
func (d *Downloader) enqueueExtraction(task *Task, downloadFilePath string, opts *http.OptsExtra) {
	partInfo := getArchivePartInfo(downloadFilePath)

	if partInfo.IsMultiPart {
		// For multi-part archives, handle specially
		d.enqueueMultiPartExtraction(task, downloadFilePath, partInfo, opts)
	} else {
		// For single archives, queue immediately
		d.enqueueSingleExtraction(task, downloadFilePath, opts)
	}
}

// enqueueSingleExtraction queues extraction for a single (non-multi-part) archive
func (d *Downloader) enqueueSingleExtraction(task *Task, downloadFilePath string, opts *http.OptsExtra) {
	jobID := "single:" + task.ID

	// Changed in this fork: it may just have been asked for by hand.
	if !d.claimUnpack(task) {
		return
	}
	d.Logger.Info().Msgf("extraction queued, task id: %s, job id: %s", task.ID, jobID)

	// Create and enqueue the extraction job
	job := NewExtractionJob(jobID, func() {
		d.performExtraction(task, downloadFilePath, task.Meta.Opts.Path, opts)
	})

	go func() {
		GetExtractionQueue().Enqueue(job)
	}()
}

// enqueueMultiPartExtraction handles queueing for multi-part archives
// It ensures only ONE extraction job is queued when ALL parts are ready
func (d *Downloader) enqueueMultiPartExtraction(task *Task, downloadFilePath string, partInfo ArchivePartInfo, opts *http.OptsExtra) {
	// Set multi-part info on the task
	task.statusLock.Lock()
	task.Progress.MultiPartBaseName = partInfo.BaseName
	task.Progress.MultiPartNumber = partInfo.PartNumber
	task.Progress.MultiPartIsFirst = isFirstPart(downloadFilePath)
	task.statusLock.Unlock()

	// Check if all parts are downloaded
	destDir := task.Meta.Opts.Path
	allPartsReady, missingParts := d.checkMultiPartArchiveReady(downloadFilePath, destDir, partInfo)

	if !allPartsReady {
		// Not all parts are ready yet - just set status to waiting, don't queue anything
		d.changeProgress(task, func(p *Progress) { p.ExtractStatus = ExtractStatusWaitingParts })
		d.Logger.Info().Msgf("multi-part archive waiting for other parts, task id: %s, missing: %v", task.ID, missingParts)
		return
	}

	// All parts are ready! Atomically check if extraction has already been started/queued
	// and if not, mark this task as the one that will handle it
	// Use GetMultiPartArchiveBaseName to get the full path for comparison
	fullBaseName := GetMultiPartArchiveBaseName(downloadFilePath)
	shouldQueue := d.tryClaimMultiPartExtraction(task, fullBaseName)

	if !shouldQueue {
		// Added in this fork: whoever unpacks it by hand right now says how it goes.
		if task.isUnpacking() {
			return
		}
		// Another part already started/queued extraction, mark this task as done
		d.changeProgress(task, func(p *Progress) {
			p.ExtractStatus = ExtractStatusDone
			p.ExtractProgress = 100
		})
		d.Logger.Info().Msgf("multi-part archive extraction already handled by another part, task id: %s", task.ID)
		return
	}

	// This task claimed the extraction - tryClaimMultiPartExtraction has set and stored the status
	jobID := "multipart:" + fullBaseName
	d.Logger.Info().Msgf("multi-part extraction queued, task id: %s, job id: %s", task.ID, jobID)

	// Create and enqueue the extraction job
	job := NewExtractionJob(jobID, func() {
		d.performMultiPartExtraction(task, partInfo.FirstPartPath, destDir, opts)
	})

	go func() {
		GetExtractionQueue().Enqueue(job)
	}()
}

// checkMultiPartArchiveReady checks if all parts of a multi-part archive are downloaded
// by examining task status rather than file existence
func (d *Downloader) checkMultiPartArchiveReady(filePath string, destDir string, partInfo ArchivePartInfo) (bool, []string) {
	// Use task-based checking - find all tasks with the same MultiPartBaseName
	// and verify they are all in Done status
	baseName := GetMultiPartArchiveBaseName(filePath)
	if baseName == "" {
		return true, nil
	}

	return d.checkAllMultiPartTasksDone(baseName)
}

// checkAllMultiPartTasksDone checks if all tasks belonging to a multi-part archive are done
func (d *Downloader) checkAllMultiPartTasksDone(baseName string) (bool, []string) {
	var notDoneParts []string

	d.lock.Lock()
	defer d.lock.Unlock()

	// Find all tasks that belong to this multi-part archive
	var relatedTasks []*Task
	for _, task := range d.tasks {
		taskBaseName := ""
		if task.Meta != nil && task.Meta.Res != nil && len(task.Meta.Res.Files) > 0 {
			taskBaseName = GetMultiPartArchiveBaseName(task.Meta.SingleFilepath())
		}
		if taskBaseName == baseName {
			relatedTasks = append(relatedTasks, task)
		}
	}

	// If we found no related tasks, we can't determine readiness
	if len(relatedTasks) == 0 {
		return false, []string{"no related tasks found for " + baseName}
	}

	// Check if all related tasks are done
	for _, task := range relatedTasks {
		if d.taskStatus(task) != base.DownloadStatusDone {
			notDoneParts = append(notDoneParts, task.Meta.SingleFilepath())
		}
	}

	return len(notDoneParts) == 0, notDoneParts
}

// tryClaimMultiPartExtraction atomically checks if extraction can be claimed for a multi-part archive
// and if so, marks the task as queued. Returns true if this task should proceed with queueing.
// This uses sync.Map.LoadOrStore for atomic claim to prevent race conditions.
func (d *Downloader) tryClaimMultiPartExtraction(task *Task, baseName string) bool {
	// Use LoadOrStore for atomic claim - if another goroutine already stored a value, we get that value back
	_, alreadyClaimed := d.claimedExtractions.LoadOrStore(baseName, task.ID)
	if alreadyClaimed {
		return false // Another task already claimed it
	}

	// Changed in this fork: it may just have been asked for by hand.
	if !d.claimUnpack(task) {
		d.releaseMultiPartExtractionClaim(baseName)
		return false
	}
	return true
}

// releaseMultiPartExtractionClaim releases the extraction claim for a multi-part archive
// This is primarily used for testing purposes
func (d *Downloader) releaseMultiPartExtractionClaim(baseName string) {
	d.claimedExtractions.Delete(baseName)
}

// performExtraction performs extraction for a regular (non-multi-part) archive
func (d *Downloader) performExtraction(task *Task, archivePath string, destDir string, opts *http.OptsExtra) {
	// Set extraction status to extracting
	d.changeProgress(task, func(p *Progress) {
		p.ExtractStatus = ExtractStatusExtracting
		p.ExtractProgress = 0
	})

	// Modified from Gopeed: unpack without overwriting, and recycle instead of deleting.
	result, extractErr := unpackArchive(archivePath, opts.ArchivePassword, d.reportUnpack(task))

	d.handleUnpacked(task, result, extractErr, opts.DeleteAfterExtract)
}

// performMultiPartExtraction performs extraction for a multi-part archive
func (d *Downloader) performMultiPartExtraction(task *Task, firstPartPath string, destDir string, opts *http.OptsExtra) {
	// Get the baseName for releasing the claim later
	fullBaseName := GetMultiPartArchiveBaseName(firstPartPath)

	// Set extraction status to extracting
	d.changeProgress(task, func(p *Progress) {
		p.ExtractStatus = ExtractStatusExtracting
		p.ExtractProgress = 0
	})

	d.Logger.Info().Msgf("starting multi-part archive extraction, first part: %s, task id: %s", firstPartPath, task.ID)

	// Modified from Gopeed: unpack without overwriting, and recycle instead of deleting.
	result, extractErr := unpackArchive(firstPartPath, opts.ArchivePassword, d.reportUnpack(task))

	d.handleUnpacked(task, result, extractErr, opts.DeleteAfterExtract)

	// Update status for all related multi-part tasks
	d.updateMultiPartTasksStatus(task, extractErr)

	// Release the claim so future downloads of the same archive can be extracted
	d.releaseMultiPartExtractionClaim(fullBaseName)
}

// collectMultiPartFiles collects all files belonging to a multi-part archive
func (d *Downloader) collectMultiPartFiles(firstPartPath string) []string {
	var files []string
	partInfo := getArchivePartInfo(firstPartPath)
	dir := filepath.Dir(firstPartPath)

	switch {
	case strings.Contains(partInfo.Pattern, ".7z)"):
		// 7z: .7z.001, .7z.002, etc.
		files = d.collectSequentialFiles(dir, partInfo.BaseName, ".%03d")
	case strings.Contains(partInfo.Pattern, ".part"):
		// RAR new style
		files = d.collectRarNewStyleFiles(dir, partInfo.BaseName)
	case partInfo.Pattern == "rar-old-style" || strings.Contains(partInfo.Pattern, ".r("):
		// RAR old style
		files = d.collectRarOldStyleFiles(dir, partInfo.BaseName)
	case strings.Contains(partInfo.Pattern, ".zip)"):
		// ZIP multi-part
		files = d.collectSequentialFiles(dir, partInfo.BaseName, ".%03d")
	case strings.Contains(partInfo.Pattern, ".z("):
		// ZIP split
		files = d.collectZipSplitFiles(dir, partInfo.BaseName)
	}

	return files
}

// collectSequentialFiles collects sequential numbered files
func (d *Downloader) collectSequentialFiles(dir, baseName, format string) []string {
	var files []string
	suffix := filepath.Ext(baseName)
	nameWithoutExt := strings.TrimSuffix(baseName, suffix)
	partNum := 1

	for {
		partPath := filepath.Join(dir, nameWithoutExt+suffix+fmt.Sprintf(format, partNum))
		if _, err := os.Stat(partPath); os.IsNotExist(err) {
			break
		}
		files = append(files, partPath)
		partNum++
	}

	return files
}

// collectRarNewStyleFiles collects RAR new style part files
func (d *Downloader) collectRarNewStyleFiles(dir, baseName string) []string {
	var files []string
	partNum := 1

	for {
		singleDigitPath := filepath.Join(dir, baseName+fmt.Sprintf(".part%d.rar", partNum))
		doubleDigitPath := filepath.Join(dir, baseName+fmt.Sprintf(".part%02d.rar", partNum))

		if _, err := os.Stat(singleDigitPath); err == nil {
			files = append(files, singleDigitPath)
		} else if _, err := os.Stat(doubleDigitPath); err == nil {
			files = append(files, doubleDigitPath)
		} else {
			break
		}
		partNum++
	}

	return files
}

// collectRarOldStyleFiles collects RAR old style part files
func (d *Downloader) collectRarOldStyleFiles(dir, baseName string) []string {
	var files []string

	// .rar file
	rarPath := filepath.Join(dir, baseName+".rar")
	if _, err := os.Stat(rarPath); err == nil {
		files = append(files, rarPath)
	}

	// .r00, .r01, etc.
	partNum := 0
	for {
		partPath := filepath.Join(dir, baseName+fmt.Sprintf(".r%02d", partNum))
		if _, err := os.Stat(partPath); os.IsNotExist(err) {
			break
		}
		files = append(files, partPath)
		partNum++
	}

	return files
}

// collectZipSplitFiles collects ZIP split files
func (d *Downloader) collectZipSplitFiles(dir, baseName string) []string {
	var files []string

	// .z01, .z02, etc.
	partNum := 1
	for {
		partPath := filepath.Join(dir, baseName+fmt.Sprintf(".z%02d", partNum))
		if _, err := os.Stat(partPath); os.IsNotExist(err) {
			break
		}
		files = append(files, partPath)
		partNum++
	}

	// .zip file
	zipPath := filepath.Join(dir, baseName+".zip")
	if _, err := os.Stat(zipPath); err == nil {
		files = append(files, zipPath)
	}

	return files
}

// handleExtractionResult handles the result of an extraction operation
func (d *Downloader) handleExtractionResult(task *Task, extractErr error, archiveFiles []string, deleteAfterExtract bool) {
	if extractErr != nil {
		d.Logger.Error().Err(extractErr).Msgf("auto extract archive failed, task id: %s", task.ID)
		d.changeProgress(task, func(p *Progress) {
			p.ExtractStatus = ExtractStatusError
			p.ExtractMessage = extractErr.Error()
			p.ExtractCode = CodeOfUnpack(extractErr)
		})
	} else {
		d.Logger.Info().Msgf("auto extract archive completed, task id: %s", task.ID)
		d.setUnpackState(task, ExtractStatusDone, 100, "", "")

		// Modified from Gopeed: archives go to the Recycle Bin or stay.
		if deleteAfterExtract {
			if reason := removeArchive(archiveFiles); reason != "" {
				d.Logger.Warn().Msgf("archive kept after extraction, task id: %s: %s", task.ID, reason)
				d.setUnpackState(task, ExtractStatusDone, 100, reason, FailArchiveKept)
			}
		}
	}
}

// updateMultiPartTasksStatus updates the extraction status for all tasks that belong to the same multi-part archive
func (d *Downloader) updateMultiPartTasksStatus(sourceTask *Task, extractErr error) {
	baseName := sourceTask.multiPartBaseName()
	if baseName == "" {
		return
	}

	status := ExtractStatusDone
	progress := 100
	if extractErr != nil {
		status = ExtractStatusError
		progress = 0
	}

	// Changed in this fork: without d.lock, because changeProgress tells the listener.
	for _, task := range d.GetTasks() {
		if task.ID == sourceTask.ID {
			continue
		}
		if task.multiPartBaseName() == baseName {
			d.changeProgress(task, func(p *Progress) {
				p.ExtractStatus = status
				p.ExtractProgress = progress
			})
		}
	}
}

func (t *Task) multiPartBaseName() string {
	t.statusLock.Lock()
	defer t.statusLock.Unlock()
	return t.Progress.MultiPartBaseName
}

func initTask(task *Task) {
	if task.lifetime == nil {
		task.lifetime = &taskLifetime{}
	}
	task.timer = util.NewTimer(task.Progress.Used)

	task.statusLock = &sync.Mutex{}
	task.lock = &sync.Mutex{}
	task.statsLock = &sync.Mutex{}
	task.blobRefLock = &sync.Mutex{}
	task.speedArr = nil
	task.uploadSpeedArr = nil
	task.downloadSampledAt = time.Time{}
	task.uploadSampledAt = time.Time{}
}

func (d *Downloader) releaseBlobTask(task *Task) {
	if d.blob == nil || task == nil {
		return
	}
	if task.blobRefLock != nil {
		task.blobRefLock.Lock()
		raw := task.blobURL
		task.blobURL = ""
		task.blobRefLock.Unlock()
		if raw != "" {
			_ = d.blob.Release(raw)
		}
	}
}

func (d *Downloader) syncBlobTaskLease(task *Task) error {
	if d.blob == nil || task == nil || task.Meta == nil || task.Meta.Req == nil {
		return nil
	}
	if task.blobRefLock == nil {
		task.blobRefLock = &sync.Mutex{}
	}
	task.blobRefLock.Lock()
	defer task.blobRefLock.Unlock()
	terminal := false
	if task.statusLock != nil {
		task.statusLock.Lock()
		terminal = task.Status == base.DownloadStatusDone || task.Status == base.DownloadStatusError
		task.statusLock.Unlock()
	}
	newURL := ""
	if !terminal && d.blob.IsURL(task.Meta.Req.URL) {
		newURL = task.Meta.Req.URL
	}
	if task.blobURL == newURL {
		return nil
	}
	if newURL != "" {
		if err := d.blob.Acquire(newURL); err != nil {
			return err
		}
	}
	oldURL := task.blobURL
	task.blobURL = newURL
	if oldURL != "" {
		_ = d.blob.Release(oldURL)
	}
	return nil
}

func (d *Downloader) releaseBlobTaskURL(task *Task, raw string) {
	if d.blob == nil || task == nil || raw == "" {
		return
	}
	if task.blobRefLock == nil {
		task.blobRefLock = &sync.Mutex{}
	}
	task.blobRefLock.Lock()
	claimed := task.blobURL == raw
	if claimed {
		task.blobURL = ""
	}
	task.blobRefLock.Unlock()
	if claimed {
		_ = d.blob.Release(raw)
	}
}

var defaultDownloader = NewDownloader(nil)

type boot struct {
	url      string
	extra    interface{}
	listener Listener
}

func (b *boot) URL(url string) *boot {
	b.url = url
	return b
}

func (b *boot) Extra(extra interface{}) *boot {
	b.extra = extra
	return b
}

func (b *boot) Listener(listener Listener) *boot {
	b.listener = listener
	return b
}

func (b *boot) Create(opts *base.Options) (string, error) {
	defaultDownloader.Listener(b.listener)
	return defaultDownloader.CreateDirect(&base.Request{
		URL:   b.url,
		Extra: b.extra,
	}, opts)
}

func Boot() *boot {
	err := defaultDownloader.Setup()
	if err != nil {
		panic(err)
	}
	return &boot{}
}
