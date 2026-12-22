package syncgrants

import (
	"context"
	"errors"
	"fmt"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authclient"

	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoreprovider"
	"github.com/anyproto/anytype-heart/util/keyvaluestore"
)

// savedReceipt is the stored form of authclient.Saved.
type savedReceipt struct {
	Receipt []byte `json:"receipt,omitempty"`
	// Enforced is kept for the receipt client only; nothing else reads it.
	Enforced bool `json:"enforced,omitempty"`
}

// receiptStore keeps the sync receipt state in the system collection of the account.
type receiptStore struct {
	store keyvaluestore.Store[savedReceipt]
}

// NewReceiptStore creates the store the receipt client keeps its state in.
func NewReceiptStore() authclient.Store {
	return &receiptStore{}
}

func (s *receiptStore) Name() string {
	return authclient.CNameStore
}

func (s *receiptStore) Init(a *app.App) error {
	provider := app.MustComponent[anystoreprovider.Provider](a)
	s.store = keyvaluestore.NewJsonFromCollection[savedReceipt](provider.GetSystemCollection())
	return nil
}

func (s *receiptStore) LoadReceipt(ctx context.Context, networkId, account string) (saved authclient.Saved, err error) {
	got, err := s.store.Get(ctx, anystoreprovider.SystemKeys.SyncReceipt(networkId, account))
	if errors.Is(err, anystore.ErrDocNotFound) {
		return authclient.Saved{}, nil
	}
	if err != nil {
		return authclient.Saved{}, fmt.Errorf("get sync receipt: %w", err)
	}
	return authclient.Saved{Receipt: got.Receipt, Enforced: got.Enforced}, nil
}

func (s *receiptStore) SaveReceipt(ctx context.Context, networkId, account string, saved authclient.Saved) error {
	err := s.store.Set(ctx, anystoreprovider.SystemKeys.SyncReceipt(networkId, account), savedReceipt{
		Receipt:  saved.Receipt,
		Enforced: saved.Enforced,
	})
	if err != nil {
		return fmt.Errorf("set sync receipt: %w", err)
	}
	return nil
}
