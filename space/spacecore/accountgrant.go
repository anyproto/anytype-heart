package spacecore

import (
	"bytes"
	"context"
	"errors"

	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/spacepayloads"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
	"storj.io/drpc"
)

var errMissingGrant = errors.New("space ACL lacks the head recorded in the SpaceView")

// Older LAN peers return only the ACL root in SpacePull. Their ACL sync
// handler can supply the signed membership history on the same connection.
func fetchGrantHistory(ctx context.Context, p peer.Peer, id string, res *spacesyncproto.SpacePullResponse) error {
	root := &consensusproto.RawRecordWithId{Id: res.Payload.AclPayloadId, Payload: res.Payload.AclPayload}
	req, err := syncacl.NewRequest(p.Id(), root.Id, id, root.Id, root).Proto()
	if err != nil {
		return err
	}
	return bootstrapRPC(ctx, p, func(ctx context.Context, conn drpc.Conn) error {
		stream, err := spacesyncproto.NewDRPCSpaceSyncClient(conn).ObjectSyncRequestStream(ctx, req.(*spacesyncproto.ObjectSyncMessage))
		if err != nil {
			return err
		}
		defer stream.Close()
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		var history response.Response
		if err = history.SetProtoMessage(msg); err != nil {
			return err
		}
		if history.SpaceId != id || history.ObjectId != root.Id || history.Root.GetId() != root.Id || !bytes.Equal(history.Root.GetPayload(), root.Payload) {
			return spacestorage.ErrIncorrectSpaceHeader
		}
		for _, record := range history.Records {
			if record == nil {
				return spacestorage.ErrIncorrectSpaceHeader
			}
			res.AclRecords = append(res.AclRecords, &spacesyncproto.AclRecord{Id: record.Id, AclPayload: record.Payload})
		}
		if n := len(history.Records); n > 0 && history.Records[n-1].Id != history.Head {
			return errMissingGrant
		}
		return nil
	})
}

func validateSpaceGrant(ctx context.Context, id string, res *spacesyncproto.SpacePullResponse, keys *accountdata.AccountKeys, verifier recordverifier.RecordVerifier, expected string) (payload spacestorage.SpaceStorageCreatePayload, records []list.StorageRecord, err error) {
	data := res.GetPayload()
	if id == "" || data.GetSpaceHeader().GetId() != id {
		return payload, nil, spacestorage.ErrIncorrectSpaceHeader
	}
	payload = spacestorage.SpaceStorageCreatePayload{
		SpaceHeaderWithId:   data.SpaceHeader,
		AclWithId:           &consensusproto.RawRecordWithId{Id: data.AclPayloadId, Payload: data.AclPayload},
		SpaceSettingsWithId: &treechangeproto.RawTreeChangeWithId{Id: data.SpaceSettingsPayloadId, RawChange: data.SpaceSettingsPayload},
	}
	if err := spacepayloads.ValidateSpaceStorageCreatePayload(payload); err != nil {
		return payload, nil, err
	}
	mem, err := list.NewInMemoryStorage(data.AclPayloadId, []*consensusproto.RawRecordWithId{payload.AclWithId})
	if err != nil {
		return payload, nil, err
	}
	acl, err := list.BuildAclListWithIdentity(keys, mem, verifier)
	if err != nil {
		return payload, nil, err
	}
	for _, rec := range res.AclRecords {
		if err := ctx.Err(); err != nil {
			return payload, nil, err
		}
		if rec.GetId() == "" {
			return payload, nil, errors.New("empty ACL record")
		}
		if rec.Id == data.AclPayloadId && bytes.Equal(rec.AclPayload, data.AclPayload) {
			continue
		}
		if err := acl.AddRawRecord(&consensusproto.RawRecordWithId{Id: rec.Id, Payload: rec.AclPayload}); err != nil {
			return payload, nil, err
		}
	}
	if expected != "" && !acl.HasHead(expected) {
		return payload, nil, errMissingGrant
	}
	state := acl.AclState()
	if state.Permissions(keys.SignKey.GetPublic()).NoPermissions() {
		return payload, nil, list.ErrNoReadKey
	}
	if key, err := state.CurrentReadKey(); err != nil || key == nil {
		return payload, nil, list.ErrNoReadKey
	}
	err = mem.GetAfterOrder(ctx, 2, func(_ context.Context, rec list.StorageRecord) (bool, error) {
		records = append(records, rec)
		return true, nil
	})
	return payload, records, err
}

func extendGrantHistory(ctx context.Context, st spacestorage.SpaceStorage, root string, records []list.StorageRecord) (err error) {
	acl, err := st.AclStorage()
	if err != nil {
		return err
	}
	if acl.Id() != root {
		return spacestorage.ErrIncorrectSpaceHeader
	}
	tx, err := st.AnyStore().WriteTx(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if tx.Done() {
			return
		}
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			err = errors.Join(err, rollbackErr)
		}
	}()
	head, err := acl.Head(tx.Context())
	if err != nil {
		return err
	}
	if head != root {
		for len(records) > 0 && records[0].Id != head {
			records = records[1:]
		}
		if len(records) == 0 {
			return errors.New("remote ACL does not extend the local head")
		}
		records = records[1:]
	}
	if err = acl.AddAll(tx.Context(), records); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}
