package accountobject

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/storestate"
	"github.com/anyproto/anytype-heart/core/block/source"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
)

// What the user set for a device of the account is kept in the account
// collection, next to the account document: one document per device, with
// the id "device/<peer id>". It exists only once a device was renamed or
// hidden.
//
// No handler and no migration is needed for it: the account handler upserts
// a modify of any document id, so a version that knows nothing of these
// documents stores them all the same, and has them after its upgrade.
const (
	deviceDocumentPrefix = "device/"
	deviceNameKey        = "name"
	deviceHiddenKey      = "hidden"
)

// ErrEmptyDeviceId is returned for a device setting without a device.
var ErrEmptyDeviceId = errors.New("empty device id")

func deviceDocumentId(peerId string) string {
	return deviceDocumentPrefix + peerId
}

// SetDeviceName sets the nickname of a device; "" removes it.
func (a *accountObject) SetDeviceName(ctx context.Context, peerId, name string) error {
	// Builder.Modify takes a string as encoded JSON, so the nickname is
	// encoded here: a quote in it must not end the value. The encoded bytes
	// go in as a string, since a []byte would be encoded once more.
	encoded, err := json.Marshal(name)
	if err != nil {
		return fmt.Errorf("encode device name: %w", err)
	}
	return a.setDeviceValue(ctx, peerId, deviceNameKey, string(encoded))
}

// SetDeviceHidden hides a device from the device list, or shows it again.
func (a *accountObject) SetDeviceHidden(ctx context.Context, peerId string, hidden bool) error {
	return a.setDeviceValue(ctx, peerId, deviceHiddenKey, hidden)
}

// setDeviceValue pushes one field of a device's document. The push runs on
// the caller's context: a caller that gave up must not have its change
// written later.
func (a *accountObject) setDeviceValue(ctx context.Context, peerId, key string, value any) error {
	if peerId == "" {
		return ErrEmptyDeviceId
	}
	builder := &storestate.Builder{}
	err := builder.Modify(collectionName, deviceDocumentId(peerId), []string{key}, pb.ModifyOp_Set, value)
	if err != nil {
		return fmt.Errorf("build device change: %w", err)
	}
	_, err = a.storeSource.PushStoreChange(ctx, source.PushStoreChangeParams{
		Changes: builder.ChangeSet,
		State:   a.state,
		Time:    time.Now(),
	})
	if err != nil {
		return fmt.Errorf("push device change: %w", err)
	}
	return nil
}

// DeviceSettings returns what was set for the devices, by peer id. A device
// nothing was set for is not in the result.
func (a *accountObject) DeviceSettings(ctx context.Context) (map[string]domain.DeviceSettings, error) {
	coll, err := a.state.Collection(ctx, collectionName)
	if err != nil {
		return nil, fmt.Errorf("get collection: %w", err)
	}
	// the collection holds the account document and the few device ones
	iter, err := coll.Find(nil).Iter(ctx)
	if err != nil {
		return nil, fmt.Errorf("find documents: %w", err)
	}
	defer iter.Close()
	settings := map[string]domain.DeviceSettings{}
	for iter.Next() {
		doc, err := iter.Doc()
		if err != nil {
			return nil, fmt.Errorf("read document: %w", err)
		}
		id := string(doc.Value().GetStringBytes(idKey))
		peerId, isDevice := strings.CutPrefix(id, deviceDocumentPrefix)
		if !isDevice || peerId == "" {
			continue
		}
		settings[peerId] = domain.DeviceSettings{
			Name:   string(doc.Value().GetStringBytes(deviceNameKey)),
			Hidden: doc.Value().GetBool(deviceHiddenKey),
		}
	}
	if err = iter.Err(); err != nil {
		return nil, fmt.Errorf("iterate documents: %w", err)
	}
	return settings, nil
}

// SetDevicesObserver registers the one observer of changes to the account
// Object's store, nil to remove it. It is called after a local push and after
// a received change were applied, with the Object's lock held: it must
// return at once and must not come back into the Object. It is not called
// for the replay at open, so the caller reads DeviceSettings in the same
// locked visit in which it registers.
func (a *accountObject) SetDevicesObserver(observer func()) {
	a.devicesObserver = observer
}

// onClose is the Object's close hook. It runs with the Object's lock held,
// which every call of the observer holds too, so the observer cannot be
// called while or after it is cleared.
func (a *accountObject) onClose(smartblock.ApplyInfo) error {
	a.devicesObserver = nil
	return nil
}
