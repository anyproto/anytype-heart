package service

import (
	"fmt"
	"time"

	"github.com/cheggaaa/mb/v3"

	"github.com/anyproto/anytype-heart/core/api/util"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub"
	"github.com/anyproto/anytype-heart/core/subscription/objectsubscription"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func (s *Service) InitializeAllCaches() error {
	s.subMu.Lock()
	defer s.subMu.Unlock()

	// Initialize the cross-space subscriptions for types, properties, tags, and
	// participants. A stopped service starts none, and one stopped meanwhile
	// starts no more: the cleanup removes what already started.
	for _, step := range []struct {
		kind      string
		subscribe func() error
	}{
		{"properties", s.subscribeToCrossSpaceProperties},
		{"types", s.subscribeToCrossSpaceTypes},
		{"tags", s.subscribeToCrossSpaceTags},
		{"participants", s.subscribeToCrossSpaceParticipants},
	} {
		if s.stopRequested.Load() {
			return nil
		}
		if err := step.subscribe(); err != nil {
			return fmt.Errorf("failed to subscribe to cross-space %s: %w", step.kind, err)
		}
	}
	return nil
}

// crossSpacePropertyFilters bounds v1's property cache — which IS v1's key
// namespace: it answers ResolveProperty, it backs GET /properties, and it is
// what a same-key create is checked against.
//
// isUninstalled — the UI-delete flag — used to be missing here while v2
// excludes it everywhere (§7.5-requirement-2). One slug then got opposite
// verdicts from the two versions: v2 had vacated it and would mint onto it,
// v1 still listed the corpse, still resolved it as an address and still
// refused a same-key create against it. The namespace a key lives in cannot
// depend on which version asks.
func crossSpacePropertyFilters() []database.FilterRequest {
	return []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeyResolvedLayout,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(int64(model.ObjectType_relation)),
		},
		{
			RelationKey: bundle.RelationKeyIsHidden,
			Condition:   model.BlockContentDataviewFilter_NotEqual,
			Value:       domain.Bool(true),
		},
		{
			RelationKey: bundle.RelationKeyIsUninstalled,
			Condition:   model.BlockContentDataviewFilter_NotEqual,
			Value:       domain.Bool(true),
		},
	}
}

// subscribeToCrossSpaceProperties subscribes to property changes across all active spaces
func (s *Service) subscribeToCrossSpaceProperties() error {
	if s.subscriptions.properties.queue != nil {
		return nil // Already subscribed
	}

	s.subscriptions.properties.queue = mb.New[*pb.EventMessage](0)

	resp, err := s.crossSpaceSubService.Subscribe(subscription.SubscribeRequest{
		SubId:   s.cacheSubId("properties"),
		Filters: crossSpacePropertyFilters(),
		Keys: []string{
			bundle.RelationKeyId.String(),
			bundle.RelationKeyRelationKey.String(),
			bundle.RelationKeyApiObjectKey.String(),
			bundle.RelationKeyName.String(),
			bundle.RelationKeyRelationFormat.String(),
			bundle.RelationKeySpaceId.String(),
		},
		NoDepSubscription: true,
		InternalQueue:     s.subscriptions.properties.queue,
	}, crossspacesub.NoOpPredicate())

	if err != nil {
		return fmt.Errorf("failed to subscribe to cross-space properties: %w", err)
	}

	s.subscriptions.properties.subId = resp.SubId

	for _, record := range resp.Records {
		spaceId := record.GetString(bundle.RelationKeySpaceId)
		if spaceId == "" {
			continue
		}
		_, _, prop := s.getPropertyFromStruct(record.ToProto())
		s.cache.cacheProperty(spaceId, prop)
	}

	s.subscriptions.properties.objSub = objectsubscription.NewFromQueue(s.subscriptions.properties.queue, s.createPropertySubscriptionParams(), resp.Records)
	if err := s.subscriptions.properties.objSub.(*objectsubscription.ObjectSubscription[*propertyWithSpace]).Run(); err != nil {
		return fmt.Errorf("failed to run property object subscription: %w", err)
	}

	return nil
}

// subscribeToCrossSpaceTypes subscribes to type changes across all active spaces
func (s *Service) subscribeToCrossSpaceTypes() error {
	if s.subscriptions.types.queue != nil {
		return nil // Already subscribed
	}

	s.subscriptions.types.queue = mb.New[*pb.EventMessage](0)

	filters := []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeyResolvedLayout,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(int64(model.ObjectType_objectType)),
		},
		{
			RelationKey: bundle.RelationKeyIsHidden,
			Condition:   model.BlockContentDataviewFilter_NotEqual,
			Value:       domain.Bool(true),
		},
	}

	resp, err := s.crossSpaceSubService.Subscribe(subscription.SubscribeRequest{
		SubId:   s.cacheSubId("types"),
		Filters: filters,
		Keys: []string{
			bundle.RelationKeyId.String(),
			bundle.RelationKeyUniqueKey.String(),
			bundle.RelationKeyApiObjectKey.String(),
			bundle.RelationKeyName.String(),
			bundle.RelationKeyPluralName.String(),
			bundle.RelationKeyIconEmoji.String(),
			bundle.RelationKeyIconName.String(),
			bundle.RelationKeyIconOption.String(),
			bundle.RelationKeyRecommendedLayout.String(),
			bundle.RelationKeyIsArchived.String(),
			bundle.RelationKeyRecommendedFeaturedRelations.String(),
			bundle.RelationKeyRecommendedRelations.String(),
			bundle.RelationKeySpaceId.String(),
		},
		NoDepSubscription: true,
		InternalQueue:     s.subscriptions.types.queue,
	}, crossspacesub.NoOpPredicate())

	if err != nil {
		return fmt.Errorf("failed to subscribe to cross-space types: %w", err)
	}

	s.subscriptions.types.subId = resp.SubId

	for _, record := range resp.Records {
		spaceId := record.GetString(bundle.RelationKeySpaceId)
		if spaceId == "" {
			continue
		}
		propertyMap := s.cache.getProperties(spaceId)
		_, _, t := s.getTypeFromStruct(record.ToProto(), propertyMap)
		s.cache.cacheType(spaceId, t)
	}

	s.subscriptions.types.objSub = objectsubscription.NewFromQueue(s.subscriptions.types.queue, s.createTypeSubscriptionParams(), resp.Records)
	if err := s.subscriptions.types.objSub.(*objectsubscription.ObjectSubscription[*typeWithSpace]).Run(); err != nil {
		return fmt.Errorf("failed to run type object subscription: %w", err)
	}

	return nil
}

// subscribeToCrossSpaceTags subscribes to tag changes across all active spaces
func (s *Service) subscribeToCrossSpaceTags() error {
	if s.subscriptions.tags.queue != nil {
		return nil
	}

	s.subscriptions.tags.queue = mb.New[*pb.EventMessage](0)

	filters := []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeyResolvedLayout,
			Condition:   model.BlockContentDataviewFilter_In,
			Value:       domain.Int64List(util.LayoutsToIntArgs(util.TagLayouts)),
		},
		{
			RelationKey: bundle.RelationKeyIsHidden,
			Condition:   model.BlockContentDataviewFilter_NotEqual,
			Value:       domain.Bool(true),
		},
	}

	resp, err := s.crossSpaceSubService.Subscribe(subscription.SubscribeRequest{
		SubId:   s.cacheSubId("tags"),
		Filters: filters,
		Keys: []string{
			bundle.RelationKeyId.String(),
			bundle.RelationKeyUniqueKey.String(),
			bundle.RelationKeyApiObjectKey.String(),
			bundle.RelationKeyName.String(),
			bundle.RelationKeyRelationOptionColor.String(),
			bundle.RelationKeySpaceId.String(),
		},
		NoDepSubscription: true,
		InternalQueue:     s.subscriptions.tags.queue,
	}, crossspacesub.NoOpPredicate())

	if err != nil {
		return fmt.Errorf("failed to subscribe to cross-space tags: %w", err)
	}

	s.subscriptions.tags.subId = resp.SubId

	for _, record := range resp.Records {
		spaceId := record.GetString(bundle.RelationKeySpaceId)
		if spaceId == "" {
			continue
		}
		tag := s.getTagFromStruct(record.ToProto())
		s.cache.cacheTag(spaceId, tag)
	}

	s.subscriptions.tags.objSub = objectsubscription.NewFromQueue(s.subscriptions.tags.queue, s.createTagSubscriptionParams(), resp.Records)
	if err := s.subscriptions.tags.objSub.(*objectsubscription.ObjectSubscription[*tagWithSpace]).Run(); err != nil {
		return fmt.Errorf("failed to run tag object subscription: %w", err)
	}

	return nil
}

// subscribeToCrossSpaceParticipants subscribes to active-participant changes
// across all spaces so chat creator enrichment can resolve identity -> name
// from a local cache instead of issuing an ObjectSearch per request.
func (s *Service) subscribeToCrossSpaceParticipants() error {
	if s.subscriptions.participants.queue != nil {
		return nil
	}

	s.subscriptions.participants.queue = mb.New[*pb.EventMessage](0)

	filters := []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeyResolvedLayout,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(int64(model.ObjectType_participant)),
		},
		{
			RelationKey: bundle.RelationKeyParticipantStatus,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(int64(model.ParticipantStatus_Active)),
		},
	}

	resp, err := s.crossSpaceSubService.Subscribe(subscription.SubscribeRequest{
		SubId:   s.cacheSubId("participants"),
		Filters: filters,
		Keys: []string{
			bundle.RelationKeyId.String(),
			bundle.RelationKeyIdentity.String(),
			bundle.RelationKeyName.String(),
			bundle.RelationKeyGlobalName.String(),
			bundle.RelationKeySpaceId.String(),
		},
		NoDepSubscription: true,
		InternalQueue:     s.subscriptions.participants.queue,
	}, crossspacesub.NoOpPredicate())

	if err != nil {
		return fmt.Errorf("failed to subscribe to cross-space participants: %w", err)
	}

	s.subscriptions.participants.subId = resp.SubId

	for _, record := range resp.Records {
		entry := participantEntryFromDetails(record)
		if entry == nil {
			continue
		}
		s.cache.cacheParticipant(record.GetString(bundle.RelationKeySpaceId), entry)
	}

	s.subscriptions.participants.objSub = objectsubscription.NewFromQueue(s.subscriptions.participants.queue, s.createParticipantSubscriptionParams(), resp.Records)
	if err := s.subscriptions.participants.objSub.(*objectsubscription.ObjectSubscription[*participantWithSpace]).Run(); err != nil {
		return fmt.Errorf("failed to run participant object subscription: %w", err)
	}

	return nil
}

type propertyWithSpace struct {
	details *domain.Details
	spaceId string
}

// createPropertySubscriptionParams creates the subscription parameters for properties
func (s *Service) createPropertySubscriptionParams() objectsubscription.SubscriptionParams[*propertyWithSpace] {
	return objectsubscription.SubscriptionParams[*propertyWithSpace]{
		SetDetails: func(details *domain.Details) (id string, entry *propertyWithSpace) {
			spaceId := details.GetString(bundle.RelationKeySpaceId)
			_, _, prop := s.getPropertyFromStruct(details.ToProto())
			s.cache.cacheProperty(spaceId, prop)
			return details.GetString(bundle.RelationKeyId), &propertyWithSpace{
				details: details,
				spaceId: spaceId,
			}
		},
		UpdateKeys: func(keyValues []objectsubscription.RelationKeyValue, curEntry *propertyWithSpace) *propertyWithSpace {
			for _, kv := range keyValues {
				curEntry.details.Set(domain.RelationKey(kv.Key), kv.Value)
			}
			_, _, prop := s.getPropertyFromStruct(curEntry.details.ToProto())
			s.cache.cacheProperty(curEntry.spaceId, prop)
			return curEntry
		},
		RemoveKeys: func(keys []string, curEntry *propertyWithSpace) *propertyWithSpace {
			for _, key := range keys {
				curEntry.details.Delete(domain.RelationKey(key))
			}
			_, _, prop := s.getPropertyFromStruct(curEntry.details.ToProto())
			s.cache.cacheProperty(curEntry.spaceId, prop)
			return curEntry
		},
		OnRemoved: func(id string, entry *propertyWithSpace) {
			_, _, prop := s.getPropertyFromStruct(entry.details.ToProto())
			s.cache.removeProperty(entry.spaceId, prop.Id, prop.RelationKey, prop.Key)
		},
	}
}

type typeWithSpace struct {
	details *domain.Details
	spaceId string
}

// createTypeSubscriptionParams creates the subscription parameters for types
func (s *Service) createTypeSubscriptionParams() objectsubscription.SubscriptionParams[*typeWithSpace] {
	return objectsubscription.SubscriptionParams[*typeWithSpace]{
		SetDetails: func(details *domain.Details) (id string, entry *typeWithSpace) {
			spaceId := details.GetString(bundle.RelationKeySpaceId)
			propertyMap := s.cache.getProperties(spaceId)
			_, _, t := s.getTypeFromStruct(details.ToProto(), propertyMap)
			s.cache.cacheType(spaceId, t)
			return details.GetString(bundle.RelationKeyId), &typeWithSpace{
				details: details,
				spaceId: spaceId,
			}
		},
		UpdateKeys: func(keyValues []objectsubscription.RelationKeyValue, curEntry *typeWithSpace) *typeWithSpace {
			for _, kv := range keyValues {
				curEntry.details.Set(domain.RelationKey(kv.Key), kv.Value)
			}
			propertyMap := s.cache.getProperties(curEntry.spaceId)
			_, _, t := s.getTypeFromStruct(curEntry.details.ToProto(), propertyMap)
			s.cache.cacheType(curEntry.spaceId, t)
			return curEntry
		},
		RemoveKeys: func(keys []string, curEntry *typeWithSpace) *typeWithSpace {
			for _, key := range keys {
				curEntry.details.Delete(domain.RelationKey(key))
			}
			propertyMap := s.cache.getProperties(curEntry.spaceId)
			_, _, t := s.getTypeFromStruct(curEntry.details.ToProto(), propertyMap)
			s.cache.cacheType(curEntry.spaceId, t)
			return curEntry
		},
		OnRemoved: func(id string, entry *typeWithSpace) {
			propertyMap := s.cache.getProperties(entry.spaceId)
			_, _, t := s.getTypeFromStruct(entry.details.ToProto(), propertyMap)
			s.cache.removeType(entry.spaceId, t.Id, t.UniqueKey, t.Key)
		},
	}
}

type tagWithSpace struct {
	details *domain.Details
	spaceId string
}

// createTagSubscriptionParams creates the subscription parameters for tags
func (s *Service) createTagSubscriptionParams() objectsubscription.SubscriptionParams[*tagWithSpace] {
	return objectsubscription.SubscriptionParams[*tagWithSpace]{
		SetDetails: func(details *domain.Details) (id string, entry *tagWithSpace) {
			spaceId := details.GetString(bundle.RelationKeySpaceId)
			tag := s.getTagFromStruct(details.ToProto())
			s.cache.cacheTag(spaceId, tag)
			return details.GetString(bundle.RelationKeyId), &tagWithSpace{
				details: details,
				spaceId: spaceId,
			}
		},
		UpdateKeys: func(keyValues []objectsubscription.RelationKeyValue, curEntry *tagWithSpace) *tagWithSpace {
			for _, kv := range keyValues {
				curEntry.details.Set(domain.RelationKey(kv.Key), kv.Value)
			}
			tag := s.getTagFromStruct(curEntry.details.ToProto())
			s.cache.cacheTag(curEntry.spaceId, tag)
			return curEntry
		},
		RemoveKeys: func(keys []string, curEntry *tagWithSpace) *tagWithSpace {
			for _, key := range keys {
				curEntry.details.Delete(domain.RelationKey(key))
			}
			tag := s.getTagFromStruct(curEntry.details.ToProto())
			s.cache.cacheTag(curEntry.spaceId, tag)
			return curEntry
		},
		OnRemoved: func(id string, entry *tagWithSpace) {
			tag := s.getTagFromStruct(entry.details.ToProto())
			s.cache.removeTag(entry.spaceId, tag.Id, tag.UniqueKey, tag.Key)
		},
	}
}

type participantWithSpace struct {
	details *domain.Details
	spaceId string
}

// participantEntryFromDetails extracts the participant fields used for chat
// creator enrichment. Returns nil if there is no usable identity.
func participantEntryFromDetails(details *domain.Details) *participantEntry {
	identity := details.GetString(bundle.RelationKeyIdentity)
	if identity == "" {
		return nil
	}
	name := details.GetString(bundle.RelationKeyName)
	if name == "" {
		name = details.GetString(bundle.RelationKeyGlobalName)
	}
	return &participantEntry{
		Id:       details.GetString(bundle.RelationKeyId),
		Identity: identity,
		Name:     name,
	}
}

// createParticipantSubscriptionParams creates the subscription parameters for participants
func (s *Service) createParticipantSubscriptionParams() objectsubscription.SubscriptionParams[*participantWithSpace] {
	return objectsubscription.SubscriptionParams[*participantWithSpace]{
		SetDetails: func(details *domain.Details) (id string, entry *participantWithSpace) {
			spaceId := details.GetString(bundle.RelationKeySpaceId)
			if p := participantEntryFromDetails(details); p != nil {
				s.cache.cacheParticipant(spaceId, p)
			}
			return details.GetString(bundle.RelationKeyId), &participantWithSpace{
				details: details,
				spaceId: spaceId,
			}
		},
		UpdateKeys: func(keyValues []objectsubscription.RelationKeyValue, curEntry *participantWithSpace) *participantWithSpace {
			for _, kv := range keyValues {
				curEntry.details.Set(domain.RelationKey(kv.Key), kv.Value)
			}
			if p := participantEntryFromDetails(curEntry.details); p != nil {
				s.cache.cacheParticipant(curEntry.spaceId, p)
			}
			return curEntry
		},
		RemoveKeys: func(keys []string, curEntry *participantWithSpace) *participantWithSpace {
			for _, key := range keys {
				curEntry.details.Delete(domain.RelationKey(key))
			}
			if p := participantEntryFromDetails(curEntry.details); p != nil {
				s.cache.cacheParticipant(curEntry.spaceId, p)
			}
			return curEntry
		},
		OnRemoved: func(id string, entry *participantWithSpace) {
			identity := entry.details.GetString(bundle.RelationKeyIdentity)
			if identity != "" {
				s.cache.removeParticipant(entry.spaceId, identity)
			}
		},
	}
}

// cacheSubId is the id of one cache's cross-space subscription: unique to
// this service (see subIdSuffix).
func (s *Service) cacheSubId(kind string) string {
	return "api." + kind + ".crossspace." + s.subIdSuffix
}

// Stop removes the caches' cross-space subscriptions, and every cache
// initialization after it does nothing. It waits for the cleanup at most
// stopWait: an initialization in flight (or a slow unsubscribe) can hold it,
// and past that wait the cleanup finishes in the background. The caches
// themselves are left as they are, stale from now on: a request still
// running on a stopped server keeps reading and writing them (a property
// rename checks its new key against them), and they go away with the
// service. Calling Stop again does nothing.
func (s *Service) Stop() {
	s.stopOnce.Do(func() {
		s.stopRequested.Store(true)
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.subMu.Lock()
			defer s.subMu.Unlock()
			s.stopLocked()
		}()
		select {
		case <-done:
		case <-time.After(stopWait):
			log.Warn("api cache cleanup is still running; it finishes in the background")
		}
	})
}

// stopLocked does the cleanup of Stop. The caller holds subMu.
func (s *Service) stopLocked() {
	if s.componentCtxCancel != nil {
		s.componentCtxCancel()
	}

	// The producers are removed first: closing a queue a subscription still
	// feeds only makes it log a write error per message.
	for _, sub := range []struct {
		kind    string
		tracker *subscriptionTracker
	}{
		{"properties", s.subscriptions.properties},
		{"types", s.subscriptions.types},
		{"tags", s.subscriptions.tags},
		{"participants", s.subscriptions.participants},
	} {
		if sub.tracker.subId == "" {
			continue
		}
		if err := s.crossSpaceSubService.Unsubscribe(sub.tracker.subId); err != nil {
			log.Errorf("Failed to unsubscribe from cross-space %s: %v", sub.kind, err)
		}
	}

	s.subscriptions.close()
}
