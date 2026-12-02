package block

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/anyproto/any-sync/util/crypto"
	"github.com/globalsign/mgo/bson"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/block/cache"
	"github.com/anyproto/anytype-heart/core/block/detailservice"
	"github.com/anyproto/anytype-heart/core/block/editor/basic"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/object/objectcreator"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/metrics"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

func (s *Service) ObjectDuplicate(ctx context.Context, id string) (objectID string, err error) {
	var (
		st             *state.State
		objectTypeKeys []domain.TypeKey
	)
	if err = cache.Do(s, id, func(b smartblock.SmartBlock) error {
		objectTypeKeys = b.ObjectTypeKeys()
		if err = b.Restrictions().Object.Check(model.Restrictions_Duplicate); err != nil {
			return err
		}
		st = b.NewState().Copy()
		st.SetLocalDetails(nil)
		st.RemoveDetail(bundle.RelationKeyDiscussionId)
		st.SetDetail(bundle.RelationKeySourceObject, domain.String(id))
		return nil
	}); err != nil {
		return
	}

	spaceID, err := s.resolver.ResolveSpaceID(id)
	if err != nil {
		return "", fmt.Errorf("resolve spaceID: %w", err)
	}
	objectID, _, err = s.objectCreator.CreateSmartBlockFromState(ctx, spaceID, objectTypeKeys, st)
	if err != nil {
		return
	}
	return
}

func (s *Service) CreateOneToOneFromInbox(ctx context.Context, identityProfileWithKey *model.IdentityProfileWithKey, inviteSentStatus spaceinfo.OneToOneInboxSentStatus) (spaceID string, startingPageId string, err error) {
	key, err := crypto.UnmarshallAESKeyProto(identityProfileWithKey.RequestMetadata)
	if err != nil {
		return "", "", fmt.Errorf("unmarshal RequestMetadata: %w", err)
	}

	// TODO: send encrypted rawProfile in inbox, with key?
	err = s.identityService.AddIdentityProfile(identityProfileWithKey.IdentityProfile, key)
	if err != nil {
		return "", "", fmt.Errorf("addIdentityProfile: %w", err)
	}

	requestMetadataKeyStr := base64.StdEncoding.EncodeToString(identityProfileWithKey.RequestMetadata)
	spaceDescription := &spaceinfo.SpaceDescription{
		Name:                       identityProfileWithKey.IdentityProfile.Name,
		IconImage:                  identityProfileWithKey.IdentityProfile.IconCid,
		SpaceUxType:                model.SpaceUxType_OneToOne,
		SpaceType:                  model.SpaceType_SpaceTypeOneToOne, // TODO: GO-7102 remove when this field is marked outdated
		OneToOneIdentity:           identityProfileWithKey.IdentityProfile.Identity,
		OneToOneRequestMetadataKey: requestMetadataKeyStr,
		OneToOneInboxSentStatus:    inviteSentStatus,
	}

	newSpace, err := s.spaceService.CreateOneToOne(ctx, spaceDescription, identityProfileWithKey)
	if err != nil {
		return "", "", fmt.Errorf("createOneToOneFromInbox: %w", err)
	}
	err = s.spaceService.TechSpace().SpaceViewSetData(ctx, newSpace.Id(),
		domain.NewDetails().
			SetString(bundle.RelationKeyName, identityProfileWithKey.IdentityProfile.Name).
			SetString(bundle.RelationKeyIconImage, identityProfileWithKey.IdentityProfile.IconCid).
			SetInt64(bundle.RelationKeyOneToOneInboxSentStatus, int64(inviteSentStatus)))
	if err != nil {
		return "", "", fmt.Errorf("onetoone, SpaceViewSetData: %w", err)
	}

	workspaceId := newSpace.DerivedIDs().Workspace
	chatUk, err := domain.NewUniqueKey(coresb.SmartBlockTypeChatDerivedObject, workspaceId)
	if err != nil {
		return
	}

	chatId, err := newSpace.DeriveObjectID(s.componentCtx, chatUk)
	if err != nil {
		return "", "", fmt.Errorf("onetoone, failed to derive chatId for space %s: %w", newSpace.Id(), err)
	}

	details := []domain.Detail{
		{Key: bundle.RelationKeySpaceUxType, Value: domain.Float64(float64(model.SpaceUxType_OneToOne))}, // TODO: remove
		{Key: bundle.RelationKeyName, Value: domain.String(identityProfileWithKey.IdentityProfile.Name)},
		{Key: bundle.RelationKeyIconImage, Value: domain.String(identityProfileWithKey.IdentityProfile.IconCid)},
		{Key: bundle.RelationKeyIconOption, Value: domain.Float64(float64(5))},
		{Key: bundle.RelationKeyOneToOneRequestMetadataKey, Value: domain.String(requestMetadataKeyStr)},
		{Key: bundle.RelationKeyOneToOneInboxSentStatus, Value: domain.Int64(int64(inviteSentStatus))},
		{Key: bundle.RelationKeyHomepage, Value: domain.String(chatId)},
	}

	err = cache.Do(s, workspaceId, func(b basic.DetailsSettable) error {
		return b.SetDetails(nil, details, true)
	})

	if err != nil {
		return "", "", fmt.Errorf("set details for space %s: %w", newSpace.Id(), err)
	}

	return newSpace.Id(), chatId, nil
}

func (s *Service) CreateOneToOneFromLink(ctx context.Context, spaceDescription spaceinfo.SpaceDescription) (spaceId string, startingPageId string, err error) {
	if spaceDescription.OneToOneIdentity == "" {
		return "", "", fmt.Errorf("createWorkspace: failed to decode onetoone from Identity+RequestMetadata: identity is empty")
	}
	requestMetadataKeyBytes, err := base64.StdEncoding.DecodeString(spaceDescription.OneToOneRequestMetadataKey)
	if err != nil {
		return "", "", fmt.Errorf("createWorkspace: failed to decode onetoone RequestMetadata: %w", err)
	}

	identityProfileWithKey := model.IdentityProfileWithKey{
		IdentityProfile: &model.IdentityProfile{
			Identity: spaceDescription.OneToOneIdentity,
		},
		RequestMetadata: requestMetadataKeyBytes,
	}

	spaceId, startingPageId, err = s.CreateOneToOneFromInbox(ctx, &identityProfileWithKey, spaceinfo.OneToOneInboxSentStatusToSend)
	if err != nil {
		return "", "", fmt.Errorf("createWorkspace: failed to CreateOneToOneFromInbox: %w", err)
	}

	err = s.inboxSender.ResendFailedOneToOneInvites(ctx)
	if err != nil {
		log.Error("failed to reschedule onetoone inbox resend", zap.Error(err))
	}

	return spaceId, startingPageId, nil

}

// createGrace is how long a space create goes on after its caller stops
// waiting. A new space's first load is local and normally takes well under
// a second; the bound is for a load that keeps retrying, which would
// otherwise hold the create, and an API caller's admission slot, for good.
var createGrace = time.Minute

// outliveCaller returns the context a space create runs under: the caller's
// values but not its cancellation, because a create cut short by a caller
// that hung up (an API client past its deadline, a reset gRPC stream) is
// left half made: its workspace details, its use case or its chat missing.
// It ends when this service closes, or createGrace after the caller leaves.
// While the caller waits nothing changes for it.
func (s *Service) outliveCaller(caller context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(caller))
	stopOnClose := context.AfterFunc(s.componentCtx, cancel)
	released := make(chan struct{})
	stopOnLeave := context.AfterFunc(caller, func() {
		grace := time.NewTimer(createGrace)
		defer grace.Stop()
		select {
		case <-grace.C:
			cancel()
		case <-released:
		}
	})
	return ctx, func() {
		close(released)
		stopOnLeave()
		stopOnClose()
		cancel()
	}
}

func (s *Service) CreateWorkspace(ctx context.Context, req *pb.RpcWorkspaceCreateRequest) (spaceID string, startingPageId string, err error) {
	spaceDetails := domain.NewDetailsFromProto(req.Details)

	// TODO: GO-7102 remove this hack when clients transfer from UXType to SpaceType
	deriveSpaceTypeIfNeeded(spaceDetails)

	spaceDescription := spaceinfo.NewSpaceDescriptionFromDetails(spaceDetails)

	if err = validateSpaceDescription(spaceDescription); err != nil {
		return "", "", err
	}
	if err = ctx.Err(); err != nil {
		// the caller left before anything was made: make nothing, or a retry
		// of its own would make a second space
		return "", "", err
	}
	ctx, release := s.outliveCaller(ctx)
	defer release()

	// when RequestMetadataKey is passed it means we create from a deeplink / QR code
	if spaceDescription.OneToOneRequestMetadataKey != "" {
		return s.CreateOneToOneFromLink(ctx, spaceDescription)
	}

	newSpace, err := s.spaceService.Create(ctx, &spaceDescription)
	if err != nil {
		return "", "", fmt.Errorf("error creating space: %w", err)
	}
	predefinedObjectIDs := newSpace.DerivedIDs()

	err = cache.Do(s, predefinedObjectIDs.Workspace, func(b basic.DetailsSettable) error {
		details := make([]domain.Detail, 0, spaceDetails.Len()+1)
		for k, v := range spaceDetails.Iterate() {
			details = append(details, domain.Detail{Key: k, Value: v})
		}
		details = append(details, domain.Detail{
			Key:   bundle.RelationKeyAnalyticsSpaceId,
			Value: domain.String(metrics.GenerateAnalyticsId()),
		})
		// TODO: GO-7102 remove this code when backward compatibility will be unnecessary
		if !spaceDetails.Has(bundle.RelationKeySpaceUxType) {
			spaceUxType := model.SpaceUxType_Data
			if spaceDescription.SpaceType == model.SpaceType_SpaceTypeOneToOne {
				spaceUxType = model.SpaceUxType_OneToOne
			}
			details = append(details, domain.Detail{
				Key:   bundle.RelationKeySpaceUxType,
				Value: domain.Int64(spaceUxType),
			})
		}
		// nil for the apps; for a local-API request, attribution only —
		// the events broadcast either way
		return b.SetDetails(session.AttributionOnly(ctx), details, true)
	})
	if err != nil {
		return "", "", fmt.Errorf("set details for space %s: %w", newSpace.Id(), err)
	}
	if spaceDescription.SpaceType != model.SpaceType_SpaceTypeOneToOne {
		startingPageId, _, err = s.builtinObjectService.CreateObjectsForUseCase(nil, newSpace.Id(), req.UseCase)
		if err != nil {
			return "", "", fmt.Errorf("import use-case: %w", err)
		}
		return newSpace.Id(), startingPageId, err
	}

	workspaceId := newSpace.DerivedIDs().Workspace
	chatUk, err := domain.NewUniqueKey(coresb.SmartBlockTypeChatDerivedObject, workspaceId)
	if err != nil {
		return "", "", err
	}

	chatId, err := newSpace.DeriveObjectID(context.Background(), chatUk)
	if err != nil {
		return "", "", err
	}
	startingPageId = chatId

	// TODO: make it async in space init
	chatInitErr := s.SpaceInitChat(ctx, newSpace.Id(), true)
	if chatInitErr != nil {
		log.With("error", chatInitErr).Warn("failed to init space level chat")
	}

	return newSpace.Id(), startingPageId, err
}

func deriveSpaceTypeIfNeeded(details *domain.Details) {
	spaceType := model.SpaceType(details.GetInt64(bundle.RelationKeySpaceType)) // nolint:gosec
	if spaceType == model.SpaceType_SpaceTypeUnknown {
		uxType := model.SpaceUxType(details.GetInt64(bundle.RelationKeySpaceUxType)) // nolint:gosec
		switch uxType {
		case model.SpaceUxType_OneToOne:
			spaceType = model.SpaceType_SpaceTypeOneToOne
		default:
			spaceType = model.SpaceType_SpaceTypeRegular
		}
		details.SetInt64(bundle.RelationKeySpaceType, int64(spaceType))
	}
}

func validateSpaceDescription(desc spaceinfo.SpaceDescription) error {
	switch desc.SpaceType {
	case model.SpaceType_SpaceTypeRegular:
		return nil
	case model.SpaceType_SpaceTypeOneToOne:
		if desc.Homepage != "" && desc.Homepage != domain.HomepageChat {
			return detailservice.ErrHomepageChangeRestricted
		}
		return nil
	case model.SpaceType_SpaceTypeTech:
		return errors.New("creation of technical space via command is restricted")
	case model.SpaceType_SpaceTypeChat:
		return errors.New("creation of chat space via command is restricted")
	default:
		return errors.New("unknown space type")
	}
}

// CreateLinkToTheNewObject creates an object and stores the link to it in the context block
func (s *Service) CreateLinkToTheNewObject(
	ctx context.Context,
	sctx session.Context,
	req *pb.RpcBlockLinkCreateWithObjectRequest,
) (linkID string, objectId string, objectDetails *domain.Details, err error) {
	if req.ContextId == req.TemplateId && req.ContextId != "" {
		err = fmt.Errorf("unable to create link to template from this template")
		return
	}

	objectTypeKey, err := domain.GetTypeKeyFromRawUniqueKey(req.ObjectTypeUniqueKey)
	if err != nil {
		return "", "", nil, fmt.Errorf("get type key from raw unique key: %w", err)
	}

	createReq := objectcreator.CreateObjectRequest{
		Details:       domain.NewDetailsFromProto(req.Details),
		InternalFlags: req.InternalFlags,
		ObjectTypeKey: objectTypeKey,
		TemplateId:    req.TemplateId,
	}

	// When ContextId is set, validate req.Block up front and pre-generate the link block id.
	// Validating before CreateObject prevents leaving an orphan object in the space if the
	// block is malformed. Pre-generating the id lets us bake createdInContext /
	// createdInContextRef into the new object's initial state, avoiding a second Apply on
	// the new object that would clobber the parent's link-block events held on sctx.
	// When ContextId is empty, the RPC's link-block half is skipped (legacy "just create
	// the object" mode); req.Block is intentionally ignored in that path.
	if req.ContextId != "" {
		if req.Block != nil && req.Block.GetLink() == nil {
			return "", "", nil, errors.New("block content is not a link")
		}
		linkID = bson.NewObjectId().Hex()
		createReq.Details.SetString(bundle.RelationKeyCreatedInContext, req.ContextId)
		createReq.Details.SetString(bundle.RelationKeyCreatedInContextRef, linkID)
	}

	objectId, objectDetails, err = s.objectCreator.CreateObject(ctx, req.SpaceId, createReq)
	if err != nil {
		return
	}
	if req.ContextId == "" {
		return
	}

	if req.Block == nil {
		req.Block = &model.Block{
			Content: &model.BlockContentOfLink{
				Link: &model.BlockContentLink{
					TargetBlockId: objectId,
					Style:         model.BlockContentLink_Page,
				},
			},
			Fields: req.Fields,
		}
	} else {
		req.Block.GetLink().TargetBlockId = objectId
	}
	req.Block.Id = linkID

	err = cache.DoStateCtx(s, sctx, req.ContextId, func(st *state.State, sb basic.Creatable) error {
		if _, err := sb.CreateBlock(st, pb.RpcBlockCreateRequest{
			TargetId: req.TargetId,
			Block:    req.Block,
			Position: req.Position,
		}); err != nil {
			return fmt.Errorf("link create error: %w", err)
		}
		return nil
	})
	return
}

func (s *Service) ObjectToSet(id string, source []string) error {
	return cache.DoState(s, id, func(st *state.State, b basic.CommonOperations) error {
		st.SetDetail(bundle.RelationKeySetOf, domain.StringList(source))
		return b.SetObjectTypesInState(st, []domain.TypeKey{bundle.TypeKeySet}, true)
	})
}
