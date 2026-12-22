package helper

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/anyproto/any-sync/app/ocache"

	"github.com/anyproto/anytype-heart/core/block/editor/components"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// statusWriteAttempts bounds how often a write that loads nothing follows an object
// that enters and leaves the cache between its two looks.
const statusWriteAttempts = 3

var (
	// errNoStatusWrite ends the upsert of a record that is not to be written: an upsert
	// whose modifier changes nothing still inserts a bare record of an absent id
	errNoStatusWrite = errors.New("no sync status to write")
	// errNotApplied tells that a loaded object did not take the status it was given
	errNotApplied = errors.New("the object did not take the sync status")
	// errThroughObject sends the status of an object that takes it only through the
	// object itself there
	errThroughObject = errors.New("sync status goes through the object")
)

// StatusSpace is what the writer of a sync status needs of a space.
type StatusSpace interface {
	DoLockedIfNotExists(objectID string, proc func() error) error
	DoIfLoaded(ctx context.Context, objectID string, apply func(sb smartblock.SmartBlock) error) (found bool, err error)
	DoCtx(ctx context.Context, objectID string, apply func(sb smartblock.SmartBlock) error) error
}

// StatusIndex is what the writer of a sync status needs of the index of a space.
type StatusIndex interface {
	ModifyObjectDetails(id string, proc func(details *domain.Details) (*domain.Details, bool, error), upsert bool) error
	ModifyObjectDetailsCtx(ctx context.Context, id string, proc func(details *domain.Details) (*domain.Details, bool, error), upsert bool) error
	GetDetails(id string) (*domain.Details, error)
}

// StoredStatus is the sync status an object has where the writer holds it.
type StoredStatus struct {
	Status    domain.ObjectSyncStatus
	SyncError domain.SyncError
	Has       bool
}

// StoredStatusOf reads the sync status of the details.
func StoredStatusOf(details *domain.Details) StoredStatus {
	if !details.Has(bundle.RelationKeySyncStatus) {
		return StoredStatus{}
	}
	//nolint:gosec
	return StoredStatus{
		Status:    domain.ObjectSyncStatus(details.GetInt64(bundle.RelationKeySyncStatus)),
		SyncError: domain.SyncError(details.GetInt64(bundle.RelationKeySyncError)),
		Has:       true,
	}
}

// Withheld reports whether the status says that a write grant is required.
func (s StoredStatus) Withheld() bool {
	return s.Has && s.Status == domain.ObjectSyncStatusError && s.SyncError == domain.SyncErrorGrantRequired
}

func isGrantRequired(status domain.ObjectSyncStatus, syncError domain.SyncError) bool {
	return status == domain.ObjectSyncStatusError && syncError == domain.SyncErrorGrantRequired
}

// StatusView is the object as the writer holds it: the stored record of an object that
// is not loaded, the object itself otherwise.
type StatusView struct {
	Stored StoredStatus
	// LocalDetails and Details are the same details for a record
	LocalDetails *domain.Details
	Details      *domain.Details
}

type StatusAction int

const (
	// StatusSkip: nothing is written. The zero value.
	StatusSkip StatusAction = iota
	// StatusWrite: the object gets Status and SyncError
	StatusWrite
	// StatusVerify: the object has Status and SyncError already, as far as the caller
	// knows; for a loaded object the stored record is made to say the same
	StatusVerify
)

// StatusDecision is what a caller wants for the object the writer holds.
type StatusDecision struct {
	Action    StatusAction
	Status    domain.ObjectSyncStatus
	SyncError domain.SyncError
	// Tell asks to tell a loaded object that handles status updates of the status,
	// before it is written
	Tell bool
}

// StatusWriter writes the sync status of objects of one space, loaded or not. It is the
// one place that knows how: the stored record is written under the lock of the object
// cache while the object is not loaded, and through the object while it is.
//
// For the worker of the details updater it reaches the object exactly as that worker
// always did: an object the cache holds, or a chat or a discussion, is taken with DoCtx,
// which loads it if need be. For the backfill of the indexer (RecordOnly) it loads
// nothing: an object that is not in the cache gets its record written.
//
// It owns the rules both of its callers need:
//   - a layout whose status is not maintained is not written, and a status that says a
//     write grant is required is taken off such an object, so that it can always be undone;
//   - a deleted object never gets that status;
//   - a record that is not written is not created;
//   - what a loaded object shows of that status is also in its stored record.
//
// A status that has nothing to do with a write grant is written as before the writer.
type StatusWriter struct {
	Space StatusSpace
	// Index gives the index of the space; it is asked only when a record is read or
	// written. An ordinary status that goes through a loaded object opens no index; a
	// grant status does, to check the record of the object.
	Index func() StatusIndex
	// Decide is called where the object is held: under the lock of the object cache for
	// a record, under the lock of the object otherwise. It may be called more than once.
	Decide func(view StatusView) StatusDecision
	// FileStatus, if set, gives the status that is written for the status that was
	// decided: for a file object, the status of its upload. It is called where develop
	// called it: after the layout is found suitable, with the details of that moment.
	FileStatus func(status domain.ObjectSyncStatus, syncError domain.SyncError, view StatusView) (domain.ObjectSyncStatus, domain.SyncError)
	// RecordOnly asks to load nothing at all: an object that is not in the cache gets
	// its status in its record, a chat or a discussion included, as the backfill of the
	// indexer writes it
	RecordOnly bool
	// Until, if set, is the life of the caller: once it has ended nothing is written
	// any more, also not to an object the writer was waiting for: the writes of records
	// run under it, and a loaded object is not touched. Without it a write that has
	// begun is finished, as the worker of the details updater always did.
	Until context.Context
}

// ended reports whether the life of the caller is over.
func (w StatusWriter) ended() error {
	if w.Until == nil {
		return nil
	}
	return w.Until.Err()
}

// modify writes the record of the object with the modifier.
func (w StatusWriter) modify(objectId string, upsert bool, proc func(details *domain.Details) (*domain.Details, bool, error)) error {
	if w.Until == nil {
		return w.Index().ModifyObjectDetails(objectId, proc, upsert)
	}
	return w.Index().ModifyObjectDetailsCtx(w.Until, objectId, proc, upsert)
}

// Write gives the object the status Decide asks for; ctx bounds the wait for the object.
func (w StatusWriter) Write(ctx context.Context, objectId string) error {
	if w.RecordOnly {
		return w.writeWithoutLoad(ctx, objectId)
	}
	err := w.writeRecord(objectId)
	if errors.Is(err, ocache.ErrExists) || errors.Is(err, errThroughObject) {
		// as ever: the cache gives the object, and loads it if need be
		return w.Space.DoCtx(ctx, objectId, w.writeLoaded)
	}
	return err
}

// writeRecord writes the record of an object the cache does not hold. It returns
// ocache.ErrExists for one the cache holds.
func (w StatusWriter) writeRecord(objectId string) error {
	err := w.Space.DoLockedIfNotExists(objectId, func() error {
		return w.modify(objectId, true, w.modifyRecord)
	})
	if errors.Is(err, errNoStatusWrite) {
		return nil
	}
	return err
}

// writeWithoutLoad writes the record of an object the cache does not hold, and writes
// through an object it holds. An object that leaves the cache between the two looks, or
// whose load fails, is not loaded: its record is next.
func (w StatusWriter) writeWithoutLoad(ctx context.Context, objectId string) error {
	for attempt := 0; ; attempt++ {
		err := w.writeRecord(objectId)
		if !errors.Is(err, ocache.ErrExists) {
			return err
		}
		if attempt == statusWriteAttempts {
			return fmt.Errorf("sync status of %s: the object keeps entering and leaving the cache", objectId)
		}
		found, err := w.Space.DoIfLoaded(ctx, objectId, w.writeLoaded)
		if found {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}
}

// modifyRecord is the modifier of the stored record of an object that is not loaded.
func (w StatusWriter) modifyRecord(details *domain.Details) (changed *domain.Details, modified bool, err error) {
	if details == nil {
		details = domain.NewDetails()
	}
	if !w.RecordOnly && throughObject(details) {
		return nil, false, errThroughObject
	}
	stored := StoredStatusOf(details)
	if !IsLayoutSuitableForSyncRelations(details) {
		if hasGrantError(details) {
			return clearSyncDetails(details), true, nil
		}
		return nil, false, errNoStatusWrite
	}
	view := StatusView{Stored: stored, LocalDetails: details, Details: details}
	decision := w.Decide(view)
	if decision.Action != StatusWrite {
		return nil, false, errNoStatusWrite
	}
	status, syncError := w.fileStatus(decision, view)
	if details.GetBool(bundle.RelationKeyIsDeleted) && isGrantRequired(status, syncError) {
		// nothing would ever take it off a deleted object again
		return nil, false, errNoStatusWrite
	}
	details.SetInt64(bundle.RelationKeySyncStatus, int64(status))
	details.SetInt64(bundle.RelationKeySyncError, int64(syncError))
	details.SetInt64(bundle.RelationKeySyncDate, time.Now().Unix())
	return details, true, nil
}

func (w StatusWriter) fileStatus(decision StatusDecision, view StatusView) (domain.ObjectSyncStatus, domain.SyncError) {
	if w.FileStatus == nil {
		return decision.Status, decision.SyncError
	}
	return w.FileStatus(decision.Status, decision.SyncError, view)
}

// writeLoaded writes the status through a loaded object; its lock is held. For an
// ordinary status it does what develop's worker did, in that order, and nothing more:
// in particular the layout and the details of a file are read after the new state is
// taken, which can change them.
func (w StatusWriter) writeLoaded(sb smartblock.SmartBlock) error {
	if err := w.ended(); err != nil {
		return err
	}
	local := sb.LocalDetails()
	stored := StoredStatusOf(local)
	// read now: the details are shared with the states taken below
	hadGrant := hasGrantError(local)
	decision := w.Decide(StatusView{Stored: stored, LocalDetails: local, Details: sb.Details()})
	if decision.Action == StatusSkip {
		return nil
	}
	write := decision.Action == StatusWrite
	if write && decision.Tell {
		if handler, ok := sb.(components.SyncStatusHandler); ok {
			handler.HandleSyncStatusUpdate(sb.Tree().Heads(), decision.Status, decision.SyncError)
		}
	}
	if !slices.Contains(SyncRelationsSmartblockTypes(), sb.Type()) {
		if hadGrant {
			return w.applyGrantCleared(sb, sb.NewState())
		}
		if !write || !stored.Has {
			return nil
		}
		// do cleanup because of previous sync relations indexation problem
		st := sb.NewState()
		if err := w.ended(); err != nil {
			return err
		}
		clearSyncDetails(st.LocalDetails())
		return sb.Apply(st, smartblock.KeepInternalFlags)
	}
	var st *state.State
	if write {
		// a new state also takes in what the object has buffered: what is read from
		// here on is the object after that
		st = sb.NewState()
		local = sb.LocalDetails()
	}
	if !IsLayoutSuitableForSyncRelations(local) {
		if hadGrant || hasGrantError(local) {
			if st == nil {
				st = sb.NewState()
			}
			return w.applyGrantCleared(sb, st)
		}
		return nil
	}
	status, syncError := decision.Status, decision.SyncError
	if write {
		status, syncError = w.fileStatus(decision, StatusView{Stored: StoredStatusOf(local), LocalDetails: local, Details: sb.Details()})
	}
	wantsGrant := isGrantRequired(status, syncError)
	if wantsGrant && (sb.IsDeleted() || local.GetBool(bundle.RelationKeyIsDeleted)) {
		// deleted, and maybe not gone from the cache yet
		return nil
	}
	if write {
		// taking the new state can have waited for the indexer
		if err := w.ended(); err != nil {
			return err
		}
		st.SetDetailAndBundledRelation(bundle.RelationKeySyncStatus, domain.Int64(status))
		st.SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(syncError))
		st.SetDetailAndBundledRelation(bundle.RelationKeySyncDate, domain.Int64(time.Now().Unix()))
		if err := sb.Apply(st, smartblock.KeepInternalFlags /* do not erase flags */); err != nil {
			return err
		}
	}
	if !hadGrant && !wantsGrant {
		// an ordinary status: the sync status service writes it again as on develop
		return nil
	}
	// An Apply can return without an error and without having applied. Then the object
	// does not show what was asked for, and what it shows is no status to store.
	if shown := StoredStatusOf(sb.LocalDetails()); !shown.Has || shown.Status != status || shown.SyncError != syncError {
		return fmt.Errorf("sync status of %s: %w", sb.Id(), errNotApplied)
	}
	return w.verifyRecord(sb)
}

// applyGrantCleared takes the sync relations off a loaded object that carries the grant
// status, as a change its Apply sees, and off its record.
func (w StatusWriter) applyGrantCleared(sb smartblock.SmartBlock, st *state.State) error {
	if err := w.ended(); err != nil {
		return err
	}
	st.RemoveLocalDetail(bundle.RelationKeySyncDate, bundle.RelationKeySyncStatus, bundle.RelationKeySyncError)
	if err := sb.Apply(st, smartblock.KeepInternalFlags); err != nil {
		return err
	}
	if after := sb.LocalDetails(); after.Has(bundle.RelationKeySyncStatus) || after.Has(bundle.RelationKeySyncError) {
		return fmt.Errorf("sync status of %s: %w", sb.Id(), errNotApplied)
	}
	return w.verifyRecord(sb)
}

// verifyRecord makes the stored record of a loaded object say the sync status the
// object shows, with the object's date. It is called for a status that says a write
// grant is required, set or taken off, once the object shows what was asked for: the
// index write under an Apply can fail, which is only logged, and nothing writes such a
// status again. Without this the record of an object that shows the status would keep
// Synced, and the other way round, for as long as the object stays loaded. The lock of
// the object is held.
func (w StatusWriter) verifyRecord(sb smartblock.SmartBlock) error {
	if err := w.ended(); err != nil {
		return err
	}
	local := sb.LocalDetails()
	want := StoredStatusOf(local)
	record, err := w.Index().GetDetails(sb.Id())
	if err != nil {
		return fmt.Errorf("read the stored sync status: %w", err)
	}
	// the error on its own too: a record can carry it without a status
	if StoredStatusOf(record) == want && hasGrantError(record) == hasGrantError(local) {
		return nil
	}
	date, hasDate := local.TryInt64(bundle.RelationKeySyncDate)
	err = w.modify(sb.Id(), false, func(details *domain.Details) (*domain.Details, bool, error) {
		if !want.Has {
			return clearSyncDetails(details), true, nil
		}
		if details.GetBool(bundle.RelationKeyIsDeleted) && want.Withheld() {
			// deleted since the object was loaded
			return details, false, nil
		}
		details.SetInt64(bundle.RelationKeySyncStatus, int64(want.Status))
		details.SetInt64(bundle.RelationKeySyncError, int64(want.SyncError))
		if hasDate {
			details.SetInt64(bundle.RelationKeySyncDate, date)
		} else if !details.Has(bundle.RelationKeySyncDate) {
			details.SetInt64(bundle.RelationKeySyncDate, time.Now().Unix())
		}
		return details, true, nil
	})
	if err != nil {
		return fmt.Errorf("write the stored sync status: %w", err)
	}
	return nil
}

// hasGrantError reports whether the details carry the error that says a write grant is
// required, with or without a status next to it.
func hasGrantError(details *domain.Details) bool {
	return details.GetInt64(bundle.RelationKeySyncError) == int64(domain.SyncErrorGrantRequired)
}

// throughObject reports whether the status of the object is written only through the
// object itself.
func throughObject(details *domain.Details) bool {
	layout := details.GetInt64(bundle.RelationKeyResolvedLayout)
	return layout == int64(model.ObjectType_chatDerived) || layout == int64(model.ObjectType_discussion)
}

func clearSyncDetails(details *domain.Details) *domain.Details {
	details.Delete(bundle.RelationKeySyncDate)
	details.Delete(bundle.RelationKeySyncStatus)
	details.Delete(bundle.RelationKeySyncError)
	return details
}
