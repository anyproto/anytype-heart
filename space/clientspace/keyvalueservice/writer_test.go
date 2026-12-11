package keyvalueservice

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anyproto/any-sync/commonspace/object/keyvalue/keyvaluestorage"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue/keyvaluestorage/innerstorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStorage serves prepared rows. The stored value of a row is its plain
// payload: the decryptor hands it back, or fails for a row marked unreadable.
type fakeStorage struct {
	rows       []innerstorage.KeyValue
	unreadable map[string]struct{}
}

func (f *fakeStorage) decrypt(kv innerstorage.KeyValue) ([]byte, error) {
	if _, bad := f.unreadable[kv.KeyPeerId]; bad {
		return nil, errors.New("no read key")
	}
	return kv.Value.Value, nil
}

func (f *fakeStorage) Id() string     { return "storage" }
func (f *fakeStorage) Prepare() error { return nil }
func (f *fakeStorage) Set(context.Context, string, []byte) error {
	return nil
}
func (f *fakeStorage) SetRaw(context.Context, ...*spacesyncproto.StoreKeyValue) error {
	return nil
}
func (f *fakeStorage) DeletePrefix(context.Context, string) error { return nil }
func (f *fakeStorage) GetAll(_ context.Context, key string, get func(decryptor keyvaluestorage.Decryptor, values []innerstorage.KeyValue) error) error {
	var rows []innerstorage.KeyValue
	for _, row := range f.rows {
		// by prefix, as any-sync's storage reads
		if strings.HasPrefix(row.Key, key) {
			rows = append(rows, row)
		}
	}
	return get(f.decrypt, rows)
}
func (f *fakeStorage) Iterate(context.Context, func(decryptor keyvaluestorage.Decryptor, key string, values []innerstorage.KeyValue) (bool, error)) error {
	return nil
}
func (f *fakeStorage) InnerStorage() innerstorage.KeyValueStorage { return nil }

type fixture struct {
	*service
	storage *fakeStorage
}

func newFixture(t *testing.T) *fixture {
	storage := &fakeStorage{unreadable: map[string]struct{}{}}
	return &fixture{
		service: &service{
			keyValueStore:   storage,
			subscriptions:   make(map[string]map[string]subscription),
			keyToDerivedKey: make(map[string]derivedKey),
			// set, so no ACL is needed to derive keys
			spaceSalt: []byte("salt"),
		},
		storage: storage,
	}
}

// addRow stores a row written by peerId: under the derived key of storedUnder,
// carrying innerKey inside its value.
func (fx *fixture) addRow(t *testing.T, storedUnder, innerKey, peerId, identity string, data []byte) innerstorage.KeyValue {
	derived, err := fx.getDerivedKey(storedUnder)
	require.NoError(t, err)
	encoded, err := encodeKeyValuePair(innerKey, data)
	require.NoError(t, err)
	row := innerstorage.KeyValue{
		KeyPeerId:      innerstorage.KeyPeerId(string(derived), peerId),
		Key:            string(derived),
		PeerId:         peerId,
		Identity:       identity,
		TimestampMicro: 42,
		Value:          innerstorage.Value{Value: encoded},
	}
	fx.storage.rows = append(fx.storage.rows, row)
	return row
}

func TestService_Get(t *testing.T) {
	t.Run("returns the writer of every row", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addRow(t, "key", "key", "peer1", "account1", []byte("one"))
		fx.addRow(t, "key", "key", "peer2", "account1", []byte("two"))
		want := []Value{
			{Key: "key", Data: []byte("one"), TimestampMicro: 42, PeerId: "peer1", Identity: "account1"},
			{Key: "key", Data: []byte("two"), TimestampMicro: 42, PeerId: "peer2", Identity: "account1"},
		}

		// when
		got, err := fx.Get(context.Background(), "key")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("unreadable row is skipped and the others are returned", func(t *testing.T) {
		// given
		fx := newFixture(t)
		bad := fx.addRow(t, "key", "key", "peer1", "account1", []byte("one"))
		fx.storage.unreadable[bad.KeyPeerId] = struct{}{}
		fx.addRow(t, "key", "key", "peer2", "account1", []byte("two"))
		want := []Value{
			{Key: "key", Data: []byte("two"), TimestampMicro: 42, PeerId: "peer2", Identity: "account1"},
		}

		// when
		got, err := fx.Get(context.Background(), "key")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("row under a longer storage key with the same prefix is dropped", func(t *testing.T) {
		// given: a row whose storage key only starts with the derived key,
		// and which names the key inside its value
		fx := newFixture(t)
		row := fx.addRow(t, "key", "key", "peer1", "account1", []byte("one"))
		longer := row
		longer.Key = row.Key + "0"
		longer.KeyPeerId = innerstorage.KeyPeerId(longer.Key, "peer2")
		longer.PeerId = "peer2"
		fx.storage.rows = append(fx.storage.rows, longer)
		want := []Value{
			{Key: "key", Data: []byte("one"), TimestampMicro: 42, PeerId: "peer1", Identity: "account1"},
		}

		// when
		got, err := fx.Get(context.Background(), "key")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("row carrying another key inside is dropped", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addRow(t, "key", "other key", "peer1", "account1", []byte("one"))

		// when
		got, err := fx.Get(context.Background(), "key")

		// then
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

func TestService_observeChanges(t *testing.T) {
	t.Run("observer receives the writer", func(t *testing.T) {
		// given
		fx := newFixture(t)
		row := fx.addRow(t, "key", "key", "peer1", "account1", []byte("one"))
		var got []Value
		require.NoError(t, fx.SubscribeForKey("key", "test", func(_ string, val Value) {
			got = append(got, val)
		}))
		want := []Value{
			{Key: "key", Data: []byte("one"), TimestampMicro: 42, PeerId: "peer1", Identity: "account1"},
		}

		// when
		fx.observeChanges(fx.storage.decrypt, []innerstorage.KeyValue{row})

		// then
		assert.Equal(t, want, got)
	})
	t.Run("row stored under another key is not delivered", func(t *testing.T) {
		// given
		fx := newFixture(t)
		row := fx.addRow(t, "other key", "key", "peer1", "account1", []byte("one"))
		var got []Value
		require.NoError(t, fx.SubscribeForKey("key", "test", func(_ string, val Value) {
			got = append(got, val)
		}))

		// when
		fx.observeChanges(fx.storage.decrypt, []innerstorage.KeyValue{row})

		// then
		assert.Empty(t, got)
	})
}
