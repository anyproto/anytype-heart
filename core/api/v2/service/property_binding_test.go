package v2service

// property_binding_test.go — the object's type decides between a property of
// the space's own and the built-in whose spelling it is served under, on an
// object read and an object edit. One test per row of the decision table.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

const (
	// the space's own "Due date": a date, as the built-in is
	ownDueKey = "6a8f2c1d9e4b7a3f5c2d8eb1"
	// the space's own "Author": text, where the built-in holds objects
	ownAuthorKey = "6a8f2c1d9e4b7a3f5c2d8eb2"

	storedDue  = int64(1767225600) // 2026-01-01
	changedDue = int64(1798675200) // 2026-12-31
)

// newBindingFixture is a space with its own Due date and Author, served as
// `due_date` and `author`, a type "article" that lists both, and a type
// "memo" that lists neither. The built-ins of those spellings are not here.
func newBindingFixture(t *testing.T) *v2Fixture {
	fx := newV2Fixture(t)
	for _, p := range []struct {
		id, key, slug, name string
		format              model.RelationFormat
	}{
		{"rel-own-due", ownDueKey, "due_date", "Due date", model.RelationFormat_date},
		{"rel-own-author", ownAuthorKey, "author", "Author", model.RelationFormat_longtext},
	} {
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String(p.id),
			bundle.RelationKeyRelationKey:    domain.String(p.key),
			bundle.RelationKeyApiObjectKey:   domain.String(p.slug),
			bundle.RelationKeyName:           domain.String(p.name),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(p.format)),
		})
	}
	fx.addType(t, testSpaceId, objectstore.TestObject{
		bundle.RelationKeyId:                   domain.String("type-article"),
		bundle.RelationKeyUniqueKey:            domain.String("ot-article"),
		bundle.RelationKeyName:                 domain.String("Article"),
		bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-own-due", "rel-own-author"}),
	})
	fx.addType(t, testSpaceId, objectstore.TestObject{
		bundle.RelationKeyId:        domain.String("type-memo"),
		bundle.RelationKeyUniqueKey: domain.String("ot-memo"),
		bundle.RelationKeyName:      domain.String("Memo"),
	})
	return fx
}

// bindingRead is an object of typeKey holding the given details beside its
// name, under their STORED keys.
func bindingRead(t *testing.T, typeKey string, details map[string]int64) apicore.ObjectRead {
	t.Helper()
	read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"`+typeKey+`","properties":{"name":"Doc"},`+
		`"blocks":[{"id":"blockOne1","type":"paragraph","text":"hi"}]}`)
	read.Snapshot.Details.Fields[bundle.RelationKeyType.String()] = pbtypes.String("type-" + typeKey)
	for key, value := range details {
		read.Snapshot.Details.Fields[key] = pbtypes.Int64(value)
	}
	return read
}

func readProperties(t *testing.T, fx *v2Fixture, read apicore.ObjectRead) (map[string]any, []any) {
	t.Helper()
	fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil)
	body, _, err := fx.GetObject(context.Background(), testSpaceId, "obj1", ObjectQuery{})
	require.NoError(t, err)
	doc := decodeBody(t, body)
	props, _ := doc["properties"].(map[string]any)
	warnings, _ := doc["warnings"].([]any)
	return props, warnings
}

func preservedWarnings(warnings []v2model.Issue) []v2model.Issue {
	var out []v2model.Issue
	for _, w := range warnings {
		if strings.Contains(w.Message, "also holds a value under the built-in property") {
			out = append(out, w)
		}
	}
	return out
}

func TestV2TypeDecidesOnRead(t *testing.T) {
	builtIn := bundle.RelationKeyDueDate.String()

	t.Run("custom only: the read shows the type's property", func(t *testing.T) {
		// given
		fx := newBindingFixture(t)
		read := bindingRead(t, "article", map[string]int64{ownDueKey: storedDue})
		want := "2026-01-01T00:00:00Z"

		// when
		props, warnings := readProperties(t, fx, read)

		// then
		assert.Equal(t, want, props["due_date"])
		assert.NotContains(t, props, "dueDate")
		assert.Empty(t, warnings)
	})

	t.Run("built-in only, same format: the read shows the built-in value as the type's property and writes nothing", func(t *testing.T) {
		// given: no mutator or middleware expectation — a write fails the test
		fx := newBindingFixture(t)
		read := bindingRead(t, "article", map[string]int64{builtIn: storedDue})
		want := "2026-01-01T00:00:00Z"

		// when
		props, warnings := readProperties(t, fx, read)

		// then
		assert.Equal(t, want, props["due_date"])
		assert.NotContains(t, props, "dueDate")
		assert.NotContains(t, props, ownDueKey)
		assert.Empty(t, warnings)
		assert.Contains(t, read.Snapshot.Details.Fields, builtIn, "the snapshot read is not changed")
		assert.NotContains(t, read.Snapshot.Details.Fields, ownDueKey)
	})

	t.Run("both: the read shows the type's property and says the built-in value is kept", func(t *testing.T) {
		// given
		fx := newBindingFixture(t)
		read := bindingRead(t, "article", map[string]int64{ownDueKey: changedDue, builtIn: storedDue})
		want := "2026-12-31T00:00:00Z"

		// when
		props, warnings := readProperties(t, fx, read)

		// then
		assert.Equal(t, want, props["due_date"])
		assert.NotContains(t, props, "dueDate")
		require.Len(t, warnings, 1)
		warning, _ := warnings[0].(map[string]any)
		assert.Equal(t, "/properties/due_date", warning["path"])
		assert.Contains(t, warning["message"], `also holds a value under the built-in property "Due date"`)
		assert.Contains(t, read.Snapshot.Details.Fields, builtIn, "the snapshot read is not changed")
	})

	t.Run("built-in only, another format: the value is kept apart and said, not shown as the type's property", func(t *testing.T) {
		// given: the space's Author is text; the built-in holds objects
		fx := newBindingFixture(t)
		read := bindingRead(t, "article", nil)
		read.Snapshot.Details.Fields[bundle.RelationKeyAuthor.String()] = pbtypes.StringList([]string{"obj9"})

		// when
		props, warnings := readProperties(t, fx, read)

		// then
		assert.NotContains(t, props, "author")
		require.Len(t, warnings, 1)
		warning, _ := warnings[0].(map[string]any)
		assert.Equal(t, "/properties/author", warning["path"])
		assert.Contains(t, warning["message"], `also holds a value under the built-in property "Author"`)
	})

	t.Run("a type that does not list the property decides nothing: the built-in value reads as stored", func(t *testing.T) {
		// given: memo lists neither property
		fx := newBindingFixture(t)
		read := bindingRead(t, "memo", map[string]int64{builtIn: storedDue})

		// when
		_, warnings := readProperties(t, fx, read)

		// then
		assert.Empty(t, warnings)
	})
}

func TestV2TypeDecidesOnEdit(t *testing.T) {
	ctx := context.Background()
	builtIn := bundle.RelationKeyDueDate
	own := domain.RelationKey(ownDueKey)

	t.Run("custom only: a write updates the type's property", func(t *testing.T) {
		// given
		fx := newBindingFixture(t)
		captured := fx.expectMutate(bindingRead(t, "article", map[string]int64{ownDueKey: storedDue}), "headB")

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"due_date":"2026-12-31"}}`), "", false, true)

		// then
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		assert.Equal(t, changedDue, details.GetInt64(own))
		assert.False(t, details.Has(builtIn))
		assert.Empty(t, preservedWarnings(result.Warnings))
	})

	for name, op := range map[string]string{
		"a rename":            `{"op":"set_properties","set":{"name":"Renamed"}}`,
		"a block edit":        `{"op":"update_block","id":"blockOne1","set":{"text":"changed"}}`,
		"the same value":      `{"op":"set_properties","set":{"due_date":"2026-01-01"}}`,
		"an unrelated unset":  `{"op":"set_properties","unset":["description"]}`,
		"another bound unset": `{"op":"set_properties","unset":["author"]}`,
	} {
		t.Run("built-in only: an edit that does not change the value rewrites nothing: "+name, func(t *testing.T) {
			// given
			fx := newBindingFixture(t)
			captured := fx.expectMutate(bindingRead(t, "article", map[string]int64{builtIn.String(): storedDue}), "headB")

			// when
			_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(op), "", false, true)

			// then
			require.NoError(t, err)
			details := (*captured).CombinedDetails()
			assert.Equal(t, storedDue, details.GetInt64(builtIn), "the built-in value stays where it is")
			assert.False(t, details.Has(own), "and nothing is written under the type's property")
		})
	}

	t.Run("built-in only: the first write that changes the value moves it to the type's property", func(t *testing.T) {
		for _, dryRun := range []bool{true, false} {
			// given: the object records a link for the built-in value
			fx := newBindingFixture(t)
			read := bindingRead(t, "article", map[string]int64{builtIn.String(): storedDue})
			read.Snapshot.RelationLinks = append(read.Snapshot.RelationLinks, &model.RelationLink{Key: builtIn.String(), Format: model.RelationFormat_date})
			var captured **state.State
			if dryRun {
				fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()
			} else {
				captured = fx.expectMutate(read, "headB")
			}

			// when
			result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
				patchBody(`{"op":"set_properties","set":{"due_date":"2026-12-31"}}`), "", dryRun, true)

			// then: one property changed, on a dry run and for real
			require.NoError(t, err)
			assert.Equal(t, 1, result.DiffStats.PropertiesChanged)
			assert.Empty(t, preservedWarnings(result.Warnings))
			if dryRun {
				continue
			}
			st := *captured
			details := st.CombinedDetails()
			assert.Equal(t, changedDue, details.GetInt64(own))
			assert.False(t, details.Has(builtIn), "the built-in value is gone in the same change")
			assert.False(t, st.PickRelationLinks().Has(builtIn.String()), "and so is its link")
			assert.True(t, st.PickRelationLinks().Has(ownDueKey))
		}
	})

	t.Run("built-in only: unset takes the built-in value off", func(t *testing.T) {
		// given
		fx := newBindingFixture(t)
		captured := fx.expectMutate(bindingRead(t, "article", map[string]int64{builtIn.String(): storedDue}), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","unset":["due_date"]}`), "", false, true)

		// then
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		assert.False(t, details.Has(builtIn))
		assert.False(t, details.Has(own))
	})

	t.Run("both: a write updates the type's property, leaves the built-in value and says so", func(t *testing.T) {
		// given
		fx := newBindingFixture(t)
		captured := fx.expectMutate(bindingRead(t, "article", map[string]int64{ownDueKey: storedDue, builtIn.String(): storedDue}), "headB")

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"due_date":"2026-12-31"}}`), "", false, true)

		// then
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		assert.Equal(t, changedDue, details.GetInt64(own))
		assert.Equal(t, storedDue, details.GetInt64(builtIn), "the built-in value is untouched")
		warnings := preservedWarnings(result.Warnings)
		require.Len(t, warnings, 1)
		assert.Equal(t, "ops[0].set.due_date", warnings[0].Path)
	})

	t.Run("both: an unrelated edit is not refused by the write-safety guard and says nothing", func(t *testing.T) {
		// given: the kept value is a warning on a read, never a loss a PATCH refuses
		fx := newBindingFixture(t)
		captured := fx.expectMutate(bindingRead(t, "article", map[string]int64{ownDueKey: changedDue, builtIn.String(): storedDue}), "headB")

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"name":"Renamed"}}`), "", false, true)

		// then
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		assert.Equal(t, changedDue, details.GetInt64(own))
		assert.Equal(t, storedDue, details.GetInt64(builtIn))
		assert.Empty(t, preservedWarnings(result.Warnings))
	})

	for _, held := range []map[string]int64{
		{builtIn.String(): storedDue},
		{ownDueKey: changedDue, builtIn.String(): storedDue},
	} {
		for field, op := range map[string]string{
			"set":   `{"op":"set_properties","set":{"dueDate":"2030-01-01"}}`,
			"unset": `{"op":"set_properties","unset":["dueDate"]}`,
		} {
			t.Run("a bound built-in value is not edited by the built-in's stored key: "+field, func(t *testing.T) {
				// given: the carried-value escape must not reach past the binding
				fx := newBindingFixture(t)
				fx.expectMutate(bindingRead(t, "article", held))

				// when
				_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(op), "", false, true)

				// then
				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status)
				assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
				require.Len(t, apiErr.Issues, 1)
				assert.Contains(t, apiErr.Issues[0].Message, `this object's type has "due_date" under that spelling`)
				assert.Equal(t, `address the property as "due_date"`, apiErr.Issues[0].Hint)
			})
		}
	}

	t.Run("a type that does not list the property keeps the carried built-in value editable by its key", func(t *testing.T) {
		// given: memo lists neither property, so nothing is bound
		fx := newBindingFixture(t)
		captured := fx.expectMutate(bindingRead(t, "memo", map[string]int64{builtIn.String(): storedDue}), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"dueDate":"2026-12-31"}}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, changedDue, (*captured).CombinedDetails().GetInt64(builtIn))
	})
}

func TestV2NoTypePreferenceStaysAmbiguous(t *testing.T) {
	// given: the built-in Due date is live beside the space's own, and memo
	// lists neither
	fx := newBindingFixture(t)
	fx.addRelation(t, testSpaceId, objectstore.TestObject{
		bundle.RelationKeyId:             domain.String("rel-dueDate"),
		bundle.RelationKeyRelationKey:    domain.String("dueDate"),
		bundle.RelationKeyName:           domain.String("Due date"),
		bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_date)),
	})
	fx.expectMutate(bindingRead(t, "memo", nil))

	// when
	_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
		patchBody(`{"op":"set_properties","set":{"due_date":"2026-12-31"}}`), "", false, true)

	// then: the refusal lists both keys that resolve
	apiErr := v2Err(t, err)
	assert.Equal(t, http.StatusBadRequest, apiErr.Status)
	assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
	text := apiErr.Message
	for _, issue := range apiErr.Issues {
		text += " " + issue.Message + " " + issue.Hint
	}
	assert.Contains(t, text, "dueDate")
	assert.Contains(t, text, ownDueKey)
}

func TestV2PropertyBindings(t *testing.T) {
	own := propertyEntry{Id: "rel-own-due", Key: ownDueKey, Slug: "due_date", Name: "Due date", Format: model.RelationFormat_date}
	scope := map[string]bool{"rel-own-due": true}

	t.Run("a listed property under a built-in's spelling binds to it", func(t *testing.T) {
		want := map[string]propertyBinding{ownDueKey: {propertyEntry: own, fallback: "dueDate", compatible: true}}

		got := propertyBindings([]propertyEntry{own}, scope)

		assert.Equal(t, want, got)
	})

	for name, tc := range map[string]struct {
		entries []propertyEntry
		scope   map[string]bool
	}{
		"no type in view":           {[]propertyEntry{own}, nil},
		"the type does not list it": {[]propertyEntry{own}, map[string]bool{"rel-other": true}},
		"the built-in is live":      {[]propertyEntry{own, {Id: "rel-dueDate", Key: "dueDate", Name: "Due date", Format: model.RelationFormat_date}}, scope},
		"two listed share the spelling": {[]propertyEntry{own, {Id: "rel-own-due-2", Key: "6a8f2c1d9e4b7a3f5c2d8eb9", Slug: "due_date", Name: "Due date"}},
			map[string]bool{"rel-own-due": true, "rel-own-due-2": true}},
		"a system property keeps its spelling": {[]propertyEntry{{Id: "rel-x", Key: "6a8f2c1d9e4b7a3f5c2d8eb8", Slug: "created_date", Name: "Created"}},
			map[string]bool{"rel-x": true}},
	} {
		t.Run("nothing binds: "+name, func(t *testing.T) {
			assert.Empty(t, propertyBindings(tc.entries, tc.scope))
		})
	}
}

// A set_type moves the scope of every later op in the batch, and a dry run
// previews exactly what the commit does.
func TestV2SetTypeMovesTheScopeOfLaterOps(t *testing.T) {
	ctx := context.Background()
	const stageKey = "6a8f2c1d9e4b7a3f5c2d8eb5"

	// backlog lists the hours Effort; sprint lists the points Effort and a
	// select Stage that has no option yet. Both Efforts are named "Effort".
	setup := func(t *testing.T) *v2Fixture {
		fx := newEffortFixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-stage"),
			bundle.RelationKeyRelationKey:    domain.String(stageKey),
			bundle.RelationKeyApiObjectKey:   domain.String("stage"),
			bundle.RelationKeyName:           domain.String("Stage"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
		})
		fx.addSprintType(t, objectstore.TestObject{
			bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-effort-points", "rel-stage"}),
		})
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:                   domain.String("type-backlog"),
			bundle.RelationKeyUniqueKey:            domain.String("ot-backlog"),
			bundle.RelationKeyName:                 domain.String("Backlog"),
			bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-effort-hours"}),
		})
		return fx
	}
	backlogRead := func(t *testing.T) apicore.ObjectRead {
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"backlog","properties":{"name":"Doc"},`+
			`"blocks":[{"id":"blockOne1","type":"paragraph","text":"hi"}]}`)
		read.Snapshot.Details.Fields[bundle.RelationKeyType.String()] = pbtypes.String("type-backlog")
		return read
	}
	batch := patchBody(
		`{"op":"set_type","type":"sprint"}`,
		`{"op":"set_properties","set":{"Effort":"3","stage":"Ready"}}`,
		`{"op":"insert_blocks","blocks":[{"type":"property","property":"Effort"}]}`,
	)
	// what a result says, without the parts only a commit has
	type said struct {
		Created     *v2model.SideEffects
		DiffStats   v2model.DiffStats
		TypeChanged *v2model.TypeChange
		Warnings    []v2model.Issue
		Blocks      int
	}
	saidBy := func(result *v2model.EditResult) said {
		// a dry run adds its own note that the layout conversion is not
		// simulated; everything else it says is what the commit says
		var warnings []v2model.Issue
		for _, w := range result.Warnings {
			if !strings.HasPrefix(w.Message, "dry run:") {
				warnings = append(warnings, w)
			}
		}
		return said{result.Created, result.DiffStats, result.TypeChanged, warnings, len(result.CreatedBlocks)}
	}

	t.Run("a dry run and the commit of one mixed batch agree, and the commit lands on the new type's properties", func(t *testing.T) {
		// given: the dry run has no mutator and no option RPC to call
		dry := setup(t)
		dry.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(backlogRead(t), nil).Maybe()

		real := setup(t)
		typed := real.expectMutateTyped(backlogRead(t), "headB")
		real.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.MatchedBy(func(req *pb.RpcObjectCreateRelationOptionRequest) bool {
			return pbtypes.GetString(req.Details, bundle.RelationKeyRelationKey.String()) == stageKey &&
				pbtypes.GetString(req.Details, bundle.RelationKeyName.String()) == "Ready"
		})).Return(&pb.RpcObjectCreateRelationOptionResponse{
			ObjectId: "opt-ready",
			Error:    &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL},
		}).Once()

		// when
		preview, err := dry.PatchObject(ctx, testSpaceId, "obj1", batch, "", true, true)
		require.NoError(t, err)
		committed, err := real.PatchObject(ctx, testSpaceId, "obj1", batch, "", false, true)
		require.NoError(t, err)

		// then
		assert.True(t, preview.DryRun)
		assert.Equal(t, saidBy(preview), saidBy(committed))
		require.NotNil(t, committed.Created)
		assert.Equal(t, []v2model.CreatedOption{{Property: "stage", Name: "Ready"}}, committed.Created.Options)
		assert.Equal(t, &v2model.TypeChange{From: "backlog", To: "sprint"}, committed.TypeChanged)

		details := typed.state.CombinedDetails()
		assert.Equal(t, "3", details.GetString(domain.RelationKey(effortPointsKey)), "set_properties wrote the new type's Effort")
		assert.False(t, details.Has(domain.RelationKey(effortHoursKey)))
		assert.Equal(t, []string{"opt-ready"}, details.GetStringList(domain.RelationKey(stageKey)))
		var blockKeys []string
		for _, block := range typed.state.Blocks() {
			if rel := block.GetRelation(); rel != nil {
				blockKeys = append(blockKeys, rel.Key)
			}
		}
		assert.Equal(t, []string{effortPointsKey}, blockKeys, "the inserted property block binds the new type's Effort")
	})

	t.Run("a built-in value moves to the property of the type the batch set", func(t *testing.T) {
		// given: a memo, whose type lists nothing, holds a built-in Due date
		fx := newBindingFixture(t)
		typed := fx.expectMutateTyped(bindingRead(t, "memo", map[string]int64{bundle.RelationKeyDueDate.String(): storedDue}), "headB")

		// when: article lists the space's own Due date
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"set_type","type":"article"}`,
			`{"op":"set_properties","set":{"due_date":"2026-12-31"}}`), "", false, true)

		// then
		require.NoError(t, err)
		details := typed.state.CombinedDetails()
		assert.Equal(t, changedDue, details.GetInt64(domain.RelationKey(ownDueKey)))
		assert.False(t, details.Has(bundle.RelationKeyDueDate))
	})
}

// The review of the type-decides rule: each case failed before its fix.
func TestV2TypeDecidesSafety(t *testing.T) {
	ctx := context.Background()
	builtIn := bundle.RelationKeyDueDate
	own := domain.RelationKey(ownDueKey)

	t.Run("a type whose list cannot be read refuses the PATCH before anything is created or written", func(t *testing.T) {
		for _, op := range []string{
			`{"op":"set_properties","unset":["dueDate"]}`,
			`{"op":"set_properties","set":{"due_date":"2026-12-31"}}`,
		} {
			// given: both values; no mutator expectation — reaching it fails the test
			fx := newBindingFixture(t)
			fx.store = &faultyStore{ObjectStore: fx.objectStore, failDetailsId: "type-article"}
			fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
				Return(bindingRead(t, "article", map[string]int64{ownDueKey: changedDue, builtIn.String(): storedDue}), nil).Maybe()

			// when
			_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(op), "", false, true)

			// then
			require.ErrorIs(t, err, errStoreFault)
			fx.mutatorMock.AssertNotCalled(t, "MutateObject", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		}
	})

	t.Run("option values never move: a built-in select value is kept apart, and writes reach the type's property only", func(t *testing.T) {
		// given: the space's own Genre and the built-in each have an option
		// "Jazz", under different ids; the object holds the built-in's
		const ownGenreKey = "6a8f2c1d9e4b7a3f5c2d8eb6"
		setup := func(t *testing.T) (*v2Fixture, apicore.ObjectRead) {
			fx := newBindingFixture(t)
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:             domain.String("rel-own-genre"),
				bundle.RelationKeyRelationKey:    domain.String(ownGenreKey),
				bundle.RelationKeyApiObjectKey:   domain.String("genre"),
				bundle.RelationKeyName:           domain.String("Genre"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
			})
			fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
				{
					bundle.RelationKeyId:             domain.String("opt-own-jazz"),
					bundle.RelationKeyRelationKey:    domain.String(ownGenreKey),
					bundle.RelationKeyName:           domain.String("Jazz"),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
				},
				{
					bundle.RelationKeyId:             domain.String("opt-builtin-jazz"),
					bundle.RelationKeyRelationKey:    domain.String("genre"),
					bundle.RelationKeyName:           domain.String("Jazz"),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
				},
			})
			fx.addType(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:                   domain.String("type-record"),
				bundle.RelationKeyUniqueKey:            domain.String("ot-record"),
				bundle.RelationKeyName:                 domain.String("Record"),
				bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-own-genre"}),
			})
			read := bindingRead(t, "record", nil)
			read.Snapshot.Details.Fields[bundle.RelationKeyGenre.String()] = pbtypes.StringList([]string{"opt-builtin-jazz"})
			return fx, read
		}

		// when: a read
		fx, read := setup(t)
		props, warnings := readProperties(t, fx, read)

		// then: no foreign option id under the type's property
		assert.NotContains(t, props, "genre")
		require.Len(t, warnings, 1)

		// when: an add by name
		fx, read = setup(t)
		captured := fx.expectMutate(read, "headB")
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"genre":["Jazz"]}}`), "", false, false)

		// then: the type's own option, and the built-in value as it was
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		assert.Equal(t, []string{"opt-own-jazz"}, details.GetStringList(domain.RelationKey(ownGenreKey)))
		assert.Equal(t, []string{"opt-builtin-jazz"}, details.GetStringList(bundle.RelationKeyGenre))
	})

	t.Run("both: the type's property is changed, never cleared, so the kept value cannot become it", func(t *testing.T) {
		both := map[string]int64{ownDueKey: changedDue, builtIn.String(): storedDue}
		for name, ops := range map[string][]string{
			"unset":              {`{"op":"set_properties","unset":["due_date"]}`},
			"unset then set":     {`{"op":"set_properties","unset":["due_date"]}`, `{"op":"set_properties","set":{"due_date":"2030-01-01"}}`},
			"a repeat of unset":  {`{"op":"set_properties","unset":["due_date"]}`, `{"op":"set_properties","unset":["due_date"]}`},
			"unset beside a set": {`{"op":"set_properties","set":{"name":"X"},"unset":["due_date"]}`},
		} {
			// given
			fx := newBindingFixture(t)
			fx.expectMutate(bindingRead(t, "article", both))

			// when
			_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(ops...), "", false, true)

			// then
			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusBadRequest, apiErr.Status, name)
			assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code, name)
			require.NotEmpty(t, apiErr.Issues, name)
			assert.Contains(t, apiErr.Issues[0].Message, `"due_date" cannot be cleared on this object`, name)
			assert.Contains(t, apiErr.Issues[0].Message, `built-in property "Due date"`, name)
		}
	})

	t.Run("both, a list: removing the last entry is refused, a partial remove says the kept value", func(t *testing.T) {
		// given: the space's own Reviewers and the built-in Assignee, both objects
		const ownAssigneeKey = "6a8f2c1d9e4b7a3f5c2d8eb7"
		setup := func(t *testing.T) *v2Fixture {
			fx := newBindingFixture(t)
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:             domain.String("rel-own-assignee"),
				bundle.RelationKeyRelationKey:    domain.String(ownAssigneeKey),
				bundle.RelationKeyApiObjectKey:   domain.String("assignee"),
				bundle.RelationKeyName:           domain.String("Assignee"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_object)),
			})
			fx.addType(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:                   domain.String("type-ticket"),
				bundle.RelationKeyUniqueKey:            domain.String("ot-ticket"),
				bundle.RelationKeyName:                 domain.String("Ticket"),
				bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-own-assignee"}),
			})
			return fx
		}
		read := func(t *testing.T, own []string) apicore.ObjectRead {
			r := bindingRead(t, "ticket", nil)
			r.Snapshot.Details.Fields[ownAssigneeKey] = pbtypes.StringList(own)
			r.Snapshot.Details.Fields[bundle.RelationKeyAssignee.String()] = pbtypes.StringList([]string{"objKept"})
			return r
		}

		// when: the last entry
		fx := setup(t)
		fx.expectMutate(read(t, []string{"objA"}))
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","remove":{"assignee":["objA"]}}`), "", false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Message, "cannot be cleared on this object")

		// when: one of two
		fx = setup(t)
		captured := fx.expectMutate(read(t, []string{"objA", "objB"}), "headB")
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","remove":{"assignee":["objA"]}}`), "", false, true)

		// then
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		assert.Equal(t, []string{"objB"}, details.GetStringList(domain.RelationKey(ownAssigneeKey)))
		assert.Equal(t, []string{"objKept"}, details.GetStringList(bundle.RelationKeyAssignee))
		assert.Len(t, preservedWarnings(result.Warnings), 1)
	})

	t.Run("a list value is compared as a list: echoing what a read served moves nothing, and an add of a new id is not lost to a duplicate", func(t *testing.T) {
		const ownAssigneeKey = "6a8f2c1d9e4b7a3f5c2d8eb7"
		setup := func(t *testing.T, held *types.Value) (*v2Fixture, **state.State) {
			fx := newBindingFixture(t)
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:             domain.String("rel-own-assignee"),
				bundle.RelationKeyRelationKey:    domain.String(ownAssigneeKey),
				bundle.RelationKeyApiObjectKey:   domain.String("assignee"),
				bundle.RelationKeyName:           domain.String("Assignee"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_object)),
			})
			fx.addType(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:                   domain.String("type-ticket"),
				bundle.RelationKeyUniqueKey:            domain.String("ot-ticket"),
				bundle.RelationKeyName:                 domain.String("Ticket"),
				bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-own-assignee"}),
			})
			fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
				{bundle.RelationKeyId: domain.String("objA"), bundle.RelationKeyName: domain.String("A")},
				{bundle.RelationKeyId: domain.String("objB"), bundle.RelationKeyName: domain.String("B")},
			})
			r := bindingRead(t, "ticket", nil)
			r.Snapshot.Details.Fields[bundle.RelationKeyAssignee.String()] = held
			return fx, fx.expectMutate(r, "headB")
		}

		// when: a legacy scalar is echoed as the one-item list a read serves
		fx, captured := setup(t, pbtypes.String("objA"))
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"assignee":["objA"]}}`), "", false, true)

		// then: nothing moved
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		assert.True(t, details.Has(bundle.RelationKeyAssignee))
		assert.False(t, details.Has(domain.RelationKey(ownAssigneeKey)))

		// when: a new id is added to a list that holds a duplicate
		fx, captured = setup(t, pbtypes.StringList([]string{"objA", "objA"}))
		_, err = fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"assignee":["objB"]}}`), "", false, true)

		// then: the add lands, on the type's property
		require.NoError(t, err)
		details = (*captured).CombinedDetails()
		assert.Equal(t, []string{"objA", "objB"}, details.GetStringList(domain.RelationKey(ownAssigneeKey)))
		assert.False(t, details.Has(bundle.RelationKeyAssignee))
	})

	t.Run("a type that lists neither: the spelling names the carried value and the space's property, and nothing decides", func(t *testing.T) {
		for field, op := range map[string]string{
			"unset": `{"op":"set_properties","unset":["due_date"]}`,
			"set":   `{"op":"set_properties","set":{"due_date":"2026-12-31"}}`,
		} {
			// given: a memo carries the built-in value; the read serves it as due_date
			fx := newBindingFixture(t)
			read := bindingRead(t, "memo", map[string]int64{builtIn.String(): storedDue})
			if field == "set" {
				// refused before the lock, with the option probe
				fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()
			} else {
				fx.expectMutate(read)
			}

			// when
			_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(op), "", false, true)

			// then: both usable addresses are named
			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusBadRequest, apiErr.Status, field)
			assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code, field)
			require.Len(t, apiErr.Issues, 1, field)
			assert.Contains(t, apiErr.Issues[0].Message, `"`+ownDueKey+`"`, field)
			assert.Contains(t, apiErr.Issues[0].Message, `"dueDate"`, field)
		}

		// and the space's property is still addressed by its stored key
		fx := newBindingFixture(t)
		captured := fx.expectMutate(bindingRead(t, "memo", map[string]int64{builtIn.String(): storedDue}), "headB")
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"`+ownDueKey+`":"2026-12-31"}}`), "", false, true)
		require.NoError(t, err)
		assert.Equal(t, changedDue, (*captured).CombinedDetails().GetInt64(own))
		assert.Equal(t, storedDue, (*captured).CombinedDetails().GetInt64(builtIn))
	})

	t.Run("a move keeps the value's place in the header and in its property blocks", func(t *testing.T) {
		// given: the built-in value is featured and shown by a property block
		fx := newBindingFixture(t)
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"article","properties":{"name":"Doc"},`+
			`"blocks":[{"id":"blockProp1","type":"property","property":"dueDate"}]}`)
		read.Snapshot.Details.Fields[bundle.RelationKeyType.String()] = pbtypes.String("type-article")
		read.Snapshot.Details.Fields[builtIn.String()] = pbtypes.Int64(storedDue)
		read.Snapshot.Details.Fields[bundle.RelationKeyFeaturedRelations.String()] = pbtypes.StringList([]string{"type", builtIn.String(), "backlinks"})
		want := []string{"type", ownDueKey, "backlinks"}

		// when: a read
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()
		body, _, err := fx.GetObject(ctx, testSpaceId, "obj1", ObjectQuery{})

		// then: the block names the property the document serves the value under
		require.NoError(t, err)
		blocks, _ := decodeBody(t, body)["blocks"].([]any)
		require.Len(t, blocks, 1)
		block, _ := blocks[0].(map[string]any)
		assert.Equal(t, "due_date", block["property"])

		// when: the moving write
		captured := fx.expectMutate(read, "headB")
		_, err = fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"due_date":"2026-12-31"}}`), "", false, true)

		// then
		require.NoError(t, err)
		st := *captured
		assert.Equal(t, want, st.CombinedDetails().GetStringList(bundle.RelationKeyFeaturedRelations))
		var shown []string
		for _, b := range st.Blocks() {
			if rel := b.GetRelation(); rel != nil {
				shown = append(shown, rel.Key)
			}
		}
		assert.Equal(t, []string{ownDueKey}, shown)
	})
}

// A view op does not follow the object's type. On an inline dataview with no
// query source a name two properties share has no scope to settle it, before
// a set_type and after one: the op is refused as ambiguous, never resolved in
// the type the object is leaving.
func TestV2SetTypeLeavesSourcelessViewsUnscoped(t *testing.T) {
	ctx := context.Background()
	// two selects named "Stage": backlog lists one, sprint the other
	setup := func(t *testing.T) *v2Fixture {
		fx := newEffortFixture(t)
		for _, stage := range []struct{ id, key, slug string }{
			{"rel-stage-backlog", "6a8f2c1d9e4b7a3f5c2d8ec1", "stage_backlog"},
			{"rel-stage-sprint", "6a8f2c1d9e4b7a3f5c2d8ec2", "stage_sprint"},
		} {
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:             domain.String(stage.id),
				bundle.RelationKeyRelationKey:    domain.String(stage.key),
				bundle.RelationKeyApiObjectKey:   domain.String(stage.slug),
				bundle.RelationKeyName:           domain.String("Stage"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
			})
		}
		fx.addSprintType(t, objectstore.TestObject{
			bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-effort-points", "rel-stage-sprint"}),
		})
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:                   domain.String("type-backlog"),
			bundle.RelationKeyUniqueKey:            domain.String("ot-backlog"),
			bundle.RelationKeyName:                 domain.String("Backlog"),
			bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-effort-hours", "rel-stage-backlog"}),
		})
		return fx
	}
	// a backlog page with an inline dataview and no query source
	pageRead := func(t *testing.T) apicore.ObjectRead {
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"backlog","properties":{"name":"Doc"},`+
			`"blocks":[{"id":"dataview","type":"dataview","views":[{"id":"view1","name":"All"}]}]}`)
		read.Snapshot.Details.Fields[bundle.RelationKeyType.String()] = pbtypes.String("type-backlog")
		return read
	}
	const setType = `{"op":"set_type","type":"sprint"}`

	for _, tc := range []struct {
		name   string
		viewOp string
		// want is what the refusal says: the chain lists both holders, the
		// codec counts them
		want string
	}{
		{"a column", `{"op":"update_view","block":"dataview","view":"view1","columns":{"Stage":{"width":120}}}`,
			`key stage_backlog`},
		{"a filter", `{"op":"update_view","block":"dataview","view":"view1","set":{"filters":[{"property":"Stage","condition":"equal","value":["Ready"]}]}}`,
			`names 2 live properties in this space`},
	} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s after set_type is ambiguous, dryRun=%v", tc.name, dryRun), func(t *testing.T) {
				// given: create_missing_options is on, and no option RPC is
				// expected: nothing is created on either Stage
				fx := setup(t)
				if dryRun {
					fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(pageRead(t), nil).Maybe()
				} else {
					fx.expectMutateTyped(pageRead(t))
				}

				// when
				_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(setType, tc.viewOp), "", dryRun, true)

				// then: neither the old type's Stage nor the new one's is picked
				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status)
				require.NotEmpty(t, apiErr.Issues)
				assert.Contains(t, apiErr.Issues[0].Path, "ops[1]")
				assert.Contains(t, apiErr.Issues[0].Message, "Stage")
				assert.Contains(t, apiErr.Issues[0].Message, tc.want)
				fx.mwMock.AssertNotCalled(t, "ObjectCreateRelationOption", mock.Anything, mock.Anything)
			})
		}
	}
}

// Review round two of the type-decides rule and of decision 7.
func TestV2TypeDecidesRoundTwo(t *testing.T) {
	ctx := context.Background()
	builtIn := bundle.RelationKeyDueDate

	t.Run("an edit that leaves a property block's key alone leaves its stored key alone", func(t *testing.T) {
		// given: the block shows the built-in value; a read serves it as due_date
		fx := newBindingFixture(t)
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"article","properties":{"name":"Doc"},`+
			`"blocks":[{"id":"blockProp1","type":"property","property":"dueDate"}]}`)
		read.Snapshot.Details.Fields[bundle.RelationKeyType.String()] = pbtypes.String("type-article")
		read.Snapshot.Details.Fields[builtIn.String()] = pbtypes.Int64(storedDue)
		captured := fx.expectMutate(read, "headB")
		want := []string{builtIn.String()}

		// when: formatting only
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","id":"blockProp1","set":{"background_color":"yellow"}}`), "", false, true)

		// then: the value did not move, so the block still names where it is
		require.NoError(t, err)
		st := *captured
		var shown []string
		for _, b := range st.Blocks() {
			if rel := b.GetRelation(); rel != nil {
				shown = append(shown, rel.Key)
				assert.Equal(t, "yellow", b.BackgroundColor)
			}
		}
		assert.Equal(t, want, shown)
		assert.Equal(t, storedDue, st.CombinedDetails().GetInt64(builtIn))
		assert.False(t, st.CombinedDetails().Has(domain.RelationKey(ownDueKey)))
	})

	t.Run("a name only the space's property answers to is not a collision", func(t *testing.T) {
		// given: the space's own due_date is named "Deadline"; a memo, which
		// lists nothing, carries the built-in value
		fx := newV2Fixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-own-due"),
			bundle.RelationKeyRelationKey:    domain.String(ownDueKey),
			bundle.RelationKeyApiObjectKey:   domain.String("due_date"),
			bundle.RelationKeyName:           domain.String("Deadline"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_date)),
		})
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:        domain.String("type-memo"),
			bundle.RelationKeyUniqueKey: domain.String("ot-memo"),
			bundle.RelationKeyName:      domain.String("Memo"),
		})
		captured := fx.expectMutate(bindingRead(t, "memo", map[string]int64{builtIn.String(): storedDue}), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"Deadline":"2026-12-31"}}`), "", false, true)

		// then
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		assert.Equal(t, changedDue, details.GetInt64(domain.RelationKey(ownDueKey)))
		assert.Equal(t, storedDue, details.GetInt64(builtIn))
	})

	t.Run("the collision is said before an option name is probed", func(t *testing.T) {
		// given: a memo carries the built-in Genre; the space's own select is
		// served as genre too and memo does not list it. No consent given.
		fx := newBindingFixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-own-genre"),
			bundle.RelationKeyRelationKey:    domain.String("6a8f2c1d9e4b7a3f5c2d8eb6"),
			bundle.RelationKeyApiObjectKey:   domain.String("genre"),
			bundle.RelationKeyName:           domain.String("Genre"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
		})
		read := bindingRead(t, "memo", nil)
		read.Snapshot.Details.Fields[bundle.RelationKeyGenre.String()] = pbtypes.StringList([]string{"opt-x"})
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"genre":["Jazz"]}}`), "", false, false)

		// then: not a steer to create the option, and not a hint that sends
		// the same spelling back: the built-in's stored key is "genre" too
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Hint, `address this space's property as "6a8f2c1d9e4b7a3f5c2d8eb6"`)
		assert.Contains(t, apiErr.Issues[0].Hint, "the built-in value has no address of its own on this object")
		assert.NotContains(t, apiErr.Issues[0].Message+apiErr.Issues[0].Hint, `address it as "genre"`)
	})
}

// One rule for a property block an op re-imports from the rendered document:
// sent back as served, or left alone, it keeps the key it is stored under; a
// property the caller spells differently is taken.
func TestV2ReimportedPropertyBlocksKeepTheirKey(t *testing.T) {
	ctx := context.Background()
	builtIn := bundle.RelationKeyDueDate

	// an article whose property block shows the built-in value; a read
	// serves the block as due_date. blocks is the document's block list.
	read := func(t *testing.T, blocks string) apicore.ObjectRead {
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"article","properties":{"name":"Doc"},"blocks":[`+blocks+`]}`)
		read.Snapshot.Details.Fields[bundle.RelationKeyType.String()] = pbtypes.String("type-article")
		read.Snapshot.Details.Fields[builtIn.String()] = pbtypes.Int64(storedDue)
		return read
	}
	const (
		flat  = `{"id":"blockWrap1","type":"toggle","text":"Dates"},{"id":"blockProp1","indent":1,"type":"property","property":"dueDate"}`
		table = `{"id":"tblOne1","type":"table","columns":[{"id":"colA"}],` +
			`"rows":[{"id":"rowB","cells":[[{"type":"paragraph","text":"old"},{"id":"blockProp1","indent":1,"type":"property","property":"dueDate"}]]}]}`
	)
	// the cell itself is the property block, and states no id
	const rootTable = `{"id":"tblOne1","type":"table","columns":[{"id":"colA"}],` +
		`"rows":[{"id":"rowB","cells":[{"type":"property","property":"dueDate"}]}]}`
	cellRoot := func(property string) string {
		return `{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colA","value":{"type":"property","property":"` + property + `"}}`
	}
	subtree := func(property string) string {
		return `{"op":"replace_subtree","id":"blockWrap1","blocks":[{"id":"blockWrap1","type":"toggle","text":"Deadlines"},` +
			`{"id":"blockProp1","relative_indent":1,"type":"property","property":"` + property + `"}]}`
	}
	cell := func(property string) string {
		return `{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colA","value":[{"type":"paragraph","text":"new"},` +
			`{"id":"blockProp1","indent":1,"type":"property","property":"` + property + `"}]}`
	}
	block := func(property string) string {
		return `{"op":"update_block","id":"blockProp1","set":{"property":"` + property + `"}}`
	}

	for _, tc := range []struct {
		name   string
		blocks string
		op     string
		want   string
	}{
		{"update_block echoing the served spelling", flat, block("due_date"), builtIn.String()},
		{"update_block naming the space's property by its key", flat, block(ownDueKey), ownDueKey},
		{"replace_subtree echoing the served spelling", flat, subtree("due_date"), builtIn.String()},
		{"replace_subtree naming the space's property by its key", flat, subtree(ownDueKey), ownDueKey},
		{"set_cell echoing the served spelling", table, cell("due_date"), builtIn.String()},
		{"set_cell naming the space's property by its key", table, cell(ownDueKey), ownDueKey},
		{"set_cell echoing the served spelling on the cell's own block", rootTable, cellRoot("due_date"), builtIn.String()},
		{"set_cell naming the space's property by its key on the cell's own block", rootTable, cellRoot(ownDueKey), ownDueKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newBindingFixture(t)
			captured := fx.expectMutate(read(t, tc.blocks), "headB")
			want := []string{tc.want}

			// when
			_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(tc.op), "", false, true)

			// then: the value did not move, whatever the block now names
			require.NoError(t, err)
			st := *captured
			var got []string
			for _, b := range st.Blocks() {
				if rel := b.GetRelation(); rel != nil {
					got = append(got, rel.Key)
				}
			}
			assert.Equal(t, want, got)
			assert.Equal(t, storedDue, st.CombinedDetails().GetInt64(builtIn))
			assert.False(t, st.CombinedDetails().Has(domain.RelationKey(ownDueKey)))
		})
	}
}

func TestV2ScopeLookupsFailClosed(t *testing.T) {
	ctx := context.Background()
	const (
		stageKey       = "6a8f2c1d9e4b7a3f5c2d8ed1"
		ownAssigneeKey = "6a8f2c1d9e4b7a3f5c2d8eb7"
	)

	t.Run("a set_type whose target list cannot be read creates no option on the old type's property", func(t *testing.T) {
		// given: backlog and sprint each list a select Stage of their own
		// spelling; no option RPC and no mutator expectation
		fx := newEffortFixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-stage"),
			bundle.RelationKeyRelationKey:    domain.String(stageKey),
			bundle.RelationKeyApiObjectKey:   domain.String("stage"),
			bundle.RelationKeyName:           domain.String("Stage"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
		})
		fx.addSprintType(t)
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:                   domain.String("type-backlog"),
			bundle.RelationKeyUniqueKey:            domain.String("ot-backlog"),
			bundle.RelationKeyName:                 domain.String("Backlog"),
			bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-effort-hours", "rel-stage"}),
		})
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"backlog","properties":{"name":"Doc"}}`)
		read.Snapshot.Details.Fields[bundle.RelationKeyType.String()] = pbtypes.String("type-backlog")
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()
		fx.store = &faultyStore{ObjectStore: fx.objectStore, failDetailsId: "type-sprint"}

		// when: no consent to create options, so the only thing that can
		// stop the batch before the lock is the scope read itself
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"set_type","type":"sprint"}`,
			`{"op":"set_properties","set":{"stage":"Ready"}}`), "", false, false)

		// then: the error is the target list's, at the op that needed it
		require.ErrorIs(t, err, errStoreFault)
		assert.ErrorContains(t, err, "ops[0]: read the properties of type type-sprint")
		fx.mwMock.AssertNotCalled(t, "ObjectCreateRelationOption", mock.Anything, mock.Anything)
	})

	t.Run("a set_type whose type listing cannot be read stops the batch at that op", func(t *testing.T) {
		// given: the target check reads the types once; the listing fails
		// from the next read on. No option RPC and no mutator expectation.
		fx := newEffortFixture(t)
		fx.addSprintType(t)
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc"}}`)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()
		fx.store = &faultyStore{ObjectStore: fx.objectStore, failTypeListingFrom: 2}

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"set_type","type":"sprint"}`,
			`{"op":"set_properties","set":{"Effort":"3"}}`), "", false, false)

		// then
		require.ErrorIs(t, err, errStoreFault)
		assert.ErrorContains(t, err, "ops[0]: list the space's types")
	})

	t.Run("a bound property's list checks use the binding's format, not a second lookup", func(t *testing.T) {
		// given: the definition reads fail; the binding was read from the listing
		fx := newBindingFixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-own-assignee"),
			bundle.RelationKeyRelationKey:    domain.String(ownAssigneeKey),
			bundle.RelationKeyApiObjectKey:   domain.String("assignee"),
			bundle.RelationKeyName:           domain.String("Assignee"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_object)),
		})
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:                   domain.String("type-ticket"),
			bundle.RelationKeyUniqueKey:            domain.String("ot-ticket"),
			bundle.RelationKeyName:                 domain.String("Ticket"),
			bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-own-assignee"}),
		})
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
			{bundle.RelationKeyId: domain.String("objB"), bundle.RelationKeyName: domain.String("B")},
		})
		read := bindingRead(t, "ticket", nil)
		read.Snapshot.Details.Fields[bundle.RelationKeyAssignee.String()] = pbtypes.StringList([]string{"objA"})
		captured := fx.expectMutate(read, "headB")
		fx.store = &faultyStore{ObjectStore: fx.objectStore, failRelationReads: true}

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"assignee":["objB"]}}`), "", false, true)

		// then: add is accepted as a list op and lands
		require.NoError(t, err)
		assert.Equal(t, []string{"objA", "objB"}, (*captured).CombinedDetails().GetStringList(domain.RelationKey(ownAssigneeKey)))
	})
}

// A definition that spells a built-in's stored key while a property of the
// space holds its served key cannot be created: a refusal the caller can act
// on, not a server error.
func TestV2TypeDefinitionUnderAHeldKeyIsRefused(t *testing.T) {
	for member, definition := range map[string]string{
		"internal_key": `{"internal_key":"dueDate","format":"date"}`,
		"property":     `{"property":"dueDate","format":"date"}`,
	} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("by %s, dryRun=%v", member, dryRun), func(t *testing.T) {
				// given: the space's own Due date is served as due_date; no
				// create expectation
				fx := newBindingFixture(t)

				// when
				_, err := fx.CreateType(context.Background(), testSpaceId, []byte(
					`{"kind":"object_type","properties":{"name":"Release"},"type_settings":{"api_key":"release","layout":"basic",`+
						`"property_definitions":[`+definition+`]}}`), dryRun, true)

				// then
				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status)
				assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
				require.Len(t, apiErr.Issues, 1)
				assert.Equal(t, "/type_settings/property_definitions/0/"+member, apiErr.Issues[0].Path)
				assert.Contains(t, apiErr.Issues[0].Message, `"Due date"`)
				assert.Contains(t, apiErr.Issues[0].Hint, `reference the existing property as "due_date"`)
			})
		}
	}
}
