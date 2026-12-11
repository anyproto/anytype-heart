package application

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	trace2 "runtime/trace"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/secureservice/handshake"

	"github.com/anyproto/anytype-heart/core/anytype"
	"github.com/anyproto/anytype-heart/core/anytype/account"
	"github.com/anyproto/anytype-heart/core/configfetcher"
	walletComp "github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/metrics"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/core"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
)

var (
	ErrEmptyAccountID      = errors.New("empty account id")
	ErrNoMnemonicProvided  = errors.New("no mnemonic provided")
	ErrIncompatibleVersion = errors.New("can't fetch account's data because remote nodes have incompatible protocol version. Please update anytype to the latest version")

	ErrAnotherProcessIsRunning   = errors.New("another anytype process is running")
	ErrFailedToFindAccountInfo   = errors.New("failed to find account info")
	ErrAccountIsDeleted          = errors.New("account is deleted")
	ErrAccountStoreIsNotMigrated = errors.New("account store is not migrated")
)

func (s *Service) AccountSelect(ctx context.Context, req *pb.RpcAccountSelectRequest) (*model.Account, error) {
	if req.Id == "" {
		return nil, ErrEmptyAccountID
	}
	if err := s.validateAccountID(req.Id); err != nil {
		return nil, err
	}
	rootPath := req.RootPath
	if rootPath == "" {
		rootPath = s.rootPath
	}
	if info, err := os.Stat(filepath.Join(rootPath, req.Id)); err != nil || !info.IsDir() {
		// Cold AccountSelect: the repo folder for this account is not on
		// disk. For an existing user this means local data was wiped
		// (reinstall, manual delete, new device). Worth knowing at support
		// time — fires once per cold select.
		log.Warnw("AccountSelect: cold start", "accountId", req.Id)
	}
	curMigration, err := s.migrationManager.getOrCreateMigration(rootPath, req.Id, req.FulltextPrimaryLanguage)
	if err != nil {
		return nil, errors.Join(ErrFailedToStartApplication, err)
	}
	if !curMigration.successful() {
		return nil, ErrAccountStoreIsNotMigrated
	}
	if s.migrationManager.isRunning() {
		return nil, ErrMigrationRunning
	}

	if startupTraceEnabled && runtime.GOOS != "android" && runtime.GOOS != "ios" {
		s.traceRecorder.start()
		defer s.traceRecorder.stop()
	}
	run := s.beginStart(ctx, curMigration.key)
	s.lock.Lock()
	defer s.lock.Unlock()
	s.finishPendingStop()
	defer s.endStart(run, s.app)
	ctx = run.ctx

	s.requireClientWithVersion()

	warm := s.app != nil &&
		req.Id == s.app.MustComponent(walletComp.CName).(walletComp.Wallet).GetAccountPrivkey().GetPublic().Account() &&
		s.accountLease != nil &&
		s.accountLease.Matches(rootPath, req.Id) &&
		s.accountLease.Usable()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if warm {
		// the running account takes a new global P2P preference at runtime
		if err := s.applyGlobalP2PPreference(req.GlobalP2P); err != nil {
			return nil, err
		}

		acc := &model.Account{Id: req.Id}
		var err error
		acc.Info, err = app.MustComponent[account.Service](s.app).GetInfo(ctx)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		go app.MustComponent[configfetcher.ConfigFetcher](s.app).Refetch()
		return acc, nil
	}

	// a select of this target booted while this one waited for the lock, and
	// failed: that is the answer, not a second boot
	if err := s.sharedBootFailure(run); err != nil {
		return nil, err
	}

	acc, err := s.coldSelect(ctx, req, rootPath)
	if err != nil && ctx.Err() == nil {
		s.shareBootFailure(run, err)
	}
	return acc, err
}

func (s *Service) coldSelect(ctx context.Context, req *pb.RpcAccountSelectRequest, rootPath string) (*model.Account, error) {
	// in case user selected account other than the first one(used to perform search)
	// or this is the first time in this session we run the Anytype node
	if err := s.switchAccountLease(ctx, rootPath, req.Id); err != nil {
		return nil, err
	}
	// here the start is published, so a stop can cancel it while the
	// cleanup runs, and the lease names the account directory under the
	// validated, canonical root
	removeLeftoverAccountStopFile(s.accountLease.AccountDir())

	return s.start(ctx, req.Id, rootPath, req.DisableLocalNetworkSync, req.JsonApiListenAddr,
		req.PreferYamuxTransport, req.NetworkMode, req.NetworkCustomConfigFilePath, req.FulltextPrimaryLanguage, req.JoinStreamURL, req.EnableMembershipV2, req.PreferredSpaceId, req.GlobalP2P)
}

// accountStopFile is where an older version kept its AccountStop analytics
// event between an account stop and the next select, which sent and removed
// it. Nothing writes or reads it any more.
const accountStopFile = "account_stop.json"

// removeLeftoverAccountStopFile removes the account_stop.json an older
// version may have left in accountDir, at the select that used to remove it.
// accountDir must be absolute, and only a regular file of that name goes: a
// directory or a link of that name is not what an older version wrote. Best
// effort: a failure is only logged.
func removeLeftoverAccountStopFile(accountDir string) {
	if !filepath.IsAbs(accountDir) {
		return
	}
	path := filepath.Join(accountDir, accountStopFile)
	info, err := os.Lstat(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Debugw("remove leftover account_stop.json", "error", err)
		}
		return
	}
	if !info.Mode().IsRegular() {
		return
	}
	if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Debugw("remove leftover account_stop.json", "error", err)
	}
}

func (s *Service) start(
	ctx context.Context,
	id string,
	rootPath string,
	disableLocalNetworkSync bool,
	jsonApiListenAddr string,
	preferYamux bool,
	networkMode pb.RpcAccountNetworkMode,
	networkConfigFilePath string,
	lang string,
	joinStreamUrl string,
	enableMembershipV2 bool,
	preferredSpaceId string,
	globalP2P pb.RpcAccountGlobalP2PPreference,
) (acc *model.Account, err error) {
	ctx, task := trace2.NewTask(ctx, "application.start")
	defer task.End()

	if rootPath != "" {
		s.rootPath = rootPath
	}
	if lang != "" {
		s.fulltextPrimaryLanguage = lang
	}

	if s.derivedKeys == nil {
		return nil, ErrWalletNotInitialized
	}
	if err = s.acquireAccountLease(ctx, s.rootPath, id); err != nil {
		return nil, err
	}
	appStarted := false
	defer func() {
		if !appStarted && err != nil {
			err = errors.Join(err, s.releaseAccountLease())
		}
	}()

	var repoWasMissing bool
	if _, statErr := os.Stat(filepath.Join(s.rootPath, id)); os.IsNotExist(statErr) {
		repoWasMissing = true
		if err = core.WalletInitRepo(s.rootPath, s.derivedKeys.Identity); err != nil {
			return nil, errors.Join(ErrFailedToCreateLocalRepo, err)
		}
	}

	defer func() {
		if repoWasMissing && !appStarted && err != nil {
			if removeErr := os.RemoveAll(filepath.Join(s.rootPath, id)); removeErr != nil {
				err = errors.Join(err, removeErr)
			}
		}
	}()
	cfg := anytype.BootstrapConfig(false, joinStreamUrl)
	if disableLocalNetworkSync {
		cfg.DontStartLocalNetworkSyncAutomatically = true
	}

	if jsonApiListenAddr != "" {
		cfg.JsonApiListenAddr = jsonApiListenAddr
	}
	if preferYamux {
		cfg.PeferYamuxTransport = true
	}
	if enableMembershipV2 {
		cfg.EnableMembershipV2 = true
	}
	cfg.PreferredSpaceId = preferredSpaceId
	cfg.RequestedGlobalP2P = globalP2P
	if networkMode > 0 {
		cfg.NetworkMode = networkMode
		cfg.NetworkCustomConfigFilePath = networkConfigFilePath
	}
	comps := []app.Component{
		cfg,
		anytype.BootstrapWallet(s.rootPath, *s.derivedKeys, s.fulltextPrimaryLanguage),
		s.eventSender,
	}

	request := "account_select"
	if repoWasMissing {
		// if we have created the repo, we need to highlight that we are recovering the account
		request = request + "_recover"
	}

	ctx = context.WithValue(ctx, metrics.CtxKeyEntrypoint, request)
	mode := pb.EventAccountRecovery_WarmStart
	if repoWasMissing {
		mode = pb.EventAccountRecovery_ColdRecovery
	}
	s.app, err = s.startNewApp(ctx, mode, comps...)
	if err != nil {
		if errors.Is(err, spacesyncproto.ErrSpaceIsDeleted) {
			return nil, errors.Join(ErrAccountIsDeleted, err)
		}
		if errors.Is(err, space.ErrSpaceNotExists) {
			return nil, errors.Join(ErrFailedToFindAccountInfo, err)
		}
		if errors.Is(err, handshake.ErrIncompatibleVersion) {
			return nil, ErrIncompatibleVersion
		}
		return nil, errors.Join(ErrFailedToStartApplication, err)
	}
	appStarted = true

	acc = &model.Account{Id: id}
	acc.Info, err = app.MustComponent[account.Service](s.app).GetInfo(ctx)

	return acc, err
}
