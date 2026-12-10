package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/anyproto/any-sync/app"

	"github.com/anyproto/anytype-heart/core/anytype"
	"github.com/anyproto/anytype-heart/core/anytype/account"
	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/block"
	"github.com/anyproto/anytype-heart/core/block/detailservice"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/domain/objectorigin"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/core"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/util/namegenerator"
)

func (s *Service) AccountCreate(ctx context.Context, req *pb.RpcAccountCreateRequest) (newAcc *model.Account, err error) {
	// published before the lock wait, so a stop can reach this start at any
	// point of it; retracted under the lock, last (see app_start.go)
	run := s.beginStart(ctx, "")
	s.lock.Lock()
	defer s.lock.Unlock()
	s.finishPendingStop()
	defer s.endStart(run, s.app)
	ctx = run.ctx
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.requireClientWithVersion()

	if s.derivedKeys == nil {
		return nil, ErrWalletNotInitialized
	}

	accountID := s.derivedKeys.Identity.GetPublic().Account()
	if err = s.switchAccountLease(ctx, s.rootPath, accountID); err != nil {
		return nil, err
	}
	appStarted := false
	defer func() {
		if !appStarted && err != nil {
			err = errors.Join(err, s.releaseAccountLease())
		}
	}()

	// The creation marker is in the repository from its first moment: the
	// account Object is created by this device only, and a repository
	// without the marker is an existing account that waits for its Object.
	err = core.WalletInitNewAccountRepo(s.rootPath, s.derivedKeys.Identity, func(repoDir string) error {
		return config.WriteAccountCreationMarker(repoDir, accountID)
	})
	if err != nil {
		return nil, err
	}

	if err := s.handleCustomStorageLocation(req, accountID); err != nil {
		return nil, err
	}

	cfg := anytype.BootstrapConfig(true, req.JoinStreamUrl)
	if req.DisableLocalNetworkSync {
		cfg.DontStartLocalNetworkSyncAutomatically = true
	}
	if req.PreferYamuxTransport {
		cfg.PeferYamuxTransport = true
	}
	if req.EnableMembershipV2 {
		cfg.EnableMembershipV2 = true
	}
	if req.NetworkMode > 0 {
		cfg.NetworkMode = req.NetworkMode
		cfg.NetworkCustomConfigFilePath = req.NetworkCustomConfigFilePath
	}
	if req.JsonApiListenAddr != "" {
		cfg.JsonApiListenAddr = req.JsonApiListenAddr
	}
	cfg.RequestedGlobalP2P = req.GlobalP2P
	comps := []app.Component{
		cfg,
		anytype.BootstrapWallet(s.rootPath, *s.derivedKeys, s.fulltextPrimaryLanguage),
		s.eventSender,
	}

	newAcc = &model.Account{Id: accountID}

	// todo: remove the local data of a cancelled account create
	s.app, err = s.startNewApp(ctx, pb.EventAccountRecovery_NewAccount, comps...)
	if err != nil {
		return newAcc, errors.Join(ErrFailedToStartApplication, err)
	}
	appStarted = true

	err = s.setProfileDetails(ctx, req, newAcc)
	if err != nil {
		return newAcc, fmt.Errorf("set profile details: %w", err)
	}
	return newAcc, nil
}

func (s *Service) handleCustomStorageLocation(req *pb.RpcAccountCreateRequest, accountID string) error {
	if req.StorePath != "" && req.StorePath != s.rootPath {
		configPath := filepath.Join(s.rootPath, accountID, config.ConfigFileName)
		storePath := filepath.Join(req.StorePath, accountID)
		err := os.MkdirAll(storePath, 0700)
		if err != nil {
			return errors.Join(ErrFailedToCreateLocalRepo, err)
		}
		// Bootstrap config will later read this config with custom storage location
		if err := config.BootstrapPersistedConfig(configPath, config.PersistedConfig{CustomFileStorePath: storePath}); err != nil {
			return errors.Join(ErrFailedToWriteConfig, err)
		}
	}
	return nil
}

func (s *Service) setProfileDetails(ctx context.Context, req *pb.RpcAccountCreateRequest, newAcc *model.Account) error {
	spaceService := app.MustComponent[space.Service](s.app)
	techSpaceId := spaceService.TechSpaceId()
	var err error
	newAcc.Info, err = app.MustComponent[account.Service](s.app).GetInfo(ctx)
	if err != nil {
		return err
	}
	// TODO: remove it release 8, this is need for client to set "My First Space" as space name
	newAcc.Info.AccountSpaceId = spaceService.FirstCreatedSpaceId()

	profileName := req.Name
	if profileName == "" {
		nameGenerator := namegenerator.NewNameGenerator(time.Now().UnixNano())
		profileName = nameGenerator.Generate()
	}

	profileDetails := []domain.Detail{
		{
			Key:   bundle.RelationKeyName,
			Value: domain.String(profileName),
		},
		{
			Key:   bundle.RelationKeyIconOption,
			Value: domain.Int64(req.Icon),
		},
	}

	if req.GetAvatarLocalPath() != "" {
		bs := s.app.MustComponent(block.CName).(*block.Service)
		hash, _, _, err := bs.UploadFile(context.Background(), techSpaceId, block.FileUploadRequest{
			RpcFileUploadRequest: pb.RpcFileUploadRequest{
				LocalPath: req.GetAvatarLocalPath(),
				Type:      model.BlockContentFile_Image,
				ImageKind: model.ImageKind_Icon,
			},
			ObjectOrigin: objectorigin.None(),
		})
		if err != nil {
			log.Warnf("can't add avatar: %v", err)
		} else {
			profileDetails = append(profileDetails, domain.Detail{
				Key:   bundle.RelationKeyIconImage,
				Value: domain.String(hash),
			})
		}
	}
	accId, err := spaceService.TechSpace().AccountObjectId()
	if err != nil {
		return errors.Join(ErrSetDetails, err)
	}
	ds := app.MustComponent[detailservice.Service](s.app)
	if err = ds.SetDetails(nil, accId, profileDetails); err != nil {
		return errors.Join(ErrSetDetails, err)
	}
	return nil
}
