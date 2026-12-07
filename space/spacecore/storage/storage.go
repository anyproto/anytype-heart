package storage

import (
	"context"

	anystore "github.com/anyproto/any-store"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/spacestorage"

	"github.com/anyproto/anytype-heart/space/spacecore/storage/anystorage"
)

type SpaceStorageMode int

const (
	SpaceStorageModeSqlite SpaceStorageMode = iota // used for new account repos
	SpaceStorageModeBadger                         // used for existing account repos
)

type ClientStorage interface {
	spacestorage.SpaceStorageProvider
	app.ComponentRunnable
	AllSpaceIds() (ids []string, err error)
	DeleteSpaceStorage(ctx context.Context, spaceId string) error
	ListCorruptedBackups() []CorruptedBackup
	DeleteBackup(backupPath string) error
}

// CorruptedBackup represents a backup of a corrupted space storage
type CorruptedBackup = anystorage.CorruptedBackup

// storageService is a proxy for the actual storage implementation
type storageService struct {
	ClientStorage
}

type ACLStorageCreator interface {
	CreateSpaceStorageWithACL(context.Context, spacestorage.SpaceStorageCreatePayload, []list.StorageRecord) (spacestorage.SpaceStorage, error)
}

func (s *storageService) CreateSpaceStorageWithACL(ctx context.Context, payload spacestorage.SpaceStorageCreatePayload, records []list.StorageRecord) (spacestorage.SpaceStorage, error) {
	return s.ClientStorage.(ACLStorageCreator).CreateSpaceStorageWithACL(ctx, payload, records)
}

func New() ClientStorage {
	return &storageService{}
}

type configGetter interface {
	GetNewSpaceStorePath() string
	GetAnyStoreConfig() *anystore.Config
}

func (s *storageService) Name() (name string) {
	return spacestorage.CName
}

func (s *storageService) Init(a *app.App) (err error) {
	getter := a.MustComponent("config").(configGetter)
	s.ClientStorage = anystorage.New(getter.GetNewSpaceStorePath(), getter.GetAnyStoreConfig())
	return s.ClientStorage.Init(a)
}
