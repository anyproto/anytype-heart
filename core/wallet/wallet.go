package wallet

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	"github.com/anyproto/anytype-heart/metrics"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

const (
	CName         = accountservice.CName
	keyFileDevice = "device.key"
)

var log = logging.Logger("wallet")

type EthPrivateKey = *ecdsa.PrivateKey
type EthAddress = common.Address

var EmptyEthereumAddress = common.HexToAddress("0x0000000000000000000000000000000000000000")

type wallet struct {
	rootPath      string
	repoPath      string // other components will init their files/dirs inside
	lang          string
	deviceKeyPath string

	// appLinkMu serializes app-link file mutations against each other and
	// against reads. Without it, UpdateAppLinkGrant racing RevokeAppLink can
	// resurrect a revoked key: the update opens the file, the revoke unlinks
	// it and sweeps the sessions, then the update renames its rewrite back
	// into place — a fully valid record for a key the user was told is gone.
	// Writers exclude each other and readers; a revoke that wins makes the
	// in-flight update fail with ErrAppLinkNotFound. Readers take the shared
	// side so an open read handle can never collide with a writer's rename
	// (a hard failure on Windows, which opens files without delete sharing).
	appLinkMu sync.RWMutex

	accountKey crypto.PrivKey
	deviceKey  crypto.PrivKey
	masterKey  crypto.PrivKey
	// this key is used to sign ethereum transactions
	// and use Any Naming Service
	ethereumKey ecdsa.PrivateKey

	// this is needed for any-sync
	accountData *accountdata.AccountKeys
}

func (r *wallet) GetAccountPrivkey() crypto.PrivKey {
	return r.accountData.SignKey
}

func (r *wallet) GetDevicePrivkey() crypto.PrivKey {
	return r.accountData.PeerKey
}

func (r *wallet) GetMasterKey() crypto.PrivKey {
	return r.masterKey
}

func (r *wallet) GetAccountEthPrivkey() *ecdsa.PrivateKey {
	return &r.ethereumKey
}

func (r *wallet) GetAccountEthAddress() EthAddress {
	key := r.ethereumKey
	if key == (ecdsa.PrivateKey{}) {
		return EmptyEthereumAddress
	}

	publicKey := r.ethereumKey.Public()

	// eat the error, we know it's an ecdsa.PublicKey
	publicKeyECDSA, _ := publicKey.(*ecdsa.PublicKey)
	ethAddress := ethcrypto.PubkeyToAddress(*publicKeyECDSA)

	return common.HexToAddress(ethAddress.String())
}

func (r *wallet) Init(a *app.App) (err error) {
	if r.accountKey == nil {
		return fmt.Errorf("no account key present")
	}
	if r.deviceKey == nil {
		if r.deviceKeyPath == "" {
			return fmt.Errorf("no path for device key")
		}
		r.deviceKey, err = r.loadOrCreateDeviceKey()
		if err != nil {
			return err
		}
	}

	err = os.MkdirAll(filepath.Join(r.repoPath, appLinkKeysDirectory), 0700)
	if err != nil {
		return fmt.Errorf("failed to create app link directory: %w", err)
	}

	peerId := r.deviceKey.GetPublic().PeerId()
	accountId := r.accountKey.GetPublic().Account()
	metrics.Service.SetDeviceId(peerId)
	metrics.Service.SetUserId(accountId)

	r.accountData = accountdata.New(r.deviceKey, r.accountKey)
	return nil
}

// loadOrCreateDeviceKey attempts to load device key from file.
// If the file is missing or corrupted, it generates a new device key and saves it.
func (r *wallet) loadOrCreateDeviceKey() (crypto.PrivKey, error) {
	deviceKey, err := r.loadDeviceKey()
	if err == nil {
		return deviceKey, nil
	}

	// Device key is missing or corrupted, generate a new one
	if errors.Is(err, os.ErrNotExist) {
		log.Warnf("device key not found, generating new one")
	} else {
		log.Warnf("device key corrupted, generating new one: %v", err)
	}

	deviceKey, _, err = crypto.GenerateRandomEd25519KeyPair()
	if err != nil {
		return nil, fmt.Errorf("failed to generate device key: %w", err)
	}

	if err := r.saveDeviceKey(deviceKey); err != nil {
		return nil, fmt.Errorf("failed to save device key: %w", err)
	}

	return deviceKey, nil
}

func (r *wallet) loadDeviceKey() (crypto.PrivKey, error) {
	b, err := os.ReadFile(r.deviceKeyPath)
	if err != nil {
		return nil, err
	}
	dec, err := r.accountKey.Decrypt(b)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt device keyfile: %w", err)
	}
	return crypto.UnmarshalEd25519PrivateKeyProto(dec)
}

func (r *wallet) saveDeviceKey(deviceKey crypto.PrivKey) error {
	proto, err := deviceKey.Marshall()
	if err != nil {
		return fmt.Errorf("failed to marshal device key: %w", err)
	}
	encProto, err := r.accountKey.GetPublic().Encrypt(proto)
	if err != nil {
		return fmt.Errorf("failed to encrypt device key: %w", err)
	}
	return os.WriteFile(r.deviceKeyPath, encProto, 0400)
}

func (r *wallet) RepoPath() string {
	return r.repoPath
}

func (r *wallet) FtsPrimaryLang() string {
	return r.lang
}

func (r *wallet) RootPath() string {
	return r.rootPath
}

func (r *wallet) Name() (name string) {
	return CName
}

func (r *wallet) Account() *accountdata.AccountKeys {
	return r.accountData
}

func NewWithAccountRepo(rootPath string, derivationResult crypto.DerivationResult, lang string) Wallet {
	accountId := derivationResult.Identity.GetPublic().Account()
	repoPath := filepath.Join(rootPath, accountId)
	return &wallet{
		rootPath:      rootPath,
		repoPath:      repoPath,
		lang:          lang,
		masterKey:     derivationResult.MasterKey,
		accountKey:    derivationResult.Identity,
		deviceKeyPath: filepath.Join(repoPath, keyFileDevice),
		ethereumKey:   derivationResult.EthereumIdentity,
	}
}

func NewWithRepoDirAndRandomKeys(repoPath string) Wallet {
	pk1, _, _ := crypto.GenerateRandomEd25519KeyPair()
	pk2, _, _ := crypto.GenerateRandomEd25519KeyPair()

	return NewWithRepoPathAndKeys(repoPath, pk1, pk2)
}
func NewWithRepoPathAndKeys(repoPath string, accountKeypair, deviceKeypair crypto.PrivKey) Wallet {
	return &wallet{
		repoPath:   repoPath,
		accountKey: accountKeypair,
		deviceKey:  deviceKeypair,
	}
}

type Wallet interface {
	RootPath() string
	RepoPath() string
	FtsPrimaryLang() string
	GetAccountPrivkey() crypto.PrivKey
	GetDevicePrivkey() crypto.PrivKey
	GetMasterKey() crypto.PrivKey

	GetAccountEthPrivkey() EthPrivateKey
	GetAccountEthAddress() EthAddress

	ReadAppLink(appKey string) (*AppLinkInfo, error)
	PersistAppLink(name string, scope model.AccountAuthLocalApiScope, expireAt int64, grant *AppLinkGrant) (appInfo *AppLinkInfo, err error)
	UpdateAppLinkGrant(appHash string, grant *AppLinkGrant) error
	UpdateAppLinkLastUsed(appHash string, lastUsedAt int64) error
	ListAppLinks() ([]*AppLinkInfo, error)
	RevokeAppLink(appHash string) error

	accountservice.Service
	app.Component
}
