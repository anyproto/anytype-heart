package filedownloader

/*
AI generated

Name: File Auto-Download Manager
Scope: global

## Responsibility
- Auto-downloads files to local store based on criteria: not available offline, synced, <20MB
- Provides on-demand partial file caching (CacheFile) with block limits
- Respects network state for wifi-only download mode

## Background Tasks
- downloader (5 workers): subscribes to eligible files across spaces, downloads full content (runManager, runDownloadWorker)
- cacheWarmer (5 workers): processes on-demand cache requests with limited blocks (run, runWorker)

## Documentation
Two download subsystems:
- downloader: subscribes to files matching auto-download criteria, downloads entire file, marks FileAvailableOffline
- cacheWarmer: accepts individual file requests via CacheFile, downloads limited blocks (10) with timeout (2min)
*/

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/debugstat"
	"github.com/anyproto/any-sync/commonfile/fileblockstore"
	"github.com/anyproto/any-sync/commonfile/fileservice"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/block/cache"
	"github.com/anyproto/anytype-heart/core/device"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/filehelper"
	"github.com/anyproto/anytype-heart/core/files/filestorage/rpcstore"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

const CName = "core.files.filedownloader"

var log = logging.LoggerNotSugared(CName)

type Service interface {
	SetEnabled(enabled bool, wifiOnly bool) error
	SetSizeLimit(sizeLimitMb int64) error
	CacheFile(spaceId string, fileId domain.FileId)
	CancelFileCaching(fileId domain.FileId)
	DownloadToLocalStore(ctx context.Context, spaceId string, cid domain.FileId, blocksLimit int) error
	app.ComponentRunnable
}

type service struct {
	ctx       context.Context
	ctxCancel context.CancelFunc

	dagService           ipld.DAGService
	commonFile           fileservice.FileService
	crossSpaceSubService crossspacesub.Service
	objectGetter         cache.ObjectGetter
	config               *config.Config
	networkState         device.NetworkState
	statService          debugstat.StatService
	cacheWarmer          *cacheWarmer

	// skippedFiles counts CacheFile requests skipped because the file's root block
	// was already cached locally. The enqueue/warm-up/cancel counters live on the
	// cacheWarmer, where those transitions happen.
	skippedFiles atomic.Int64

	// deviceBlocks asks the connected own devices which blocks they hold;
	// nil when the app has no own-device layer
	deviceBlocks deviceBlocks

	lock        sync.Mutex
	isEnabled   bool
	wifiOnly    bool
	sizeLimitMb int64
	downloader  *downloader
}

func New() Service {
	ctx, ctxCancel := context.WithCancel(context.Background())
	return &service{
		ctx:       ctx,
		ctxCancel: ctxCancel,
	}
}

func (s *service) Name() string {
	return CName
}

func (s *service) Init(a *app.App) error {
	s.crossSpaceSubService = app.MustComponent[crossspacesub.Service](a)
	s.objectGetter = app.MustComponent[cache.ObjectGetter](a)
	commonFile := app.MustComponent[fileservice.FileService](a)
	s.commonFile = commonFile
	s.dagService = commonFile.DAGService()
	s.config = app.MustComponent[*config.Config](a)
	s.networkState = app.MustComponent[device.NetworkState](a)
	s.networkState.RegisterHook(s.networkStateChanged)
	if devices, ok := a.Component(accountp2p.CName).(*accountp2p.Service); ok {
		s.deviceBlocks, _ = a.Component(rpcstore.CName).(deviceBlocks)
		devices.AddObserver(s)
		// an own device can also show up on the LAN, with global P2P off too
		if lanPeers, ok := a.Component(peerstore.CName).(peerstore.PeerStore); ok {
			lanPeers.AddObserver(func(_ string, _, _ []string, removed bool) {
				if !removed {
					s.wakeUnbacked()
				}
			})
		}
	}

	s.cacheWarmer = newCacheWarmer(s.ctx, 10, 20, 2*time.Minute, s.DownloadToLocalStore)

	if statService, _ := app.GetComponent[debugstat.StatService](a); statService != nil {
		s.statService = statService
		s.statService.AddProvider(s)
	}

	return nil
}

func (s *service) Run(ctx context.Context) error {
	enabled := s.config.AutoDownloadFiles()
	wifiOnly := s.config.AutoDownloadOnWifiOnly()
	sizeLimitMb := s.config.AutoDownloadSizeLimitMb()
	s.setDownloadState(enabled, wifiOnly, sizeLimitMb)
	for range 5 {
		go s.cacheWarmer.runWorker()
	}
	go s.cacheWarmer.run()
	return nil
}

func (s *service) Close(ctx context.Context) error {
	if s.statService != nil {
		s.statService.RemoveProvider(s)
	}
	if s.ctxCancel != nil {
		s.ctxCancel()
	}
	return nil
}

func (s *service) SetEnabled(enabled bool, wifiOnly bool) error {
	s.lock.Lock()
	sizeLimitMb := s.sizeLimitMb
	s.lock.Unlock()

	s.setDownloadState(enabled, wifiOnly, sizeLimitMb)
	return s.config.SetAutoDownloadSettings(enabled, wifiOnly)
}

func (s *service) SetSizeLimit(sizeLimitMb int64) error {
	s.lock.Lock()
	isEnabled := s.isEnabled
	wifiOnly := s.wifiOnly
	s.lock.Unlock()

	s.setDownloadState(isEnabled, wifiOnly, sizeLimitMb)
	return s.config.SetAutoDownloadSizeLimitMb(sizeLimitMb)
}

func (s *service) setDownloadState(enabled bool, wifiOnly bool, sizeLimitMb int64) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.isEnabled = enabled
	s.wifiOnly = wifiOnly
	oldLimit := s.sizeLimitMb
	s.sizeLimitMb = sizeLimitMb

	var networkState model.DeviceNetworkType
	if s.networkState != nil {
		networkState = s.networkState.GetNetworkState()
	}
	s.applyDownloadStateLocked(s.allowedOnLocked(networkState), oldLimit != sizeLimitMb)
}

// allowedOnLocked says whether the downloader runs on the given network:
// the setting is on, and the network is Wi-Fi when the setting asks for it.
func (s *service) allowedOnLocked(networkState model.DeviceNetworkType) bool {
	return s.isEnabled && (!s.wifiOnly || networkState == model.DeviceNetworkType_WIFI)
}

// applyDownloadStateLocked starts or stops the downloader. The settings
// (isEnabled, wifiOnly) are not touched: a downloader stopped because the
// device left Wi-Fi starts again when it is back.
func (s *service) applyDownloadStateLocked(run, limitChanged bool) {
	sizeLimitBytes := s.sizeLimitMb * 1024 * 1024

	if run {
		if s.downloader == nil {
			s.downloader = s.newDownloader(sizeLimitBytes)
			s.downloader.start()
		} else if limitChanged {
			// Size limit changed: restart downloader to update subscription filters
			s.downloader.stop()
			s.downloader = s.newDownloader(sizeLimitBytes)
			s.downloader.start()
		}
	} else if s.downloader != nil {
		s.downloader.stop()
		s.downloader = nil
	}
}

func (s *service) CacheFile(spaceId string, fileId domain.FileId) {
	if s.hasRootBlock(spaceId, fileId) {
		// The file's root block is already present in the local flatfs, so the
		// file has (almost certainly) been cached before. Skip the warm-up to
		// avoid a redundant DAG walk. Missing child blocks are a tolerated edge
		// case: the proxy store refetches them on demand when the file is read.
		s.skippedFiles.Add(1)
		return
	}
	s.cacheWarmer.enqueue(spaceId, fileId)
}

type stat struct {
	// SkippedFiles is the number of CacheFile requests skipped because the file's
	// root block was already cached locally.
	SkippedFiles int64 `json:"skippedFiles"`
	// EnqueuedFiles is the number of files accepted into the warm-up queue.
	EnqueuedFiles int64 `json:"enqueuedFiles"`
	// WarmedUpFiles is the number of files whose warm-up finished successfully.
	WarmedUpFiles int64 `json:"warmedUpFiles"`
	// CancelledBeforeStart is the number of queued warm-ups cancelled before they started.
	CancelledBeforeStart int64 `json:"cancelledBeforeStart"`
}

func (s *service) ProvideStat() any {
	st := stat{SkippedFiles: s.skippedFiles.Load()}
	if s.cacheWarmer != nil {
		st.EnqueuedFiles = s.cacheWarmer.enqueued.Load()
		st.WarmedUpFiles = s.cacheWarmer.warmedUp.Load()
		st.CancelledBeforeStart = s.cacheWarmer.cancelledBeforeStart.Load()
	}
	return st
}

func (s *service) StatId() string {
	return "cache"
}

func (s *service) StatType() string {
	return CName
}

// hasRootBlock reports whether the file's root block already exists in the local
// blockstore. It is a pure local key-existence check (flatfs stat) — no block is
// read, decrypted or fetched from a remote peer.
func (s *service) hasRootBlock(spaceId string, fileId domain.FileId) bool {
	rootCid, err := cid.Parse(fileId.String())
	if err != nil {
		return false
	}
	ctx := fileblockstore.CtxWithSpaceId(s.ctx, spaceId)
	exists, err := s.commonFile.HasCid(ctx, rootCid)
	if err != nil {
		log.Warn("cache file: check root block existence", zap.Error(err))
		return false
	}
	return exists
}

func (s *service) CancelFileCaching(fileId domain.FileId) {
	s.cacheWarmer.cancelTask(fileId)
}

func (s *service) networkStateChanged(networkState model.DeviceNetworkType) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.applyDownloadStateLocked(s.allowedOnLocked(networkState), false)
}

// DeviceConnected implements accountp2p.DeviceObserver: a device that just
// connected may hold files that are not backed up.
func (s *service) DeviceConnected(peer.Peer) {
	s.wakeUnbacked()
}

// wakeUnbacked asks the prober of the files that are not backed up to ask the
// connected devices now.
func (s *service) wakeUnbacked() {
	s.lock.Lock()
	d := s.downloader
	s.lock.Unlock()
	if d != nil && d.unbacked != nil {
		d.unbacked.wake()
	}
}

// DeviceDisconnected implements accountp2p.DeviceObserver.
func (s *service) DeviceDisconnected(peer.Peer) {}

func (s *service) DownloadToLocalStore(ctx context.Context, spaceId string, fileCid domain.FileId, blocksLimit int) error {
	return s.downloadToLocalStore(ctx, spaceId, fileCid, blocksLimit, false)
}

// downloadNotBackedUp downloads a file the file node does not hold. Its
// blocks are read from own devices before the node. It differs from the
// download of a backed-up file in three ways, all so that such a file can
// neither hold a worker nor be reported as downloaded when it is not:
//   - the node is not asked to wait for the block: a file that is not backed
//     up may never be uploaded, and the wait has no end;
//   - a block that cannot be read fails the download;
//   - every block must be in the local store afterwards: a write to the
//     local store that failed is only logged on the read path.
func (s *service) downloadNotBackedUp(ctx context.Context, spaceId string, fileCid domain.FileId) error {
	ctx = rpcstore.ContextWithBackupState(ctx, rpcstore.NotBackedUp)
	return s.downloadToLocalStore(ctx, spaceId, fileCid, 0, true)
}

// downloadToLocalStore walks the file's DAG, which pulls every block into the
// local store. strict is the download of a file that is not backed up (see
// downloadNotBackedUp); without it the node may wait for a block and the
// walk's error is dropped, as it always was for files the node holds.
func (s *service) downloadToLocalStore(ctx context.Context, spaceId string, fileCid domain.FileId, blocksLimit int, strict bool) error {
	ctx = downloadContext(ctx, strict)

	dagService := s.dagServiceForSpace(spaceId)

	rootCid, err := cid.Parse(fileCid.String())
	if err != nil {
		return fmt.Errorf("parse cid: %w", err)
	}

	rootNode, err := dagService.Get(ctx, rootCid)
	if err != nil {
		return fmt.Errorf("get root node: %w", err)
	}

	visited := map[cid.Cid]struct{}{}
	walker := ipld.NewWalker(ctx, ipld.NewNavigableIPLDNode(rootNode, dagService))
	err = walker.Iterate(func(navNode ipld.NavigableNode) error {
		node := navNode.GetIPLDNode()
		if _, ok := visited[node.Cid()]; !ok {
			visited[node.Cid()] = struct{}{}

			if blocksLimit > 0 && len(visited) >= blocksLimit {
				// Stop iterating
				return ipld.EndOfDag
			}
		}
		return nil
	})
	if errors.Is(err, ipld.EndOfDag) {
		return nil
	}
	if strict {
		if err != nil {
			return fmt.Errorf("walk file dag: %w", err)
		}
		return s.requireStoredLocally(spaceId, visited)
	}
	return nil
}

// downloadContext is the read context of a download. Only the download of a
// backed-up file lets the node wait for a block.
func downloadContext(ctx context.Context, strict bool) context.Context {
	if strict {
		return ctx
	}
	return rpcstore.ContextWithWaitAvailable(ctx)
}

// requireStoredLocally checks that every block of a walked file is in the
// local store.
func (s *service) requireStoredLocally(spaceId string, visited map[cid.Cid]struct{}) error {
	ctx := fileblockstore.CtxWithSpaceId(s.ctx, spaceId)
	for c := range visited {
		exists, err := s.commonFile.HasCid(ctx, c)
		if err != nil {
			return fmt.Errorf("check block %s in the local store: %w", c.String(), err)
		}
		if !exists {
			return fmt.Errorf("block %s was read but is not in the local store", c.String())
		}
	}
	return nil
}

func (s *service) dagServiceForSpace(spaceID string) ipld.DAGService {
	return filehelper.NewDAGServiceWithSpaceID(spaceID, s.dagService)
}
