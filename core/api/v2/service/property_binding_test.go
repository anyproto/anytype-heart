package v2service

// property_binding_test.go — the object's type decides between a property of
// the space's own and the built-in whose spelling it is served under, on an
// object read and an object edit. One test per row of the decision table.

import (
	"context"
	"net/http"
	"strings"
	"testing"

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
