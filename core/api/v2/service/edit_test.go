package v2service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/editor/template"
	"github.com/anyproto/anytype-heart/core/block/restriction"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson/storeresolver"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// editBaseDoc is the base test document: a heading, a parent paragraph with
// one child, and a sibling whose text has two "Q3" occurrences.
const editBaseDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc","description":"about"},"blocks":[` +
	`{"id":"blockHeading1","type":"heading_1","text":"Section"},` +
	`{"id":"blockParent1","type":"paragraph","text":"parent"},` +
	`{"indent":1,"id":"blockChild1","type":"paragraph","text":"child"},` +
	`{"id":"blockSibling2","type":"paragraph","text":"the Q3 report and Q3 plan"}]}`

// editTableDoc holds one 2x2 table.
const editTableDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"tblOne1","type":"table",` +
	`"columns":[{"id":"colA"},{"id":"colB"}],` +
	`"rows":[{"id":"rowH","is_header":true,"cells":["Name","Status"]},{"id":"rowB","cells":["Export"]}]}]}`

// editImageContainmentDoc exercises all three ways an API edit could create
// descendants under an editor-leaf image. AnyBlock accepts such descendants
// on read for legacy round-tripping; the API's new-edit policy is stricter.
const editImageContainmentDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"leaf-image","type":"image"},` +
	`{"id":"leaf-parent","type":"paragraph","text":"parent"},` +
	`{"indent":1,"id":"leaf-child","type":"paragraph","text":"child"},` +
	`{"id":"leaf-movable","type":"paragraph","text":"movable"},` +
	`{"id":"leaf-control","type":"paragraph","text":"control"}]}`

const editLegacyImageDescendantDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"legacy-image","type":"image"},` +
	`{"indent":1,"id":"legacy-child","type":"paragraph","text":"old child"},` +
	`{"id":"legacy-movable","type":"paragraph","text":"movable"}]}`

// editEmptyDoc has no blocks at all — SPEC §7 keeps title/description out of
// the document, so a fresh object has zero addressable blocks.
const editEmptyDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Empty"},"blocks":[]}`

// editSoleParentDoc is one top-level block with one child: the document is
// exactly one subtree, so moving that subtree leaves no other block to anchor
// against.
const editSoleParentDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"blockParent1","type":"paragraph","text":"parent"},` +
	`{"indent":1,"id":"blockChild1","type":"paragraph","text":"child"}]}`

// editTwinDoc mirrors §5.4's locator eval doc: two sections whose body text
// is IDENTICAL ("Budget: TBD" under both Planning and Execution). A fixture
// whose blocks all have distinct text cannot catch the ambiguity refusal —
// a resolver that guesses the first match would sail through it — so the
// twin text is the point of this document.
const editTwinDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"secPlanning1","type":"heading_1","text":"Planning"},` +
	`{"id":"budgetPlan1","type":"paragraph","text":"Budget: TBD"},` +
	`{"id":"secExec1","type":"heading_1","text":"Execution"},` +
	`{"id":"budgetExec1","type":"paragraph","text":"Budget: TBD"}]}`

// editChecklistDoc is §5.1's checkbox case ("check 'Draft timeline' under
// Planning"): two sections of checkbox items, every text distinct. FIVE
// blocks, and the assertions read the whole checked vector — a single-block
// fixture, or one that asserted only the target, could not catch a locator
// that toggled the wrong box.
const editChecklistDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"secPlanning1","type":"heading_1","text":"Planning"},` +
	`{"id":"taskDraft1","type":"checkbox","text":"Draft timeline"},` +
	`{"id":"taskBudget1","type":"checkbox","text":"Budget review"},` +
	`{"id":"secExec1","type":"heading_1","text":"Execution"},` +
	`{"id":"taskShip1","type":"checkbox","text":"Ship the release"}]}`

// editTableCellChildDoc holds a table whose only cell is the F10 array form:
// a toggle cell block (no id — derived) with one minted-id DESCENDANT. Cell
// descendants render as flat blocks, carry ids and are in the relabel pool —
// the id population the docLocalIds comment used to deny existed.
const editTableCellChildDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"tblOne1","type":"table",` +
	`"columns":[{"id":"colA"}],` +
	`"rows":[{"id":"rowA","cells":[[{"type":"toggle","text":"cell"},` +
	`{"indent":1,"id":"0000000000000000000dddd1","type":"paragraph","text":"inside"}]]}]}]}`

// editMintedDoc mirrors the base document with editor-shaped (24-hex) block
// ids — the documents whose default read serves compact labels.
const editMintedDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"0000000000000000000aaaa1","type":"heading_1","text":"Section"},` +
	`{"id":"0000000000000000000bbbb1","type":"paragraph","text":"parent"}]}`

// editCollectionDoc is a collection with one member.
const editCollectionDoc = `{"formatVersion":"2.0","id":"obj1","type":"collection","properties":{"name":"List"},"collection_items":["memberA"]}`

// editLayoutDoc holds a row/column layout — the V3 containment case a payload
// fragment cannot see on its own (review B′1).
const editLayoutDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"rowOne1","type":"row"},` +
	`{"indent":1,"id":"colOne1","type":"column"},` +
	`{"indent":2,"id":"inCol1","type":"paragraph","text":"in column"}]}`

const editTwoColumnLayoutDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[` +
	`{"id":"rowOne1","type":"row"},` +
	`{"indent":1,"id":"colLeft1","type":"column"},` +
	`{"indent":2,"id":"leftText1","type":"paragraph","text":"left"},` +
	`{"indent":1,"id":"colRight1","type":"column"},` +
	`{"indent":2,"id":"rightText1","type":"paragraph","text":"right"}]}`

// editManyBlocksDoc builds a document of n filler paragraphs after the base
// heading/parent/child/sibling four — the pre-existing-large-document shape
// of the M7 render-work bound.
func editManyBlocksDoc(n int) string {
	var sb strings.Builder
	sb.WriteString(`{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc"},"blocks":[` +
		`{"id":"blockHeading1","type":"heading_1","text":"Section"},` +
		`{"id":"blockParent1","type":"paragraph","text":"parent"},` +
		`{"indent":1,"id":"blockChild1","type":"paragraph","text":"child"},` +
		`{"id":"blockSibling2","type":"paragraph","text":"the Q3 report and Q3 plan"}`)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, `,{"id":"filler%06d","type":"paragraph","text":"filler %d"}`, i, i)
	}
	sb.WriteString(`]}`)
	return sb.String()
}

// editRead builds a live read from an AnyBlock document.
func editRead(t *testing.T, doc string) apicore.ObjectRead {
	t.Helper()
	sbType, snapshot, err := anyblockjson.Unmarshal([]byte(doc), anyblockjson.Options{})
	require.NoError(t, err)
	return apicore.ObjectRead{SbType: sbType, Snapshot: snapshot, Heads: []string{"headA"}}
}

// blocksRefusedProduction mirrors the adapter's checkRestriction output for
// the Blocks axis (core/api/objectmutateadapter.go): a bare error chain
// wrapping restriction.ErrRestricted, NOT a ready-made *v2model.Error. The
// earlier fixture fed a v2model.Error here, which kept the refusal tests
// green while production fell through to a 500 (surface review M2a) — the
// refusal test must eat what the adapter actually cooks.
func blocksRefusedProduction() error {
	return fmt.Errorf("%w: this object's blocks cannot be edited through the API",
		fmt.Errorf("%w: %s", restriction.ErrRestricted, model.Restrictions_Blocks.String()))
}

// expectMutate wires the mutator mock the way the adapter behaves: apply
// runs against a state built from read's snapshot and, on success, that
// mutated state is captured for assertions and newHeads reported.
func (fx *v2Fixture) expectMutate(read apicore.ObjectRead, newHeads ...string) **state.State {
	return fx.expectMutateState(read, nil, newHeads...)
}

// expectMutateHeader is expectMutate over a state that carries the structural
// header — the header wrapper and its title block, which every real page gets
// from template.InitTemplate at first open and which SPEC §7 keeps out of the
// served document. A document built from an AnyBlock snapshot alone has none,
// so nothing else in this file can see a placement rule that depends on it.
func (fx *v2Fixture) expectMutateHeader(read apicore.ObjectRead, newHeads ...string) **state.State {
	return fx.expectMutateState(read, func(st *state.State) {
		template.InitTemplate(st, template.WithTitle)
	}, newHeads...)
}

func (fx *v2Fixture) expectMutateState(read apicore.ObjectRead, prepare func(*state.State), newHeads ...string) **state.State {
	var captured *state.State
	// PatchObject reads the object and checks preconditions BEFORE prewarming
	// create-missing refs and taking the lock (review A′1), so every PATCH
	// test needs the read wired.
	fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()
	// strict on purpose: a batch that never reaches the mutator fails the
	// test, which is what the atomicity cases rely on ("the first op ran
	// before the second failed"); a test about a pre-lock refusal wires the
	// reader alone instead
	fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, "obj1", mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, spaceId, objectId string, needs apicore.EditNeeds, apply func(apicore.ObjectEdit) error) ([]string, error) {
			st, err := state.NewDocFromSnapshot(objectId, &pb.ChangeSnapshot{Data: read.Snapshot})
			if err != nil {
				return nil, err
			}
			if prepare != nil {
				prepare(st)
			}
			if err := apply(apicore.ObjectEdit{SbType: read.SbType, Heads: read.Heads, State: st}); err != nil {
				return nil, err
			}
			captured = st
			return newHeads, nil
		})
	return &captured
}

// bundledSlugKeys is the captured-state helpers' vocabulary: bundled keys
// spell as their derived api slug — the spelling the API's slug vocabulary
// (apikeyvocab.go) serves — and everything else is its own address. The
// format's default moved to raw display names; these helpers observe what
// the API serves, and a bare Options{} would observe the format instead.
type bundledSlugKeys struct{}

func (bundledSlugKeys) PropertySlug(key string) string {
	if bundle.HasRelation(domain.RelationKey(key)) {
		return bundle.ApiSlug(key)
	}
	return key
}

func (bundledSlugKeys) PropertyKey(slug string) (string, bool) {
	if key, ok := bundle.RelationKeyByApiSlug(slug); ok {
		return string(key), true
	}
	return slug, false
}

func (bundledSlugKeys) TypeSlug(key string) string {
	if bundle.HasObjectTypeByKey(domain.TypeKey(key)) {
		return bundle.ApiSlug(key)
	}
	return key
}

func (bundledSlugKeys) TypeKey(slug string) (string, bool) {
	if key, ok := bundle.TypeKeyByApiSlug(slug); ok {
		return string(key), true
	}
	return slug, false
}

// snapshotDoc marshals a captured snapshot back to its document form.
func snapshotDoc(t *testing.T, snapshot *model.SmartBlockSnapshotBase) map[string]any {
	t.Helper()
	require.NotNil(t, snapshot)
	body, err := anyblockjson.Marshal(model.SmartBlockType_Page, snapshot, anyblockjson.Options{Keys: bundledSlugKeys{}})
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(body, &doc))
	return doc
}

// stateDoc marshals a captured edit state back to its document form.
func stateDoc(t *testing.T, st *state.State) map[string]any {
	t.Helper()
	require.NotNil(t, st)
	return snapshotDoc(t, snapshotFromState(st))
}

// docBlocks extracts the blocks array of a marshaled document.
func docBlocks(doc map[string]any) []map[string]any {
	raw, _ := doc["blocks"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, b := range raw {
		out = append(out, b.(map[string]any))
	}
	return out
}

func blockTexts(blocks []map[string]any) []string {
	out := make([]string, len(blocks))
	for i, b := range blocks {
		out[i], _ = b["text"].(string)
	}
	return out
}

// blockChecked reads the whole document's checkbox state (the exporter omits
// a false `checked`, so absent reads as false). Asserting the VECTOR is what
// makes a wrong-block match visible.
func blockChecked(blocks []map[string]any) []bool {
	out := make([]bool, len(blocks))
	for i, b := range blocks {
		out[i], _ = b["checked"].(bool)
	}
	return out
}

func patchBody(ops ...string) []byte {
	return []byte(`{"ops":[` + joinStrings(ops, ",") + `]}`)
}

func joinStrings(parts []string, sep string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += sep
		}
		out += p
	}
	return out
}

func TestPatchObject(t *testing.T) {
	ctx := context.Background()

	t.Run("an integer beyond the float64 safe range is refused in every write channel", func(t *testing.T) {
		// The exact-integer SIDECAR was retired when the codec moved to
		// github.com/anyproto/any-block: that repo now treats the former
		// metadata spelling as ordinary user data
		// (TestFormerNumericSidecarKeyIsOrdinaryUserData), so nothing
		// carries an exact token beside the lossy value any more. What
		// ships instead is a refusal — v1's value model is a 64-bit float,
		// and a number that cannot survive it corrupts silently, which is
		// the one outcome a write must not have. Every channel refuses
		// alike, and no op is applied.
		//
		// The issue PATH is the other half of the contract: C6 addresses a
		// refusal at the field the caller can edit, so every channel names its
		// own payload location. A synthesized document pointer ("/blocks/0/…")
		// or an invented subscript ("set[0]") is unrepairable — the caller
		// cannot find it in the request it sent.
		const exact = "9007199254740993"
		const unsafeNumberMessage = "number 9007199254740993 would change to " +
			"9.007199254740992e+15 in the v1 64-bit float value model"
		channels := map[string]struct{ op, wantPath string }{
			"set_properties": {
				`{"op":"set_properties","set":{"precision_number":` + exact + `}}`,
				"ops[0].set.precision_number"},
			"update_block": {
				`{"op":"update_block","id":"update1","set":{"fields":{"precision_update":` + exact + `}}}`,
				"ops[0].set.fields.precision_update"},
			"replace_subtree": {
				`{"op":"replace_subtree","id":"replace1","blocks":[{"id":"replace1","type":"paragraph","text":"replaced","fields":{"precision_replace":` + exact + `}}]}`,
				"ops[0].blocks[0].fields.precision_replace"},
			"insert_blocks": {
				`{"op":"insert_blocks","blocks":[{"type":"paragraph","text":"inserted","fields":{"precision_insert":` + exact + `}}]}`,
				"ops[0].blocks[0].fields.precision_insert"},
			"set_cell": {
				`{"op":"set_cell","table_id":"table1","row":"row1","col":"col1","value":{"type":"paragraph","text":"cell","fields":{"precision_cell":` + exact + `}}}`,
				"ops[0].value.fields.precision_cell"},
		}
		for name, channel := range channels {
			t.Run(name, func(t *testing.T) {
				// given
				fx := newV2Fixture(t)
				fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
					bundle.RelationKeyId:             domain.String("rel-precision-number"),
					bundle.RelationKeyRelationKey:    domain.String("precision_number"),
					bundle.RelationKeyName:           domain.String("Precision number"),
					bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_number)),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
				}})
				read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[`+
					`{"id":"update1","type":"paragraph","text":"update"},`+
					`{"id":"replace1","type":"paragraph","text":"replace"},`+
					`{"id":"table1","type":"table","columns":[{"id":"col1"}],"rows":[{"id":"row1","cells":["before"]}]}]}`)
				fx.expectMutate(read)

				// when
				_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(channel.op), "", false, true)

				// then
				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status)
				assert.Equal(t, v2InvalidDocMessage, apiErr.Message,
					"the refusal says no op was applied, so a caller knows the document is untouched")
				assert.Equal(t, []v2model.Issue{{Path: channel.wantPath, Message: unsafeNumberMessage}},
					apiErr.Issues, "the refusal addresses the caller's own field")
			})
		}
	})

	t.Run("a derived property is refused, not written as null", func(t *testing.T) {
		// featuredRelations is bundled, so the key check waves it through, but
		// the format DROPS it on import: the checked door returns no value and
		// no error. Storing that nil writes null over what the app maintains,
		// under a 200 — the silent write this door exists to stop.
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"featuredRelations":["name"]}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].set.featuredRelations", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "is derived")
	})

	t.Run("add refuses an unrepresentable entry instead of dropping it", func(t *testing.T) {
		// the unchecked door returned the list minus the entries it could not
		// represent, so one bad member turned the whole add into a 200 that
		// added nothing — losing the GOOD entries with it
		fx := newV2Fixture(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("rel-labels"),
			bundle.RelationKeyRelationKey:    domain.String("labels"),
			bundle.RelationKeyName:           domain.String("Labels"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
		}})
		// the refusal lands in the pre-lock create-missing probe, so no
		// mutation is even attempted — and no option is minted for "keep"
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil).Maybe()

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"labels":["keep",9007199254740993]}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].add.labels[1]", apiErr.Issues[0].Path)
	})

	t.Run("set_cell addresses the edited cell of a wide table", func(t *testing.T) {
		// a 1x1 table cannot tell a correct scaffold from a swapped or
		// off-by-one one, and cells/1 must not swallow cells/12
		fx := newV2Fixture(t)
		cols, cells := "", ""
		for i := 1; i <= 13; i++ {
			cols += fmt.Sprintf(`,{"id":"col%d"}`, i)
			cells += fmt.Sprintf(`,"cell%d"`, i)
		}
		row := `{"id":"row%s","cells":[` + cells[1:] + `]}`
		fx.expectMutate(editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[`+
			`{"id":"table1","type":"table","columns":[`+cols[1:]+`],"rows":[`+
			fmt.Sprintf(row, "1")+`,`+fmt.Sprintf(row, "2")+`]}]}`))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"table1","row":"row2","col":"col2",`+
				`"value":{"type":"paragraph","text":"cell","fields":{"precision_cell":9007199254740993}}}`),
			"", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].value.fields.precision_cell", apiErr.Issues[0].Path)
	})

	t.Run("update_block merges fields, suffix-addressed", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")
		want := v2model.DiffStats{BlocksChanged: 1}

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","id":"Child1","set":{"text":"edited child"}}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, ComputeEtag([]string{"headB"}), result.Etag)
		assert.Equal(t, want, result.DiffStats)
		assert.Empty(t, result.CreatedBlocks)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "parent", "edited child", "the Q3 report and Q3 plan"}, blockTexts(blocks))
		assert.Equal(t, "blockChild1", blocks[2]["id"], "the block id survives the merge")
	})

	t.Run("update_block rejects indent and id", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","id":"blockChild1","set":{"indent":2}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Contains(t, apiErr.Issues[0].Message, "use move_block")
		assert.Equal(t, "ops[0].set.indent", apiErr.Issues[0].Path)
	})

	t.Run("insert_blocks after anchor with nested payload mints ids", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","after":"blockHeading1","blocks":[{"type":"checkbox","text":"todo"},{"relative_indent":1,"type":"paragraph","text":"note"}]}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 2}, result.DiffStats)
		require.Len(t, result.CreatedBlocks, 2)
		assert.Len(t, result.CreatedBlocks["ops[0].blocks[0]"], 5, "receipt uses compact labels")
		assert.Len(t, result.CreatedBlocks["ops[0].blocks[1]"], 5)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "todo", "note", "parent", "child", "the Q3 report and Q3 plan"}, blockTexts(blocks))
		assert.Equal(t, float64(1), blocks[2]["indent"], "payload indent is relative to the anchor level")
	})

	t.Run("an insert_blocks payload id is refused as not part of the op", func(t *testing.T) {
		// reproduced before payload id resolution: a compact label ("bbbb1")
		// copied from a default read into an insert_blocks payload was stored
		// as the literal block id, and matchBlockRef resolves exact matches
		// FIRST — so the adopted label captured the reference and the next
		// replace_text on "bbbb1" edited the copy while the original block
		// silently lost its label. Resolution closed that (payloadids.go),
		// which left the slot with NO working value at all — so the field is
		// gone from the op's schema (§8.30) and the refusal says so rather
		// than reporting a duplicate the caller could not have foreseen.
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editMintedDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","blocks":[{"id":"bbbb1","type":"paragraph","text":"copy"}]}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "ops[0].blocks[0].id", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `"bbbb1"`)
		assert.Contains(t, apiErr.Issues[0].Message, "not part of this op")
		assert.Contains(t, apiErr.Issues[0].Hint, "created_blocks", "the mint escape hatch is named")
	})

	t.Run("insert_blocks inside position first lands at the child level", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","inside":"blockParent1","position":"first","blocks":[{"type":"paragraph","text":"first child"}]}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 1}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "parent", "first child", "child", "the Q3 report and Q3 plan"}, blockTexts(blocks))
		assert.Equal(t, float64(1), blocks[2]["indent"], "inside: payload indent 0 = the container's child level")
	})

	t.Run("insert_blocks with more than one target is ambiguous", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","after":"blockHeading1","inside":"blockParent1","blocks":[{"type":"paragraph","text":"x"}]}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, "at most one of after, before, inside")
	})

	t.Run("insert_blocks with no anchor appends at the document end", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when: no after/before/inside — root-append, with a nested payload
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","blocks":[{"type":"paragraph","text":"appended"},{"relative_indent":1,"type":"paragraph","text":"nested"}]}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 2}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "parent", "child", "the Q3 report and Q3 plan", "appended", "nested"}, blockTexts(blocks))
		_, hasIndent := blocks[4]["indent"]
		assert.False(t, hasIndent, "root-append lands at document level 0")
		assert.Equal(t, float64(1), blocks[5]["indent"], "payload indent stays relative to the insertion level")
	})

	t.Run("insert_blocks with no anchor gives an empty object its first content", func(t *testing.T) {
		// given: zero blocks — nothing is addressable, so anchored targeting
		// cannot work and PUT used to be the only way in (the corruption vector)
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editEmptyDoc), "headB")

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","blocks":[{"type":"heading_1","text":"First"},{"type":"paragraph","text":"body"}]}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 2}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"First", "body"}, blockTexts(blocks))
	})

	// §8.32: `position` with no targeting field was a guaranteed 400, and it
	// is the shape gemma4:e2b produced on 20 payloads — 10 of 10 in each of
	// the two cases that reach for it (add a section at the end, copy this
	// block as new content). The published description ("with inside only")
	// reads as "last is the default, so naming it is harmless". It now names
	// an end of the DOCUMENT, which is both the obvious intent and the only
	// expression of "insert at the beginning" that needs no prior read.
	t.Run("insert_blocks position last with no target appends at the document end", func(t *testing.T) {
		// given — the exact payload shape the probe recorded
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","markdown":"## Risks","position":"last"}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 1}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "parent", "child", "the Q3 report and Q3 plan", "Risks"}, blockTexts(blocks))
	})

	t.Run("insert_blocks position first with no target inserts at the document start", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when: the direction that used to require reading the document first
		// just to learn the id of the block to sit before
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","position":"first","blocks":[{"type":"heading_2","text":"Summary"},{"relative_indent":1,"type":"paragraph","text":"note"}]}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 2}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Summary", "note", "Section", "parent", "child", "the Q3 report and Q3 plan"}, blockTexts(blocks))
		_, hasIndent := blocks[0]["indent"]
		assert.False(t, hasIndent, "root-first lands at document level 0")
		assert.Equal(t, float64(1), blocks[1]["indent"], "payload indent stays relative to the insertion level")
	})

	t.Run("insert_blocks position first keeps the structural header above it", func(t *testing.T) {
		// given: a real page's state root holds the header (title, description
		// — SPEC §7 keeps it OUT of the served document) as its FIRST child, so
		// prepending at the state root would land the block above the title
		fx := newV2Fixture(t)
		captured := fx.expectMutateHeader(editRead(t, editBaseDoc), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","position":"first","blocks":[{"type":"paragraph","text":"top"}]}`), "", false, true)

		// then
		require.NoError(t, err)
		st := *captured
		require.NotNil(t, st)
		assert.Equal(t, template.HeaderLayoutId, st.Pick(st.RootId()).Model().ChildrenIds[0],
			"the header stays the first child of the state root")
		assert.Equal(t, []string{"top", "Section", "parent", "child", "the Q3 report and Q3 plan"},
			blockTexts(docBlocks(stateDoc(t, st))), "and the block is first in the document")
	})

	t.Run("insert_blocks position first on an empty object is the same slot as last", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editEmptyDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","position":"first","blocks":[{"type":"paragraph","text":"only"}]}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 1}, result.DiffStats)
		assert.Equal(t, []string{"only"}, blockTexts(docBlocks(stateDoc(t, *captured))))
	})

	t.Run("insert_blocks position with no target still rejects a value outside the enum", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","position":"middle","blocks":[{"type":"paragraph","text":"x"}]}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, "invalid position", apiErr.Message)
		assert.Equal(t, "ops[0].position", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "first, last")
	})

	t.Run("insert_blocks position alongside after is still refused", func(t *testing.T) {
		// the anchor already names the slot — this one is unchanged
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","after":"blockHeading1","position":"first","blocks":[{"type":"paragraph","text":"x"}]}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, "position only applies to inside")
		assert.Equal(t, "ops[0].position", apiErr.Issues[0].Path)
	})

	t.Run("move_block position first with no target moves the block to the document start", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"move_block","id":"blockParent1","position":"first"}`), "", false, true)

		require.NoError(t, err)
		// every reordered block counts as moved (the documented diff rule)
		assert.Equal(t, v2model.DiffStats{BlocksMoved: 3}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"parent", "child", "Section", "the Q3 report and Q3 plan"}, blockTexts(blocks))
		assert.Equal(t, float64(1), blocks[1]["indent"], "the subtree rides along")
	})

	t.Run("move_block position first on the block already first keeps the order", func(t *testing.T) {
		// the moved subtree cannot anchor itself (InsertTo refuses its own
		// target) — the anchor search skips it, so the op succeeds where it
		// would otherwise have appended the block to the END
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"move_block","id":"blockHeading1","position":"first"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, []string{"Section", "parent", "child", "the Q3 report and Q3 plan"},
			blockTexts(docBlocks(stateDoc(t, *captured))))
	})

	t.Run("move_block position first when the moved subtree is the whole document", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editSoleParentDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"move_block","id":"blockParent1","position":"first"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, []string{"parent", "child"}, blockTexts(docBlocks(stateDoc(t, *captured))))
	})

	t.Run("insert_blocks markdown payload is parsed into blocks (the authoring channel)", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when: markdown instead of blocks — same targeting, same pipeline
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","after":"blockHeading1","markdown":"- [ ] todo\n  - sub item"}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 2}, result.DiffStats)
		require.Len(t, result.CreatedBlocks, 2)
		assert.Len(t, result.CreatedBlocks["ops[0].markdown[0]"], 5, "compact IDs are keyed by parsed position under markdown[j]")
		assert.Len(t, result.CreatedBlocks["ops[0].markdown[1]"], 5)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "todo", "sub item", "parent", "child", "the Q3 report and Q3 plan"}, blockTexts(blocks))
		assert.Equal(t, "checkbox", blocks[1]["type"], "markdown checkbox syntax maps to a checkbox block")
		assert.Equal(t, float64(1), blocks[2]["indent"], "markdown indentation nests")
	})

	t.Run("insert_blocks markdown root-append works on an empty object", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editEmptyDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","markdown":"# First\n\nbody"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 2}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"First", "body"}, blockTexts(blocks))
		assert.Equal(t, "heading_1", blocks[0]["type"])
	})

	t.Run("insert_blocks with both blocks and markdown is ambiguous", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","after":"blockHeading1","blocks":[{"type":"paragraph","text":"x"}],"markdown":"y"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Equal(t, "provide blocks or markdown, not both", apiErr.Message)
	})

	t.Run("insert_blocks with neither blocks nor markdown is rejected", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","after":"blockHeading1"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, "insert_blocks needs a payload", apiErr.Message)
		assert.Contains(t, apiErr.Issues[0].Message, "markdown (parsed server-side)")
	})

	t.Run("insert_blocks blank markdown is rejected with a path", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","after":"blockHeading1","markdown":"  \n\n"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, "markdown produced no blocks", apiErr.Message)
		assert.Equal(t, "ops[0].markdown", apiErr.Issues[0].Path)
	})

	t.Run("insert_blocks markdown over the block cap is rejected with the limit", func(t *testing.T) {
		// the markdown channel is byte-bounded, but 3 bytes encode one block —
		// the parsed run must share the blocks channel's 256 cap
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		md := strings.Repeat(`- x\n`, v2MaxMarkdownBlocksPerOp+1)
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(fmt.Sprintf(`{"op":"insert_blocks","after":"blockHeading1","markdown":"%s"}`, md)), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, "markdown produced too many blocks", apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].markdown", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "256")
		assert.Contains(t, apiErr.Issues[0].Message, "split the content")
	})

	t.Run("move_block with no anchor moves the subtree to the end", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"move_block","id":"blockParent1"}`), "", false, true)

		require.NoError(t, err)
		// both reordered siblings count as moved (the documented diff rule)
		assert.Equal(t, v2model.DiffStats{BlocksMoved: 2}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "the Q3 report and Q3 plan", "parent", "child"}, blockTexts(blocks))
		assert.Equal(t, float64(1), blocks[3]["indent"], "the subtree rides along")
	})

	t.Run("insert_blocks inside a leaf block is rejected", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editTableDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","inside":"tblOne1","blocks":[{"type":"paragraph","text":"x"}]}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, `"table" blocks cannot have children`)
		// a FORMAT leaf, and the reason has to say so: a table can never be a
		// parent anywhere, so scoping the refusal to "an API edit" would
		// invent a rule this surface does not own
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, `"table" can never be a parent`, apiErr.Issues[0].Message)
		assert.Contains(t, apiErr.Issues[0].Hint, "after or before")
	})

	t.Run("the repair the leaf refusal names actually works", func(t *testing.T) {
		// the hint sends the caller to after/before, so that has to resolve
		// past a leaf anchor — otherwise the refusal costs a turn and then
		// costs another (§8.51)
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editTableDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","after":"tblOne1","blocks":[{"type":"paragraph","text":"sibling"}]}`), "", false, true)

		require.NoError(t, err)
		assert.Contains(t, blockTexts(docBlocks(stateDoc(t, *captured))), "sibling")
	})

	t.Run("image containment is rejected consistently for insert move and update", func(t *testing.T) {
		tests := []struct {
			name        string
			op          string
			wantMessage string
			wantPath    string
			wantIssue   string
		}{
			{
				name:        "insert inside image",
				op:          `{"op":"insert_blocks","inside":"leaf-image","blocks":[{"type":"paragraph","text":"x"}]}`,
				wantMessage: `cannot target inside block "leaf-image" — "image" blocks cannot have children`,
				wantPath:    "ops[0].inside",
				wantIssue:   `"image" is a leaf in the editor, so a new API edit will not nest content under one`,
			},
			{
				name:        "move inside image",
				op:          `{"op":"move_block","id":"leaf-movable","inside":"leaf-image","position":"last"}`,
				wantMessage: `cannot target inside block "leaf-image" — "image" blocks cannot have children`,
				wantPath:    "ops[0].inside",
				wantIssue:   `"image" is a leaf in the editor, so a new API edit will not nest content under one`,
			},
			{
				name:        "change parent to image",
				op:          `{"op":"update_block","id":"leaf-parent","set":{"type":"image"}}`,
				wantMessage: `cannot change block "leaf-parent" to "image" — it has 1 descendant block; "image" blocks cannot have children`,
				wantPath:    "ops[0].set.type",
				wantIssue:   "move or delete the descendants first, or use replace_subtree",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				fx := newV2Fixture(t)
				fx.expectMutate(editRead(t, editImageContainmentDoc))

				_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(tc.op), "", false, true)

				apiErr := v2Err(t, err)
				assert.Equal(t, tc.wantMessage, apiErr.Message)
				require.Len(t, apiErr.Issues, 1)
				assert.Equal(t, tc.wantPath, apiErr.Issues[0].Path)
				assert.Equal(t, tc.wantIssue, apiErr.Issues[0].Message)
			})
		}
	})

	t.Run("file containment policy preserves legacy edges but rejects every new descendant path", func(t *testing.T) {
		t.Run("same image type preserves an existing legacy descendant", func(t *testing.T) {
			fx := newV2Fixture(t)
			captured := fx.expectMutate(editRead(t, editLegacyImageDescendantDoc), "headB")

			result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
				patchBody(`{"op":"update_block","id":"legacy-image","set":{"type":"image"}}`), "", false, true)

			require.NoError(t, err)
			assert.Equal(t, v2model.DiffStats{}, result.DiffStats)
			blocks := docBlocks(stateDoc(t, *captured))
			require.Len(t, blocks, 3)
			assert.Equal(t, "legacy-child", blocks[1]["id"])
			assert.Equal(t, float64(1), blocks[1]["indent"])
		})

		t.Run("changing a legacy image parent to a non-file leaf is rejected", func(t *testing.T) {
			fx := newV2Fixture(t)
			fx.expectMutate(editRead(t, editLegacyImageDescendantDoc))

			_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
				patchBody(`{"op":"update_block","id":"legacy-image","set":{"type":"table"}}`), "", false, true)

			apiErr := v2Err(t, err)
			assert.Contains(t, apiErr.Message, `cannot change block "legacy-image" to "table"`)
			require.Len(t, apiErr.Issues, 1)
			assert.Equal(t, "ops[0].set.type", apiErr.Issues[0].Path)
		})

		tests := []struct {
			name     string
			doc      string
			op       string
			wantPath string
		}{
			{
				name:     "nested insert payload",
				doc:      editEmptyDoc,
				op:       `{"op":"insert_blocks","blocks":[{"type":"image"},{"relative_indent":1,"type":"paragraph","text":"new child"}]}`,
				wantPath: "ops[0].blocks[1]",
			},
			{
				name:     "insert after a legacy child",
				doc:      editLegacyImageDescendantDoc,
				op:       `{"op":"insert_blocks","after":"legacy-child","blocks":[{"type":"paragraph","text":"new child"}]}`,
				wantPath: "ops[0].blocks[0]",
			},
			{
				name:     "move after a legacy child",
				doc:      editLegacyImageDescendantDoc,
				op:       `{"op":"move_block","id":"legacy-movable","after":"legacy-child"}`,
				wantPath: "ops[0]",
			},
			{
				name:     "nested table cell value",
				doc:      editTableDoc,
				op:       `{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colB","value":[{"type":"image"},{"indent":1,"type":"paragraph","text":"new child"}]}`,
				wantPath: "ops[0].value[1]",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				fx := newV2Fixture(t)
				fx.expectMutate(editRead(t, tc.doc))

				_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(tc.op), "", false, true)

				apiErr := v2Err(t, err)
				assert.Equal(t, v2InvalidDocMessage, apiErr.Message)
				require.Len(t, apiErr.Issues, 1)
				assert.Equal(t, tc.wantPath, apiErr.Issues[0].Path)
				assert.Contains(t, apiErr.Issues[0].Message, "new descendant")
				assert.Contains(t, apiErr.Issues[0].Message, "image block")
			})
		}
	})

	t.Run("a payload block's absolute indent is refused, naming relative_indent", func(t *testing.T) {
		// a read's indent is the depth from the root; copied into a run it
		// placed the block one level too deep (eval MCP-15, every run)
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","after":"blockParent1","blocks":[{"indent":1,"type":"paragraph","text":"a"}]}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].blocks[0].indent", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "in a payload the depth is relative_indent")
	})

	t.Run("payload monotonicity violation names both indents", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_subtree","id":"blockParent1","blocks":[{"type":"paragraph","text":"a"},{"relative_indent":2,"type":"paragraph","text":"b"}]}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, "monotonic")
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].blocks[1].relative_indent", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "relative_indent 2 follows relative_indent 0")
	})

	t.Run("replace_subtree swaps block and descendants", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_subtree","id":"blockParent1","blocks":[{"type":"bulleted_list_item","text":"a"},{"relative_indent":1,"type":"paragraph","text":"b"}]}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksAdded: 2, BlocksRemoved: 2}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "a", "b", "the Q3 report and Q3 plan"}, blockTexts(blocks))
	})

	t.Run("update_block retypes a block keeping id, position and descendants", func(t *testing.T) {
		// migrated from replaceBlock (folded into update_block, v0.3.5)
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","id":"blockParent1","set":{"type":"quote","text":"new **text**"}}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksChanged: 1}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, "quote", blocks[1]["type"])
		assert.Equal(t, "blockParent1", blocks[1]["id"])
		assert.Equal(t, "new **text**", blocks[1]["text"])
		assert.Equal(t, "child", blocks[2]["text"], "descendants are kept")
		assert.Equal(t, float64(1), blocks[2]["indent"])
	})

	t.Run("update_block null clears a field, unnamed fields stay", func(t *testing.T) {
		// the merge-with-null-clears semantics that made replaceBlock redundant
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","id":"blockSibling2","set":{"text":null}}`), "", false, true)

		require.NoError(t, err)
		blocks := docBlocks(stateDoc(t, *captured))
		text, _ := blocks[3]["text"].(string)
		assert.Empty(t, text, "explicit null clears the text")
		assert.Equal(t, "paragraph", blocks[3]["type"], "unnamed fields survive the merge")
	})

	t.Run("update_block to a leaf type with descendants names the count", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","id":"blockParent1","set":{"type":"divider"}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, `cannot change block "blockParent1" to "divider"`)
		assert.Contains(t, apiErr.Message, "1 descendant block")
	})

	t.Run("move_block inside moves the subtree and reindents", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"move_block","id":"blockSibling2","inside":"blockParent1","position":"last"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksMoved: 1}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "parent", "child", "the Q3 report and Q3 plan"}, blockTexts(blocks))
		assert.Equal(t, float64(1), blocks[3]["indent"], "moved under the parent")
	})

	t.Run("move_block refuses to orphan a column at the document root", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editTwoColumnLayoutDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"move_block","id":"colLeft1","position":"last"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2InvalidDocMessage, apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Regexp(t, `^(?:ops\[0\]\.id|/blocks/\d+)$`, apiErr.Issues[0].Path)
		assert.Regexp(t, `(?i)column.*row`, apiErr.Issues[0].Message)
	})

	t.Run("move_block into its own subtree is a cycle", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"move_block","id":"blockParent1","inside":"blockChild1"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, "inside its own subtree")
	})

	t.Run("delete_block without recursive names the descendant count", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"blockParent1"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, `block "blockParent1" has 1 descendant block`)
		assert.Contains(t, apiErr.Message, `"recursive": true`)
	})

	t.Run("delete_block recursive removes the subtree", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"blockParent1","recursive":true}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksRemoved: 2}, result.DiffStats)
		assert.Equal(t, []string{"Section", "the Q3 report and Q3 plan"}, blockTexts(docBlocks(stateDoc(t, *captured))))
	})

	t.Run("replace_text no match steers to exact copy", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","id":"blockSibling2","find":"Q5","replace":"Q6"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, `no match found for "Q5" in block "blockSibling2"`)
	})

	t.Run("replace_text multiple matches asks for more context", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","id":"blockSibling2","find":"Q3","replace":"Q4"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, "found 2 matches")
		assert.Contains(t, apiErr.Message, "provide more context")
		assert.Contains(t, apiErr.Message, `"replace_all": true`)
	})

	t.Run("replace_text unique match replaces once", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","id":"blockSibling2","find":"Q3 report","replace":"Q4 report"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksChanged: 1}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, "the Q4 report and Q3 plan", blocks[3]["text"])
	})

	t.Run("replace_text replace_all replaces every match", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","id":"blockSibling2","find":"Q3","replace":"Q4","replace_all":true}`), "", false, true)

		require.NoError(t, err)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, "the Q4 report and Q4 plan", blocks[3]["text"])
	})

	t.Run("replace_text keeps markup-shaped replacements literal inside existing marks", func(t *testing.T) {
		fx := newV2Fixture(t)
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[`+
			`{"id":"star1","type":"paragraph","text":"**the cat sat**"},`+
			`{"id":"italic1","type":"paragraph","text":"**the moon sat**"},`+
			`{"id":"mention1","type":"paragraph","text":"**the guest sat**"},`+
			`{"id":"control1","type":"paragraph","text":"**unchanged**"}]}`)
		captured := fx.expectMutate(read, "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"replace_text","id":"star1","find":"cat","replace":"a*b"}`,
			`{"op":"replace_text","id":"italic1","find":"moon","replace":"*star*"}`,
			`{"op":"replace_text","id":"mention1","find":"guest","replace":"<mention object_id=\"obj1\">Roman</mention>"}`,
		), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksChanged: 3}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{
			`**the a\*b sat**`,
			`**the \*star\* sat**`,
			`**the \<mention object_id="obj1">Roman\</mention> sat**`,
			`**unchanged**`,
		}, blockTexts(blocks))
	})

	t.Run("replace_text preserves marked boundaries for a lone delimiter and empty text", func(t *testing.T) {
		fx := newV2Fixture(t)
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[`+
			`{"id":"star1","type":"paragraph","text":"**cat**"},`+
			`{"id":"empty1","type":"paragraph","text":"**cat**"},`+
			`{"id":"middle1","type":"paragraph","text":"**before cat after**"}]}`)
		captured := fx.expectMutate(read, "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"replace_text","id":"star1","find":"cat","replace":"*"}`,
			`{"op":"replace_text","id":"empty1","find":"cat","replace":""}`,
			`{"op":"replace_text","id":"middle1","find":"cat","replace":""}`,
		), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksChanged: 3}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{`**\***`, "", `**before  after**`}, blockTexts(blocks))
	})

	t.Run("replace_text rejects a match confined to inline-markup metadata", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[`+
			`{"id":"mention1","type":"paragraph","text":"<mention object_id=\"obj1\">Roman</mention>"}]}`))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","id":"mention1","find":"obj1","replace":"obj2"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, "find selects inline-markup metadata rather than replaceable text", apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].find", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "not tag attributes or link destinations")
	})

	t.Run("replace_text refuses dense output expansion before allocation", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[`+
			`{"id":"dense1","type":"code","text":"aaaaaaaaaaaaaaaaa"}]}`))
		replacement := strings.Repeat("x", 65536)

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(fmt.Sprintf(`{"op":"replace_text","id":"dense1","find":"a","replace":%q,"replace_all":true}`, replacement)), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, "replacement would make block text too long", apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].replace", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "1114112 UTF-16 units")
		assert.Contains(t, apiErr.Issues[0].Message, "1048576")
	})

	// ---- find-as-locator (Wave 2.1a, §8.43): id omitted, find locates ----

	t.Run("locator: omitted id resolves the one block containing find", func(t *testing.T) {
		// the fixture has FOUR blocks and the snippet lives in the LAST one —
		// a resolver that guessed the first block (or any fixed index) would
		// either error or edit the wrong text, and the full-texts assertion
		// would show it
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")
		want := v2model.DiffStats{BlocksChanged: 1}

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","find":"Q3 report","replace":"Q4 report"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, want, result.DiffStats)
		assert.Equal(t, []string{"Section", "parent", "child", "the Q4 report and Q3 plan"},
			blockTexts(docBlocks(stateDoc(t, *captured))), "the edit lands on the located block and nowhere else")
	})

	t.Run("locator: zero matches is a 404 steering to the outline read", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","find":"Q9","replace":"Q4"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Equal(t, v2model.CodeNotFound, apiErr.Code)
		assert.Contains(t, apiErr.Message, `no block contains "Q9"`)
		assert.Contains(t, apiErr.Message, "copy the find text exactly, including inline markup")
		assert.Contains(t, apiErr.Message, "markdown source", "the snippet may have missed only because of markup")
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].find", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "?outline=true")
	})

	t.Run("locator: several matching blocks refuse and list the candidates", func(t *testing.T) {
		// twin fixture: two blocks carry IDENTICAL text, so a guessed first
		// match would succeed here — the test demands the refusal instead,
		// with both blocks named for the retry
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editTwinDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","find":"Budget: TBD","replace":"Budget: $40k"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, `"Budget: TBD" appears in 2 blocks`)
		assert.Contains(t, apiErr.Message, "retry with id naming one of")
		assert.Contains(t, apiErr.Message, "block budgetPlan1 (paragraph)")
		assert.Contains(t, apiErr.Message, "block budgetExec1 (paragraph)")
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].find", apiErr.Issues[0].Path)
		assert.Nil(t, *captured, "a refusal never writes")
	})

	t.Run("locator: several occurrences within the ONE matching block get the more-context refusal, not ambiguity", func(t *testing.T) {
		// "Q3" appears twice in blockSibling2 and nowhere else — a fixture
		// where the snippet appears once per block could not tell this class
		// (within-block multiplicity, replace_all's territory) apart from the
		// several-blocks ambiguity above
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","find":"Q3","replace":"Q4"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code, "within-block multiplicity is not ambiguous_input")
		assert.Contains(t, apiErr.Message, `found 2 matches for "Q3" in block "blockSibling2"`,
			"the refusal names the RESOLVED block — a valid retry value")
		assert.Contains(t, apiErr.Message, "provide more context")
		assert.Contains(t, apiErr.Message, `"replace_all": true`)
	})

	t.Run("locator: replace_all resolves the block and replaces within it", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","find":"Q3","replace":"Q4","replace_all":true}`), "", false, true)

		require.NoError(t, err)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, "the Q4 report and Q4 plan", blocks[3]["text"])
	})

	t.Run("locator: replace_all never widens the locator across blocks", func(t *testing.T) {
		// replace_all licenses every occurrence WITHIN the one matched block
		// (§5.3); on the twin fixture the locator still refuses
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editTwinDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","find":"Budget: TBD","replace":"Budget: $40k","replace_all":true}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Nil(t, *captured, "a refusal never writes")
	})

	t.Run("locator mid-batch: op i resolves against op i-1's edits (in-place view path)", func(t *testing.T) {
		// op 0 (itself a locator op, so the view is maintained in place — M7)
		// INTRODUCES the only occurrence of "needle"; op 1 locates by it. A
		// single-op test cannot catch mid-batch staleness: against the
		// pre-batch document op 1 has zero matches and the batch would refuse.
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"replace_text","find":"child","replace":"a needle appears"}`,
			`{"op":"replace_text","find":"needle","replace":"pin"}`,
		), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, []string{"Section", "parent", "a pin appears", "the Q3 report and Q3 plan"},
			blockTexts(docBlocks(stateDoc(t, *captured))))
	})

	t.Run("locator mid-batch: an earlier op's edit makes a later locator ambiguous — refuse, never the stale unique match", func(t *testing.T) {
		// op 0 (a view-REBUILDING op, the other freshness path) writes "child"
		// into a second block. Against the pre-batch document op 1's find is
		// unique — so a resolver reading a stale view would silently edit
		// blockChild1; the fresh view demands the ambiguity refusal naming
		// both blocks. This is the silent-wrong-match failure the design
		// exists to prevent, pinned in the direction that hurts.
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"update_block","id":"blockParent1","set":{"text":"child of mine"}}`,
			`{"op":"replace_text","find":"child","replace":"kid"}`,
		), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, "appears in 2 blocks")
		assert.Contains(t, apiErr.Message, "blockParent1")
		assert.Contains(t, apiErr.Message, "blockChild1")
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[1].find", apiErr.Issues[0].Path, "the failing op is the one addressed")
		assert.Nil(t, *captured, "the whole batch refuses — nothing is committed")
	})

	t.Run("locator: a dry run resolves identically and commits nothing (C9)", func(t *testing.T) {
		// no mutator expectation is wired at all — the dry run must never
		// reach it; resolution runs at apply time on the private state
		fx := newV2Fixture(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil)

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","find":"Q3 report","replace":"Q4 report"}`), "", true, true)

		require.NoError(t, err)
		assert.True(t, result.DryRun)
		assert.Equal(t, v2model.DiffStats{BlocksChanged: 1}, result.DiffStats)
	})

	// ---- match-as-locator (Wave 2.1b, §8.45): the id alternative on
	// update_block and delete_block ----

	t.Run("match: update_block toggles the one checkbox the text names", func(t *testing.T) {
		// §5.1's own case. The fixture holds THREE checkboxes in two
		// sections: a resolver that guessed a fixed index would check the
		// wrong box, and the whole checked vector says which one moved
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editChecklistDoc), "headB")
		want := v2model.DiffStats{BlocksChanged: 1}

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","match":"Draft timeline","set":{"checked":true}}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, want, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []bool{false, true, false, false, false}, blockChecked(blocks))
		assert.Equal(t, []string{"Planning", "Draft timeline", "Budget review", "Execution", "Ship the release"},
			blockTexts(blocks), "merge semantics: the located block keeps its text")
		assert.Equal(t, "taskDraft1", blocks[1]["id"], "and its id")
	})

	t.Run("match: several matching blocks refuse and list the candidates", func(t *testing.T) {
		// twin fixture: two blocks carry IDENTICAL text, so a resolver that
		// took the first match would sail through — the refusal is the test
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editTwinDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","match":"Budget: TBD","set":{"text":"Budget: $40k"}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, `"Budget: TBD" appears in 2 blocks`)
		assert.Contains(t, apiErr.Message, "block budgetPlan1 (paragraph)")
		assert.Contains(t, apiErr.Message, "block budgetExec1 (paragraph)")
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].match", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "add surrounding text to match",
			"the repair names the caller's own field")
		assert.Nil(t, *captured, "a refusal never writes")
	})

	t.Run("match: zero matches is a 404 steering to the outline read", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editChecklistDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","match":"Draft agenda","set":{"checked":true}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Contains(t, apiErr.Message, `no block contains "Draft agenda"`)
		assert.Contains(t, apiErr.Message, "copy the match text exactly")
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].match", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "?outline=true")
	})

	t.Run("match: repeats within the one matched block are not a refusal", func(t *testing.T) {
		// "Q3" occurs twice in blockSibling2 and nowhere else. For
		// replace_text that is the more-context refusal (it has to splice ONE
		// occurrence); update_block addresses the BLOCK, which the text
		// identifies perfectly well — a fixture where the snippet appeared
		// once per block could not tell the two classes apart
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","match":"Q3","set":{"color":"red"}}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksChanged: 1}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, "red", blocks[3]["color"])
		assert.Equal(t, "the Q3 report and Q3 plan", blocks[3]["text"], "the text is untouched")
	})

	t.Run("match: id and match together are refused, never ranked", func(t *testing.T) {
		// silent precedence is the failure shape this surface removes: with
		// one winning, the other field is inert and the caller cannot tell
		// which block was addressed
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editChecklistDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","id":"taskShip1","match":"Draft timeline","set":{"checked":true}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, "id or match, not both")
		assert.Contains(t, apiErr.Message, "update_block")
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0]", apiErr.Issues[0].Path)
		assert.Nil(t, *captured, "neither channel wins — nothing is written")
	})

	t.Run("match: neither id nor match names both channels", func(t *testing.T) {
		// before 2.1b an id-less update_block resolved the empty string and
		// reported `block "" not found` — a 404 naming nothing
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editChecklistDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","set":{"checked":true}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		assert.Contains(t, apiErr.Message, "update_block needs a block to address")
		assert.NotContains(t, apiErr.Message, `block "" not found`)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, "give id")
		assert.Contains(t, apiErr.Issues[0].Message, "or match")
	})

	t.Run("match: an op may match the very text it rewrites", func(t *testing.T) {
		// resolution runs before the merge — the only coherent order, and
		// what makes a match-then-rename expressible at all
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_block","match":"parent","set":{"text":"renamed parent"}}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, []string{"Section", "renamed parent", "child", "the Q3 report and Q3 plan"},
			blockTexts(docBlocks(stateDoc(t, *captured))))
	})

	t.Run("match mid-batch: op i matches the text op i-1 WROTE", func(t *testing.T) {
		// op 0 renames a block; op 1 matches the NEW text. Against the
		// pre-batch document op 1 has zero matches, so a stale view 404s the
		// batch — a single-op test cannot see this at all
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"update_block","match":"child","set":{"text":"renamed leaf"}}`,
			`{"op":"update_block","match":"renamed leaf","set":{"color":"red"}}`,
		), "", false, true)

		require.NoError(t, err)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, []string{"Section", "parent", "renamed leaf", "the Q3 report and Q3 plan"}, blockTexts(blocks))
		assert.Equal(t, "red", blocks[2]["color"], "both ops landed on the same block")
	})

	t.Run("match mid-batch: the text op i-1 OVERWROTE stops resolving", func(t *testing.T) {
		// the same freshness, in the direction that must fail: op 0 rewrote
		// "child" away, so op 1's match names text no block carries any more.
		// A stale view would resolve it and edit a block whose content the
		// batch already replaced
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"update_block","match":"child","set":{"text":"renamed leaf"}}`,
			`{"op":"update_block","match":"child","set":{"color":"red"}}`,
		), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeNotFound, apiErr.Code)
		assert.Contains(t, apiErr.Message, `no block contains "child"`)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[1].match", apiErr.Issues[0].Path, "the failing op is the one addressed")
		assert.Nil(t, *captured, "the whole batch refuses — op 0 is not committed either")
	})

	t.Run("match: delete_block removes the one block the text names", func(t *testing.T) {
		// four blocks, and the remaining texts are asserted whole — deleting
		// the wrong one is visible either way
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","match":"child"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksRemoved: 1}, result.DiffStats)
		assert.Equal(t, []string{"Section", "parent", "the Q3 report and Q3 plan"},
			blockTexts(docBlocks(stateDoc(t, *captured))))
	})

	t.Run("match: a located parent still demands recursive, naming the RESOLVED id", func(t *testing.T) {
		// the caller never sent an id, so the guard cannot name one back —
		// `block ""` would be a retry value that resolves to nothing. The
		// resolved full id always resolves
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","match":"parent"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, `block "blockParent1" has 1 descendant block`)
		assert.Contains(t, apiErr.Message, `"recursive": true`)
		assert.NotContains(t, apiErr.Message, `block ""`)
		assert.Nil(t, *captured, "the guard refuses before anything is unlinked")
	})

	t.Run("match: a located parent with recursive deletes the whole subtree", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","match":"parent","recursive":true}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksRemoved: 2}, result.DiffStats,
			"the receipt counts the subtree, exactly as it does for an id")
		assert.Equal(t, []string{"Section", "the Q3 report and Q3 plan"},
			blockTexts(docBlocks(stateDoc(t, *captured))))
	})

	t.Run("match: an ambiguous delete refuses, and its candidate list is a usable retry", func(t *testing.T) {
		// the destructive half of the one-match rule: on the twin fixture a
		// guess would delete a coin-flip block. The candidates must not just
		// be printed — the second PATCH replays one of them verbatim and must
		// land on that exact block
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editTwinDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","match":"Budget: TBD"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, "retry with id naming one of")
		assert.Contains(t, apiErr.Message, "block budgetExec1 (paragraph)")
		assert.Nil(t, *captured, "nothing is deleted while the address is ambiguous")

		// when: the caller retries with a listed candidate
		retry := newV2Fixture(t)
		retried := retry.expectMutate(editRead(t, editTwinDoc), "headB")

		result, err := retry.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"budgetExec1"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksRemoved: 1}, result.DiffStats)
		assert.Equal(t, []string{"Planning", "Budget: TBD", "Execution"},
			blockTexts(docBlocks(stateDoc(t, *retried))), "the listed candidate deleted the block it named")
	})

	t.Run("match mid-batch: an earlier op makes a DELETE locator ambiguous — refuse, never the stale unique match", func(t *testing.T) {
		// the failure this slice exists to prevent, at its worst: against the
		// pre-batch document "child" is unique, so a stale view would delete
		// blockChild1 silently. Op 0 writes the same word into a second block
		// — the fresh view must refuse and name both
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"update_block","id":"blockParent1","set":{"text":"child of mine"}}`,
			`{"op":"delete_block","match":"child"}`,
		), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, "appears in 2 blocks")
		assert.Contains(t, apiErr.Message, "blockParent1")
		assert.Contains(t, apiErr.Message, "blockChild1")
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[1].match", apiErr.Issues[0].Path)
		assert.Nil(t, *captured, "the whole batch refuses — nothing is deleted")
	})

	t.Run("match: delete_block refuses id and match together before deleting anything", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"blockChild1","match":"Section"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, "id or match, not both")
		assert.Contains(t, apiErr.Message, "delete_block")
		assert.Nil(t, *captured)
	})

	t.Run("match: delete_block with neither channel names both", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","recursive":true}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		assert.Contains(t, apiErr.Message, "delete_block needs a block to address")
	})

	t.Run("match: a dry run resolves identically and commits nothing (C9)", func(t *testing.T) {
		// no mutator expectation is wired at all — the dry run must never
		// reach it; resolution runs at apply time on the private state
		fx := newV2Fixture(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil)

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","match":"parent","recursive":true}`), "", true, true)

		require.NoError(t, err)
		assert.True(t, result.DryRun)
		assert.Equal(t, v2model.DiffStats{BlocksRemoved: 2}, result.DiffStats)
	})

	t.Run("set_cell writes one cell", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editTableDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colB","value":"done"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksChanged: 1}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		rows := blocks[0]["rows"].([]any)
		cells := rows[1].(map[string]any)["cells"].([]any)
		assert.Equal(t, []any{"Export", "done"}, cells)
	})

	t.Run("set_cell keeps the table's wrapper block ids (A′3)", func(t *testing.T) {
		// the format does not carry the column/row layout wrappers, so the
		// importer mints fresh ids for them. Reusing the live ids keeps a cell
		// edit a cell edit — otherwise every table op replaces both wrappers
		// and re-parents every row and column, and concurrent edits on two
		// devices merge into a table with duplicated rows/columns.
		fx := newV2Fixture(t)
		read := editRead(t, editTableDoc)
		var liveWrappers []string
		for _, b := range read.Snapshot.Blocks {
			if b.Id == "tblOne1" {
				liveWrappers = append([]string(nil), b.ChildrenIds...)
			}
		}
		require.Len(t, liveWrappers, 2, "table has column and row wrappers")
		captured := fx.expectMutate(read, "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colB","value":"done"}`), "", false, true)

		require.NoError(t, err)
		table := (*captured).Pick("tblOne1")
		require.NotNil(t, table)
		assert.Equal(t, liveWrappers, table.Model().ChildrenIds,
			"the wrapper ids must survive a cell edit")
		for _, id := range liveWrappers {
			assert.NotNil(t, (*captured).Pick(id), "wrapper %s must still exist", id)
		}
	})

	t.Run("set_cell unknown row lists the rows", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editTableDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowZ","col":"colB","value":"x"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Contains(t, apiErr.Message, `row "rowZ" not found in table "tblOne1"`)
		// the ids arrive labeled with each row's first-cell text (2c): two
		// opaque ids alone gave a header-guessing caller no way forward
		assert.Contains(t, apiErr.Message, `rowH ("Name"), rowB ("Export")`)
	})

	t.Run("set_cell resolves the column by header text and the row by first-cell text", func(t *testing.T) {
		// column ids never relabel (every derived cell id shares their
		// suffix), so the header word a read shows is the reference a
		// caller naturally sends — case-insensitively
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editTableDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"export","col":"STATUS","value":"done"}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksChanged: 1}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		rows := blocks[0]["rows"].([]any)
		cells := rows[1].(map[string]any)["cells"].([]any)
		assert.Equal(t, []any{"Export", "done"}, cells)
	})

	t.Run("set_cell refuses a header text two columns share", func(t *testing.T) {
		// NEVER silently pick one of several — the ambiguity lists the
		// candidate ids so the retry can name one
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[`+
			`{"id":"tblOne1","type":"table",`+
			`"columns":[{"id":"colA"},{"id":"colB"}],`+
			`"rows":[{"id":"rowH","is_header":true,"cells":["Status","Status"]},{"id":"rowB","cells":["x","y"]}]}]}`))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"status","value":"done"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Contains(t, apiErr.Message, `column "status" matches the header text of more than one column in table "tblOne1"`)
		assert.Contains(t, apiErr.Message, `colA ("Status"), colB ("Status")`)
	})

	t.Run("set_cell unknown column names the headers in cell order", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editTableDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"Owner","value":"x"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Contains(t, apiErr.Message,
			`column "Owner" not found in table "tblOne1" — columns, in cell order: colA ("Name"), colB ("Status")`)
	})

	t.Run("set_cell with an invalid cell block fails post-op validation", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editTableDoc))

		// cells never carry ids (SPEC §6.1) — the R5 net catches it
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colB","value":{"id":"x1","type":"paragraph","text":"y"}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, "the ops would produce an invalid document — no op was applied", apiErr.Message)
		require.NotEmpty(t, apiErr.Issues)
	})

	t.Run("set_properties writes presence and unsets", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"name":"Renamed","done":true},"unset":["description"]}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{PropertiesChanged: 3}, result.DiffStats)
		doc := stateDoc(t, *captured)
		props := doc["properties"].(map[string]any)
		assert.Equal(t, "Renamed", props["name"])
		assert.Equal(t, true, props["done"])
		_, hasDescription := props["description"]
		assert.False(t, hasDescription)
	})

	t.Run("a rejected precondition creates no options (A′1)", func(t *testing.T) {
		// create-missing resolution must run only after the request is known
		// to be legitimate: prewarming first meant a stale If-Match (412), a
		// missing object (404) or a restricted object (403) still permanently
		// created every option the batch named.
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil)
		// no ObjectCreateRelationOption expectation and no mutator expectation:
		// reaching either fails the test

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"severity":["BrandNewOption"]}}`), `"deadbeef"`, false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusConflict, apiErr.Status)
		assert.Equal(t, v2model.CodeEtagMismatch, apiErr.Code)
	})

	// M5 (surface review): create-missing is irreversible and was unbounded.
	// The two halves below catch different requests — the bound stops a batch
	// that WOULD succeed, the ordering stops one that cannot.
	t.Run("M5: a failing op creates nothing, even though an earlier op named new options", func(t *testing.T) {
		// the reproducer: op 1 names an option, op 2 is a 404. Before M5 the
		// batch failed AND the option existed, permanently, with no delete
		// surface to undo it.
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil)
		// no ObjectCreateRelationOption expectation: creating anything fails
		// the test. No mutator expectation either — the batch must not commit.

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"severity":["BrandNewOption"]}}`,
				`{"op":"update_block","id":"doesNotExist","set":{"text":"hi"}}`), "", false, true)

		require.Error(t, err)
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status, "the batch fails on the bad block ref")
	})

	t.Run("M5: the set/unset conflict creates nothing", func(t *testing.T) {
		// the second reproducer: prewarm's skip list covered a key claimed by
		// both `add` and `set` but never read `unset`, so this created the
		// option and then 400ed. Validating the batch first covers the whole
		// family instead of one more special case.
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil)

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"severity":["BrandNewOption"]},"unset":["severity"]}`), "", false, true)

		require.Error(t, err)
	})

	t.Run("M5: a batch over the option cap is refused before any create", func(t *testing.T) {
		// this one WOULD apply cleanly — only the bound stops it. At the body
		// cap the same shape reaches ~10^6 permanent objects.
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil).Maybe()

		names := make([]string, 0, v2MaxCreatedOptionsPerPatch+1)
		for i := 0; i <= v2MaxCreatedOptionsPerPatch; i++ {
			names = append(names, fmt.Sprintf(`"Hallucinated-%d"`, i))
		}
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(fmt.Sprintf(`{"op":"set_properties","set":{"severity":[%s]}}`,
				strings.Join(names, ","))), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Message, "would create")
		assert.Contains(t, apiErr.Issues[0].Message, "severity")
		assert.Contains(t, apiErr.Issues[0].Hint, "permanent")
	})

	t.Run("M5: a batch at the cap still applies", func(t *testing.T) {
		// the bound must not break legitimate bulk tagging
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		read := editRead(t, editBaseDoc)
		fx.expectMutate(read, "headB")
		fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, req *pb.RpcObjectCreateRelationOptionRequest) *pb.RpcObjectCreateRelationOptionResponse {
				name := req.Details.GetFields()[bundle.RelationKeyName.String()].GetStringValue()
				return &pb.RpcObjectCreateRelationOptionResponse{
					ObjectId: "opt-" + name,
					Error:    &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL},
				}
			}).Times(v2MaxCreatedOptionsPerPatch)

		names := make([]string, 0, v2MaxCreatedOptionsPerPatch)
		for i := 0; i < v2MaxCreatedOptionsPerPatch; i++ {
			names = append(names, fmt.Sprintf(`"Bulk-%d"`, i))
		}
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(fmt.Sprintf(`{"op":"set_properties","set":{"severity":[%s]}}`,
				strings.Join(names, ","))), "", false, true)

		require.NoError(t, err)
		require.NotNil(t, result.Created)
		assert.Len(t, result.Created.Options, v2MaxCreatedOptionsPerPatch)
	})

	t.Run("dry run reports a created option once (C′2)", func(t *testing.T) {
		// prewarm and the op itself both resolve the same name; dry_run must
		// preview exactly what the real run reports
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil)

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"severity":["BrandNewOption"]}}`), "", true, true)

		require.NoError(t, err)
		require.NotNil(t, result.Created)
		assert.Len(t, result.Created.Options, 1, "the option is previewed once, not once per resolution")
		assert.Equal(t, "BrandNewOption", result.Created.Options[0].Name)
	})

	// M1 (surface review): the gate is per-op. Sets and collections carry
	// Restrictions_Blocks but NOT Restrictions_Details, so a blanket
	// per-request check made renaming a set — and every add_items, the only v2
	// route into an existing collection — permanently refuse.
	t.Run("M1: a blocks-restricted object still accepts a property edit", func(t *testing.T) {
		fx := newV2Fixture(t)
		read := editRead(t, editBaseDoc)
		read.BlocksRefused = blocksRefusedProduction()
		captured := fx.expectMutate(read, "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"name":"Renamed"}}`), "", false, true)

		// before M1 this returned the blocks refusal, so a set could never be
		// renamed through v2 even though nothing restricted its details
		require.NoError(t, err)
		require.NotNil(t, *captured, "the mutator must be reached")
		assert.Equal(t, "Renamed", (*captured).Details().GetString(bundle.RelationKeyName))
	})

	t.Run("C11: lossless internal-key legend warnings do not block a collection PATCH", func(t *testing.T) {
		fx := newV2Fixture(t)
		read := editRead(t, editCollectionDoc)
		read.Snapshot.Details.Fields[bundle.RelationKeyType.String()] = pbtypes.String("collection")
		read.Snapshot.Details.Fields[bundle.RelationKeyLastOpenedDate.String()] = pbtypes.Int64(1)
		read.Snapshot.Details.Fields[bundle.RelationKeyBacklinks.String()] = pbtypes.StringList([]string{"memberA"})
		captured := fx.expectMutate(read, "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"name":"Renamed"}}`), "", false, true)

		require.NoError(t, err)
		require.NotNil(t, *captured)
		assert.Equal(t, "Renamed", (*captured).CombinedDetails().GetString(bundle.RelationKeyName))
	})

	t.Run("C11: a lossless raw-date warning does not block PATCH", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("rel-due-date"),
			bundle.RelationKeyRelationKey:    domain.String("dueDate"),
			bundle.RelationKeyName:           domain.String("Due date"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_date)),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
		}})
		read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc","dueDate":253402300800},"blocks":[{"id":"blockOne1","type":"paragraph","text":"hi"}]}`)
		captured := fx.expectMutate(read, "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"name":"Renamed"}}`), "", false, true)

		require.NoError(t, err)
		require.NotNil(t, *captured)
		assert.Equal(t, "Renamed", (*captured).CombinedDetails().GetString(bundle.RelationKeyName))
		assert.Equal(t, float64(253402300800), (*captured).CombinedDetails().Get(domain.RelationKey("dueDate")).Float64())
	})

	t.Run("M1: the batch's needs carry only the axes its ops touch", func(t *testing.T) {
		fx := newV2Fixture(t)
		read := editRead(t, editBaseDoc)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()

		var got apicore.EditNeeds
		fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, "obj1", mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, spaceId, objectId string, needs apicore.EditNeeds, apply func(apicore.ObjectEdit) error) ([]string, error) {
				got = needs
				st, err := state.NewDocFromSnapshot(objectId, &pb.ChangeSnapshot{Data: read.Snapshot})
				if err != nil {
					return nil, err
				}
				if err := apply(apicore.ObjectEdit{SbType: read.SbType, Heads: read.Heads, State: st}); err != nil {
					return nil, err
				}
				return []string{"headB"}, nil
			})

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"name":"Renamed"}}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, apicore.EditNeeds{Details: true}, got,
			"a property-only batch must not demand the Blocks axis")
	})

	t.Run("a page archived after the initial read returns a restore hint", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(editRead(t, editEmptyDoc), nil)
		fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, "obj1", apicore.EditNeeds{Details: true}, mock.Anything).
			Return(nil, &apicore.ObjectArchivedError{SbType: model.SmartBlockType_Page})

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_layout_width","layout_width_percent":175}`), "", false, true)

		require.Equal(t, v2model.ObjectArchived(testSpaceId, "obj1", true, false), v2Err(t, err))
	})

	t.Run("previewing a width edit on a collection leaves its root unchanged", func(t *testing.T) {
		fx := newV2Fixture(t)
		read := editRead(t, editCollectionDoc)
		read.BlocksRefused = blocksRefusedProduction()
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil)

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_layout_width","layout_width_percent":175}`), "", true, true)

		require.NoError(t, err)
		require.True(t, result.DryRun)
		require.True(t, result.DiffStats.LayoutWidthChanged)
		require.NotContains(t, read.Snapshot.Blocks[0].Fields.GetFields(), "width")
	})

	t.Run("M1: a blocks-restricted object still refuses a block op, naming it", func(t *testing.T) {
		fx := newV2Fixture(t)
		read := editRead(t, editBaseDoc)
		read.BlocksRefused = blocksRefusedProduction()
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil)
		// no MutateObject expectation: reaching the mutator would fail the test

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"name":"Renamed"}}`,
				`{"op":"delete_block","id":"blockChild1"}`), "", false, true)

		// M2a: the refusal is PERMANENT, so it must be the C6 403 — not the
		// bare error RespondError turns into a retryable 500
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusForbidden, apiErr.Status)
		assert.Equal(t, v2model.CodeForbidden, apiErr.Code)
		assert.Contains(t, apiErr.Message, "cannot be edited")
		assert.Contains(t, apiErr.Message, "/ops/1", "the refusal must address the offending op, not the request")
	})

	t.Run("M2a: a restriction refusal from the in-lock re-check is a 403, not a read-shaped 500", func(t *testing.T) {
		// the adapter re-checks restrictions under the lock (and Apply checks
		// per-block restrictions) — a refusal surfacing from MutateObject must
		// classify like the pre-lock gate's, not fall through mapReadError
		fx := newV2Fixture(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil)
		fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, "obj1", mock.Anything, mock.Anything).
			Return(nil, blocksRefusedProduction())

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"blockChild1"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusForbidden, apiErr.Status)
		assert.Equal(t, v2model.CodeForbidden, apiErr.Code)
		assert.NotContains(t, apiErr.Message, "read object", "a refused write must not be dressed as a failed read")
	})

	t.Run("a restricted object is refused on the dry run too (C′3)", func(t *testing.T) {
		// the restriction verdict rides the read, so dry_run cannot report a
		// success the real edit would refuse
		fx := newV2Fixture(t)
		read := editRead(t, editBaseDoc)
		read.BlocksRefused = blocksRefusedProduction()
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil)

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"blockChild1"}`), "", true, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusForbidden, apiErr.Status, "the dry run reaches the same 403 the real edit would")
		assert.Contains(t, apiErr.Message, "cannot be edited")
	})

	t.Run("V3 row→column containment is enforced on the spliced result (B′1)", func(t *testing.T) {
		// a paragraph inside a row is legal as an isolated fragment — only the
		// whole document shows the violation, which is why the post-op validate
		// has to run
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editLayoutDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(
				`{"op":"set_properties","set":{"name":"Renamed"}}`,
				`{"op":"insert_blocks","inside":"rowOne1","blocks":[{"type":"paragraph","text":"x"}]}`,
			), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2InvalidDocMessage, apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[1].blocks[0]", apiErr.Issues[0].Path)
	})

	t.Run("a legal edit inside a column still passes (no false rejection)", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editLayoutDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","inside":"colOne1","blocks":[{"type":"paragraph","text":"added"}]}`), "", false, true)

		require.NoError(t, err)
		assert.NotNil(t, *captured)
	})

	t.Run("an over-deep insert is refused, not silently clamped (B′2)", func(t *testing.T) {
		// fragment validation is run-RELATIVE, so a deep run passes on its own;
		// spliced in it can push the document past the format's depth bound.
		// The exporter clamps rather than failing when a warning sink is
		// installed, which used to corrupt the view for later ops in the same
		// batch (delete_block then saw no descendants and dropped a subtree) and
		// leave the object permanently un-PATCHable.
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		run := make([]string, 0, 34)
		for i := 0; i < 34; i++ {
			indent := ""
			if i > 0 {
				indent = fmt.Sprintf(`"indent":%d,`, i)
			}
			run = append(run, fmt.Sprintf(`{%s"type":"toggle","text":"d%d"}`, indent, i))
		}
		body := patchBody(fmt.Sprintf(
			`{"op":"insert_blocks","after":"blockSibling2","blocks":[%s]}`, strings.Join(run, ",")))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", body, "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.NotEmpty(t, apiErr.Issues)
	})

	t.Run("a blocks run beyond the advertised per-op cap is refused (M7)", func(t *testing.T) {
		// the op schemas advertise maxItems 256 on the blocks channel; before
		// M7 nothing enforced it, so one op could inflate the document by
		// 24,000 blocks that every later op re-rendered under the object lock
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))
		run := make([]string, v2MaxBlocksPerOp+1)
		for i := range run {
			run[i] = `{"type":"paragraph","text":"x"}`
		}

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(fmt.Sprintf(`{"op":"insert_blocks","after":"blockHeading1","blocks":[%s]}`, strings.Join(run, ","))), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, "too many blocks in one op", apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].blocks", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "256")
	})

	t.Run("replace_subtree shares the per-op blocks cap (M7)", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))
		run := make([]string, v2MaxBlocksPerOp+1)
		for i := range run {
			run[i] = `{"type":"paragraph","text":"x"}`
		}

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(fmt.Sprintf(`{"op":"replace_subtree","id":"blockParent1","blocks":[%s]}`, strings.Join(run, ","))), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, "too many blocks in one op", apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].blocks", apiErr.Issues[0].Path)
	})

	t.Run("a batch whose re-render product exceeds the work bound is refused whole (M7)", func(t *testing.T) {
		// the 512-op cap bounds one factor of the O(ops × document) product;
		// this bounds the product itself: 512 structural ops on a 2,500-block
		// document is ~1.28M block-renders of lock-held marshal work — over
		// v2MaxPatchRenderWork — and is refused after the begin() marshal,
		// before any op applies
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editManyBlocksDoc(2500)))
		ops := make([]string, v2MaxOpsPerPatch)
		for i := range ops {
			ops[i] = `{"op":"move_block","id":"blockParent1"}`
		}

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(ops...), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, "this PATCH is too much re-rendering work for one atomic batch", apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/ops", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "block-renders")
		assert.Contains(t, apiErr.Issues[0].Hint, "split the edit")
	})

	t.Run("a replace_text batch is exempt from the work bound and applies on a large document (M7)", func(t *testing.T) {
		// replace_text keeps the view valid in place (v2OpRebuildsView false),
		// so a full 512-op text-edit batch on a 2,500-block document costs two
		// document renders, not 512 — and must NOT trip the render-work bound
		// the move_block batch above trips
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editManyBlocksDoc(2500)), "headB")
		ops := make([]string, v2MaxOpsPerPatch)
		for i := range ops {
			ops[i] = `{"op":"replace_text","id":"blockSibling2","find":"report","replace":"report"}`
		}

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(ops...), "", false, true)

		require.NoError(t, err)
		require.NotNil(t, *captured)
	})

	t.Run("sequential replace_text matches against the canonical escaped form (M7)", func(t *testing.T) {
		// op 1 inserts a literal asterisk, whose canonical rendering escapes
		// it. The view op 2 addresses must carry that canonical form (what a
		// re-marshal emits and what the agent reads back), whether the view was
		// rebuilt or maintained in place.
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"replace_text","id":"blockSibling2","find":"report","replace":"a*b"}`,
			`{"op":"replace_text","id":"blockSibling2","find":"the Q3 a\\*b","replace":"the Q3 REPORT"}`,
		), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{BlocksChanged: 1}, result.DiffStats)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, "the Q3 REPORT and Q3 plan", blocks[3]["text"])
	})

	t.Run("an op after replace_text sees the replaced text (M7)", func(t *testing.T) {
		// update_block merges on the view block — if the in-place text update
		// were wrong or stale, the merge would resurrect the pre-replace text
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(
			`{"op":"replace_text","id":"blockChild1","find":"child","replace":"kid"}`,
			`{"op":"update_block","id":"blockChild1","set":{"color":"red"}}`,
		), "", false, true)

		require.NoError(t, err)
		blocks := docBlocks(stateDoc(t, *captured))
		assert.Equal(t, "kid", blocks[2]["text"], "the merge must ride on the replaced text")
		assert.Equal(t, "red", blocks[2]["color"])
	})

	t.Run("a modest batch on a large document stays under the work bound (M7)", func(t *testing.T) {
		// the bound must catch the abusive product, not ordinary edits to big
		// documents: 8 ops × 2,500 blocks is well inside the budget
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editManyBlocksDoc(2500)), "headB")
		ops := make([]string, 8)
		for i := range ops {
			ops[i] = `{"op":"replace_text","id":"blockSibling2","find":"report","replace":"report"}`
		}

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(ops...), "", false, true)

		require.NoError(t, err)
		require.NotNil(t, *captured)
	})

	t.Run("a batch beyond the op cap is refused (A′2)", func(t *testing.T) {
		// every op re-renders the view under the object lock, so the batch is
		// bounded; the cap is checked before any read or lock
		fx := newV2Fixture(t)
		ops := make([]string, v2MaxOpsPerPatch+1)
		for i := range ops {
			ops[i] = `{"op":"set_properties","set":{"name":"x"}}`
		}

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(ops...), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, "/ops", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "exceeds the 512-op limit")
	})

	t.Run("set_properties rejects output-only and unknown keys path-addressed", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"resolvedLayout":"todo","totallyUnknown":1}}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 2)
		assert.Equal(t, "ops[0].set.resolvedLayout", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "output-only")
		assert.Equal(t, "ops[0].set.totallyUnknown", apiErr.Issues[1].Path)
		assert.Contains(t, apiErr.Issues[1].Message, "unknown property key")
	})

	// A2: minting an option is a WRITE the caller did not ask for in the body
	// — the value names a label, not a create — so it needs explicit consent.
	// Default OFF and loud: an unmatched select value is far more often a
	// typo or a hallucinated label than a deliberate new option, and a minted
	// one joins the property's vocabulary for every object and every member
	// of the space.
	t.Run("an unmatched option name is refused without ?create_missing_options", func(t *testing.T) {
		// given: the read is wired (PatchObject reads before prewarming), but
		// there is no ObjectCreateRelationOption and no MutateObject
		// expectation — reaching either fails the test, which is the point
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil).Maybe()

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"severity":["Critical"]}}`), "", false, false)

		// then: the refusal names the property, the value, and both ways on
		apiErr := v2ErrWithIssue(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Message, `"Critical"`)
		assert.Contains(t, apiErr.Issues[0].Message, `"severity"`)
		assert.Contains(t, apiErr.Issues[0].Hint, "/options")
		assert.Contains(t, apiErr.Issues[0].Hint, "create_missing_options=true")
	})

	t.Run("an unmatched option's refusal is worded for the caller's run, not the probe's", func(t *testing.T) {
		// the pre-lock probe always resolves dry, so it never writes; the
		// refusal it raises still speaks for the request: a real PATCH gets
		// the real resend, a preview the preview's
		options := v2model.RefListPropertyOptions(testSpaceId, "severity")
		for _, tc := range []struct {
			dryRun bool
			want   v2model.Issue
		}{
			{want: v2model.Issue{Path: "ops[0].set.severity", Message: `property "severity" has no option named "Critical", and this request did not ask to create one`}.
				Hintf("check the spelling against %s, or resend with %s to create it", options, v2model.Resend("create_missing_options", "true"))},
			{dryRun: true, want: v2model.Issue{Path: "ops[0].set.severity", Message: `property "severity" has no option named "Critical", and this request did not ask to create one`}.
				Hintf("check the spelling against %s, or resend with %s to preview creating it", options, v2model.Resend("create_missing_options", "true").With("dry_run", "true"))},
		} {
			// given
			fx := newV2Fixture(t)
			fx.addSelectProperty(t)
			fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
				Return(editRead(t, editBaseDoc), nil).Maybe()

			// when
			_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
				patchBody(`{"op":"set_properties","set":{"severity":["Critical"]}}`), "", tc.dryRun, false)

			// then
			apiErr := v2ErrWithIssue(t, err)
			require.Len(t, apiErr.Issues, 1, "dryRun=%v", tc.dryRun)
			assert.Equal(t, tc.want, apiErr.Issues[0], "dryRun=%v", tc.dryRun)
		}
	})

	t.Run("an EXISTING option name needs no consent", func(t *testing.T) {
		// the gate is about minting, not about using: a name the property
		// already holds resolves on the default path, or the flag would be a
		// tax on every ordinary write
		fx := newV2Fixture(t)
		fx.addSelectProperty(t) // "severity" already holds "High"
		fx.expectMutate(editRead(t, editBaseDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"severity":["High"]}}`), "", false, false)

		require.NoError(t, err)
		assert.Nil(t, result.Created, "nothing was minted")
	})

	t.Run("a duplicate option name is ambiguous with or without create consent", func(t *testing.T) {
		const (
			internalKey = "1234567890abcdef12345678"
			servedKey   = "duplicate_option_labels"
		)
		for _, consent := range []bool{false, true} {
			t.Run(fmt.Sprintf("consent_%t", consent), func(t *testing.T) {
				fx := newV2Fixture(t)
				fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
					{
						bundle.RelationKeyId:             domain.String("rel-duplicate-options"),
						bundle.RelationKeyRelationKey:    domain.String(internalKey),
						bundle.RelationKeyApiObjectKey:   domain.String(servedKey),
						bundle.RelationKeyName:           domain.String("Duplicate option labels"),
						bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
						bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
					},
					{
						bundle.RelationKeyId:                  domain.String("opt-red"),
						bundle.RelationKeyRelationKey:         domain.String(internalKey),
						bundle.RelationKeyName:                domain.String("Twin option"),
						bundle.RelationKeyRelationOptionColor: domain.String("red"),
						bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_relationOption)),
					},
					{
						bundle.RelationKeyId:                  domain.String("opt-blue"),
						bundle.RelationKeyRelationKey:         domain.String(internalKey),
						bundle.RelationKeyName:                domain.String("Twin option"),
						bundle.RelationKeyRelationOptionColor: domain.String("blue"),
						bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_relationOption)),
					},
				})
				fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
					Return(editRead(t, editBaseDoc), nil).Maybe()

				_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
					patchBody(`{"op":"set_properties","set":{"duplicate_option_labels":["Twin option"]}}`), "", false, consent)

				apiErr := v2Err(t, err)
				assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
				assert.Equal(t, `option name "Twin option" is ambiguous for property "duplicate_option_labels"`, apiErr.Message)
				require.Len(t, apiErr.Issues, 1)
				// the path names the entry the CALLER wrote, by the key they
				// wrote it under — never the store's own id, nor a properties
				// member a PATCH does not have
				assert.Equal(t, "ops[0].set."+servedKey, apiErr.Issues[0].Path)
				assert.Equal(t, `the name matches 2 options: "Twin option" (blue), "Twin option" (red)`, apiErr.Issues[0].Message)
				assert.Equal(t, "rename or remove one duplicate option before addressing it by name; v2 has no unambiguous bare-name choice", apiErr.Issues[0].Hint)
			})
		}
	})

	t.Run("removing a duplicate option name is ambiguous without creating", func(t *testing.T) {
		const (
			internalKey = "1234567890abcdef12345678"
			servedKey   = "duplicate_option_labels"
		)
		for _, consent := range []bool{false, true} {
			t.Run(fmt.Sprintf("consent_%t", consent), func(t *testing.T) {
				fx := newV2Fixture(t)
				fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
					{
						bundle.RelationKeyId:             domain.String("rel-duplicate-options"),
						bundle.RelationKeyRelationKey:    domain.String(internalKey),
						bundle.RelationKeyApiObjectKey:   domain.String(servedKey),
						bundle.RelationKeyName:           domain.String("Duplicate option labels"),
						bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
						bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
					},
					{
						bundle.RelationKeyId:                  domain.String("opt-blue"),
						bundle.RelationKeyRelationKey:         domain.String(internalKey),
						bundle.RelationKeyName:                domain.String("Twin option"),
						bundle.RelationKeyRelationOptionColor: domain.String("blue"),
						bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_relationOption)),
					},
					{
						bundle.RelationKeyId:                  domain.String("opt-red"),
						bundle.RelationKeyRelationKey:         domain.String(internalKey),
						bundle.RelationKeyName:                domain.String("Twin option"),
						bundle.RelationKeyRelationOptionColor: domain.String("red"),
						bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_relationOption)),
					},
				})
				read := editRead(t, editBaseDoc)
				read.Snapshot.Details.Fields[internalKey] = pbtypes.StringList([]string{"opt-blue"})
				fx.expectMutate(read)

				_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
					patchBody(`{"op":"set_properties","remove":{"duplicate_option_labels":["Twin option"]}}`), "", false, consent)

				apiErr := v2Err(t, err)
				assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
				assert.Equal(t, `option name "Twin option" is ambiguous for property "duplicate_option_labels"`, apiErr.Message)
				require.Len(t, apiErr.Issues, 1)
				// the path names the entry the CALLER wrote, by the key they
				// wrote it under — never the store's own id, nor a properties
				// member a PATCH does not have
				assert.Equal(t, "ops[0].remove."+servedKey, apiErr.Issues[0].Path)
				assert.Equal(t, `the name matches 2 options: "Twin option" (blue), "Twin option" (red)`, apiErr.Issues[0].Message)
				assert.Equal(t, "rename or remove one duplicate option before addressing it by name; v2 has no unambiguous bare-name choice", apiErr.Issues[0].Hint)
			})
		}

		t.Run("by display name", func(t *testing.T) {
			// given
			fx := newV2Fixture(t)
			fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
				{
					bundle.RelationKeyId:             domain.String("rel-duplicate-options"),
					bundle.RelationKeyRelationKey:    domain.String(internalKey),
					bundle.RelationKeyApiObjectKey:   domain.String(servedKey),
					bundle.RelationKeyName:           domain.String("Duplicate option labels"),
					bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
				},
				{
					bundle.RelationKeyId:             domain.String("opt-blue"),
					bundle.RelationKeyRelationKey:    domain.String(internalKey),
					bundle.RelationKeyName:           domain.String("Twin option"),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
				},
				{
					bundle.RelationKeyId:             domain.String("opt-red"),
					bundle.RelationKeyRelationKey:    domain.String(internalKey),
					bundle.RelationKeyName:           domain.String("Twin option"),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
				},
			})
			read := editRead(t, editBaseDoc)
			read.Snapshot.Details.Fields[internalKey] = pbtypes.StringList([]string{"opt-blue"})
			fx.expectMutate(read)

			// when
			_, err := fx.PatchObject(CtxWithNameKeys(ctx), testSpaceId, "obj1",
				patchBody(`{"op":"set_properties","remove":{"Duplicate option labels":["Twin option"]}}`), "", false, false)

			// then
			apiErr := v2Err(t, err)
			assert.Equal(t, `option name "Twin option" is ambiguous for property "Duplicate option labels"`, apiErr.Message)
			require.Len(t, apiErr.Issues, 1)
			assert.Equal(t, "ops[0].remove.Duplicate option labels", apiErr.Issues[0].Path)
		})
	})

	t.Run("set_properties creates missing select options and reports them", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.Anything).Return(&pb.RpcObjectCreateRelationOptionResponse{
			ObjectId: "opt-critical",
			Error:    &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL},
		})
		fx.expectMutate(editRead(t, editBaseDoc), "headB")
		want := &v2model.SideEffects{Options: []v2model.CreatedOption{{Property: "severity", Name: "Critical"}}}

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"severity":["Critical"]}}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, result.Created)
	})

	t.Run("set_properties add on a select that already has a value is refused", func(t *testing.T) {
		// select holds ONE value; appending would leave a two-valued
		// single-select the UI renders arbitrarily. No create expectation:
		// the guard must fire before the option is minted.
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		read := editRead(t, editBaseDoc)
		read.Snapshot.Details.Fields["severity"] = pbtypes.StringList([]string{"opt-high"})
		fx.expectMutate(read)

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"severity":["High"]}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, "ops[0].add.severity", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "single value")
		assert.Contains(t, apiErr.Issues[0].Hint, "use set")
	})

	t.Run("set_properties add on an EMPTY select is allowed", func(t *testing.T) {
		// the guard is about overflowing an occupied single slot, not about
		// forbidding add on selects outright
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"severity":["High"]}}`), "", false, true)

		require.NoError(t, err)
		props := stateDoc(t, *captured)["properties"].(map[string]any)
		assert.Equal(t, []any{"opt-high"}, props["severity"],
			"stateDoc marshals without an option resolver, so the stored id shows")
	})

	t.Run("set_properties add appends to a multiSelect without duplicating", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addTagProperty(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when: op 0 adds Urgent (twice — dedupe within one op), op 1 adds
		// Urgent again plus Later — the existing entry is never duplicated
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(
				`{"op":"set_properties","add":{"tags":["Urgent","Urgent"]}}`,
				`{"op":"set_properties","add":{"tags":["Urgent","Later"]}}`), "", false, true)

		// then
		require.NoError(t, err)
		got := (*captured).CombinedDetails().Get(domain.RelationKey("tags")).StringList()
		assert.Equal(t, []string{"opt-urgent", "opt-later"}, got)
	})

	t.Run("set_properties remove deletes matching entries and no-ops on absent ones", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addTagProperty(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when: seed both tags, then remove one plus a name that resolves to
		// nothing — removal must never create the option it names
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(
				`{"op":"set_properties","add":{"tags":["Urgent","Later"]}}`,
				`{"op":"set_properties","remove":{"tags":["Urgent","Nonexistent"]}}`), "", false, true)

		// then: no ObjectCreateRelationOption expectation is wired — a create
		// RPC for "Nonexistent" would fail the test
		require.NoError(t, err)
		got := (*captured).CombinedDetails().Get(domain.RelationKey("tags")).StringList()
		assert.Equal(t, []string{"opt-later"}, got)
	})

	t.Run("set_properties remove on an absent key stays absent", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addTagProperty(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","remove":{"tags":["Urgent"]}}`), "", false, true)

		require.NoError(t, err)
		assert.False(t, (*captured).CombinedDetails().Has(domain.RelationKey("tags")),
			"remove never creates presence")
	})

	t.Run("set_properties remove of the final entry unsets while set empty preserves presence", func(t *testing.T) {
		const (
			removeKey      = "aaaaaaaaaaaaaaaaaaaaaaaa"
			removeSlug     = "remove_last_entry"
			unsetKey       = "bbbbbbbbbbbbbbbbbbbbbbbb"
			unsetSlug      = "unset_last_entry_control"
			presentKey     = "cccccccccccccccccccccccc"
			presentSlug    = "present_empty_control"
			soleOptionId   = "opt-only"
			soleOptionName = "Only"
		)
		fx := newV2Fixture(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:             domain.String("rel-remove-last"),
				bundle.RelationKeyRelationKey:    domain.String(removeKey),
				bundle.RelationKeyApiObjectKey:   domain.String(removeSlug),
				bundle.RelationKeyName:           domain.String("Remove last entry"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
			},
			{
				bundle.RelationKeyId:             domain.String("rel-unset-control"),
				bundle.RelationKeyRelationKey:    domain.String(unsetKey),
				bundle.RelationKeyApiObjectKey:   domain.String(unsetSlug),
				bundle.RelationKeyName:           domain.String("Unset control"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
			},
			{
				bundle.RelationKeyId:             domain.String("rel-present-control"),
				bundle.RelationKeyRelationKey:    domain.String(presentKey),
				bundle.RelationKeyApiObjectKey:   domain.String(presentSlug),
				bundle.RelationKeyName:           domain.String("Present empty control"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
			},
			{
				bundle.RelationKeyId:             domain.String(soleOptionId),
				bundle.RelationKeyRelationKey:    domain.String(removeKey),
				bundle.RelationKeyName:           domain.String(soleOptionName),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
			},
		})
		read := editRead(t, editBaseDoc)
		read.Snapshot.Details.Fields[removeKey] = pbtypes.StringList([]string{soleOptionId})
		read.Snapshot.Details.Fields[unsetKey] = pbtypes.StringList([]string{"control-value"})
		captured := fx.expectMutate(read, "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(fmt.Sprintf(`{"op":"set_properties","remove":{"%s":["%s"]},"unset":["%s"],"set":{"%s":[]}}`,
				removeSlug, soleOptionName, unsetSlug, presentSlug)), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{PropertiesChanged: 3}, result.DiffStats)
		details := (*captured).CombinedDetails()
		assert.False(t, details.Has(domain.RelationKey(removeKey)), "removing the final entry must remove property presence")
		assert.False(t, details.Has(domain.RelationKey(unsetKey)), "explicit unset is the control absence semantics")
		assert.True(t, details.Has(domain.RelationKey(presentKey)), "set:[] remains explicitly present")
		assert.Empty(t, details.Get(domain.RelationKey(presentKey)).WrapToStringList())

		// Pin the served document too: absent BSON-backed values must leave no
		// property_internal_keys or option_ids residue, while set:[] keeps its
		// own address legend because presence is intentional.
		resolver := storeresolver.New(fx.objectStore.SpaceIndex(testSpaceId))
		opts := resolver.Options()
		opts.Keys = fx.apiKeys(testSpaceId, resolver)
		body, err := anyblockjson.Marshal(read.SbType, snapshotFromState(*captured), opts)
		require.NoError(t, err)
		var doc struct {
			Properties   map[string]any               `json:"properties"`
			PropertyKeys map[string]string            `json:"property_internal_keys"`
			OptionIds    map[string]map[string]string `json:"option_ids"`
		}
		require.NoError(t, json.Unmarshal(body, &doc))
		assert.NotContains(t, doc.Properties, removeSlug)
		assert.NotContains(t, doc.Properties, unsetSlug)
		assert.Equal(t, []any{}, doc.Properties[presentSlug])
		assert.NotContains(t, doc.PropertyKeys, removeSlug)
		assert.NotContains(t, doc.PropertyKeys, unsetSlug)
		assert.Equal(t, presentKey, doc.PropertyKeys[presentSlug])
		assert.NotContains(t, doc.OptionIds, removeSlug)
	})

	t.Run("set_properties add on a scalar format names the format", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"done":[true]}}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].add.done", apiErr.Issues[0].Path)
		assert.Equal(t, `"done" has format "checkbox" — add only applies to list-shaped formats (select, multi_select, objects, files); use set`, apiErr.Issues[0].Message)
	})

	t.Run("set_properties rejects a key in more than one of set/unset/add/remove", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addTagProperty(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"tags":["Urgent"]},"add":{"tags":["Later"]}}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].add.tags", apiErr.Issues[0].Path)
		assert.Equal(t, `"tags" appears in both set and add — pick one`, apiErr.Issues[0].Message)
	})

	t.Run("set_properties can neither set nor unset lastModifiedVia", func(t *testing.T) {
		// it names the app that authored the object's latest change and is
		// derived from that change alone. Both spellings a caller may hold:
		// the served slug and the stored key.
		for _, body := range []string{
			`{"op":"set_properties","set":{"last_modified_via":"Forged"}}`,
			`{"op":"set_properties","set":{"lastModifiedVia":"Forged"}}`,
			// red if only set is guarded: an unset hides the app that made
			// the latest change
			`{"op":"set_properties","unset":["last_modified_via"]}`,
			`{"op":"set_properties","unset":["lastModifiedVia"]}`,
		} {
			fx := newV2Fixture(t)
			fx.expectMutate(editRead(t, editBaseDoc))

			_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(body), "", false, true)

			// red if the key is missing from the output-only set — the op
			// would reach the state and plant or remove the detail
			apiErr := v2Err(t, err)
			require.NotEmpty(t, apiErr.Issues, body)
			assert.Contains(t, apiErr.Issues[0].Message, "output-only", body)
		}
	})

	t.Run("set_properties add validates keys like set", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"resolvedLayout":["todo"],"totallyUnknown":["x"]}}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 2)
		assert.Equal(t, "ops[0].add.resolvedLayout", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "output-only")
		assert.Equal(t, "ops[0].add.totallyUnknown", apiErr.Issues[1].Path)
		assert.Contains(t, apiErr.Issues[1].Message, "unknown property key")
	})

	t.Run("set_properties add takes an array, not a scalar", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addTagProperty(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"tags":"Urgent"}}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].add.tags", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "add takes an array of entries")
	})

	t.Run("set_properties add creates missing option names and reports them", func(t *testing.T) {
		// the same create-missing resolution as set, including the pre-lock
		// prewarm (which scans add too)
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.Anything).Return(&pb.RpcObjectCreateRelationOptionResponse{
			ObjectId: "opt-critical",
			Error:    &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL},
		}).Once()
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")
		want := &v2model.SideEffects{Options: []v2model.CreatedOption{{Property: "severity", Name: "Critical"}}}

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","add":{"severity":["Critical"]}}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, want, result.Created, "created once — prewarm and the op share the resolver cache")
		got := (*captured).CombinedDetails().Get(domain.RelationKey("severity")).StringList()
		assert.Equal(t, []string{"opt-critical"}, got)
	})

	t.Run("add_items and remove_items edit the collection membership", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editCollectionDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"add_items","items":["memberB","memberA"]}`, `{"op":"remove_items","items":["memberA"]}`), "", false, true)

		require.NoError(t, err)
		doc := stateDoc(t, *captured)
		assert.Equal(t, []any{"memberB"}, doc["collection_items"])
	})

	t.Run("add_items on a non-collection is rejected", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"add_items","items":["memberB"]}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, `add_items requires a collection — this object's type is "page"`)
	})

	t.Run("ambiguous suffix reference steers to the full id", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		// "1" is a suffix of blockHeading1, blockParent1 and blockChild1
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"1"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, "matches more than one block")
	})

	t.Run("missing block steers to the outline, C6-shaped", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"nowhere"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Contains(t, apiErr.Message, `"nowhere"`)
		require.NotEmpty(t, apiErr.Issues, "the repair loop rides a C6 issue, not the message prose")
		assert.Equal(t, "ops[0].id", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "GET /v2/spaces/space1/objects/obj1?outline=true lists them")
		assert.Equal(t, []v2model.Ref{v2model.RefGetObject(testSpaceId, "obj1").With("outline", "true")}, apiErr.Issues[0].SeeAlso)
	})

	t.Run("unknown op lists the op set", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"frobnicate"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, `unknown op "frobnicate"`)
		assert.Contains(t, apiErr.Issues[0].Hint, "replace_text")
	})

	t.Run("stale If-Match is a 409 with the current etag, before the lock", func(t *testing.T) {
		// A′1: the precondition is checked on a plain read BEFORE prewarming
		// create-missing refs and before taking the object lock — so a stale
		// If-Match never reaches the mutator and can never mint options.
		fx := newV2Fixture(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").
			Return(editRead(t, editBaseDoc), nil)
		// deliberately NO mutator expectation: reaching it would fail the test

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"blockChild1"}`), `"deadbeef"`, false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusConflict, apiErr.Status)
		assert.Equal(t, v2model.CodeEtagMismatch, apiErr.Code)
		assert.Contains(t, apiErr.Message, ComputeEtag([]string{"headA"}))
	})

	t.Run("matching If-Match passes", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"blockChild1"}`), QuoteEtag(ComputeEtag([]string{"headA"})), false, true)

		require.NoError(t, err)
	})

	t.Run("dry run computes the outcome without the mutator", func(t *testing.T) {
		// given: no MutateObject expectation — a call would fail the test
		fx := newV2Fixture(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(editRead(t, editBaseDoc), nil)

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"blockParent1","recursive":true}`), "", true, true)

		// then
		require.NoError(t, err)
		assert.True(t, result.DryRun)
		assert.Empty(t, result.Etag)
		assert.Equal(t, v2model.DiffStats{BlocksRemoved: 2}, result.DiffStats)
	})

	t.Run("empty ops list is rejected", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", []byte(`{"ops":[]}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, "ops must not be empty")
	})

	t.Run("atomicity: a failing later op applies nothing", func(t *testing.T) {
		// given: the mutator returns whatever build produced — a nil snapshot
		// (never captured) proves the first op never landed
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editBaseDoc))

		// when: op 0 is fine, op 1 addresses a missing block
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"delete_block","id":"blockChild1"}`, `{"op":"delete_block","id":"nowhere"}`), "", false, true)

		// then
		require.Error(t, err)
		assert.Nil(t, *captured)
	})
}

func TestReplaceInlineSourceLiteralDenseReplaceAll(t *testing.T) {
	const matches = 4096
	source := "**" + strings.Repeat("a", matches) + "**"

	plain, marks, err := replaceInlineSourceLiteral(source, "a", "*", true, matches)

	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("*", matches), plain)
	require.Len(t, marks, 1)
	assert.Equal(t, model.BlockContentTextMark_Bold, marks[0].Type)
	assert.Equal(t, &model.Range{From: 0, To: matches}, marks[0].Range)
}

func TestInlineReplacementPlaceholderHasNoBoundaryOverlap(t *testing.T) {
	placeholder := inlinePlaceholderFromEntropy([4]byte{})
	runes := []rune(placeholder)
	require.Len(t, runes, 2)
	assert.NotEqual(t, runes[0], runes[1])

	withAdjacentRealRune := string(runes[0]) + placeholder
	assert.Equal(t, len(string(runes[0])), strings.Index(withAdjacentRealRune, placeholder),
		"the match must start at the inserted token, not at the adjacent real rune")
}

func TestRebaseEditedDocErrorPreservesBracketIndexes(t *testing.T) {
	err := v2model.ValidationFailed("invalid",
		v2model.Issue{Path: "/blocks/0/rows/0/cells/1", Message: "bad cell"})

	got := rebaseEditedDocError(
		[]byte(`{"blocks":[{"id":"minted-block"}]}`),
		map[string]string{"ops[2].blocks[3]": "minted-block"},
		err,
	)

	apiErr := v2Err(t, got)
	require.Len(t, apiErr.Issues, 1)
	assert.Equal(t, "ops[2].blocks[3].rows[0].cells[1]", apiErr.Issues[0].Path)
}

func TestPatchLossWarningClassifier(t *testing.T) {
	assert.False(t, isPatchLossWarning(anyblockjson.Issue{
		Path: "/properties/due_date",
		Message: "date 2.534023008e+11 has no RFC 3339 form (outside years 0000-9999), " +
			"so it is written as a raw number; a value this large is usually milliseconds where seconds belong",
	}))
	assert.True(t, isPatchLossWarning(anyblockjson.Issue{
		Path:    "/blocks/0",
		Message: `block id "so it is written as a raw number" was dropped`,
	}), "user-controlled text in an unrelated lossy warning must not bypass C11")
}

// jsonReplace swaps the first occurrence of a literal substring in a JSON
// document (test helper).
func jsonReplace(t *testing.T, doc, from, to string) []byte {
	t.Helper()
	out := strings.Replace(doc, from, to, 1)
	require.NotEqual(t, doc, out, "replacement must apply")
	return []byte(out)
}

// TestApplierRenderCounts pins the M7 bounded-work property in the unit the
// render-work bound is denominated in: whole-document renders (marshalDoc
// calls). A wall-clock assertion would be flaky in CI; a render count is not.
func TestApplierRenderCounts(t *testing.T) {
	ctx := context.Background()

	// newApplier builds a raw applier over a private state — the same
	// construction applyPatchOps performs.
	newApplier := func(t *testing.T, fx *v2Fixture, doc string) *v2StateApplier {
		t.Helper()
		edit, err := editFromRead("obj1", editRead(t, doc))
		require.NoError(t, err)
		resolvers := fx.newCreatingResolvers(ctx, testSpaceId, false, true)
		return newV2StateApplier(fx.Service, testSpaceId, "obj1", edit.SbType, edit.State, resolvers, errKeys{})
	}

	t.Run("a replace_text batch renders the document exactly twice", func(t *testing.T) {
		// begin + the final after-document — NOT once per op: replace_text
		// maintains the view in place (M7), which is what turns a text-edit
		// batch from O(ops × document) into O(document) under the object lock
		fx := newV2Fixture(t)
		applier := newApplier(t, fx, editBaseDoc)
		_, err := applier.begin()
		require.NoError(t, err)

		op := json.RawMessage(`{"op":"replace_text","id":"blockSibling2","find":"report","replace":"report"}`)
		for i := 0; i < 50; i++ {
			require.NoError(t, applier.apply(i, op))
		}
		_, err = applier.currentDoc()

		require.NoError(t, err)
		assert.Equal(t, 2, applier.marshalCount,
			"50 replace_text ops must cost begin + final renders only")
	})

	t.Run("a locator batch renders the document exactly twice too", func(t *testing.T) {
		// find-as-locator resolution reads the SAME live view the op already
		// holds (§8.43) — it must add zero renders, or a 512-op locator batch
		// would re-inherit the O(ops × document) product M7 removed
		fx := newV2Fixture(t)
		applier := newApplier(t, fx, editBaseDoc)
		_, err := applier.begin()
		require.NoError(t, err)

		op := json.RawMessage(`{"op":"replace_text","find":"report","replace":"report"}`)
		for i := 0; i < 50; i++ {
			require.NoError(t, applier.apply(i, op))
		}
		_, err = applier.currentDoc()

		require.NoError(t, err)
		assert.Equal(t, 2, applier.marshalCount,
			"50 id-less replace_text ops must cost begin + final renders only")
	})

	t.Run("a match-addressed structural batch costs the same renders as an id-addressed one", func(t *testing.T) {
		// `match` resolution reads the view the op already holds (§8.45), so
		// it must add ZERO renders: two deleteBlocks cost begin + one rebuild
		// + the final after-document either way. A locator that re-marshaled
		// to resolve would double the count and re-inherit the O(ops ×
		// document) product M7 removed
		fx := newV2Fixture(t)
		byId := newApplier(t, fx, editBaseDoc)
		_, err := byId.begin()
		require.NoError(t, err)
		require.NoError(t, byId.apply(0, json.RawMessage(`{"op":"delete_block","id":"blockChild1"}`)))
		require.NoError(t, byId.apply(1, json.RawMessage(`{"op":"delete_block","id":"blockSibling2"}`)))
		_, err = byId.currentDoc()
		require.NoError(t, err)

		byMatch := newApplier(t, fx, editBaseDoc)
		_, err = byMatch.begin()
		require.NoError(t, err)
		require.NoError(t, byMatch.apply(0, json.RawMessage(`{"op":"delete_block","match":"child"}`)))
		require.NoError(t, byMatch.apply(1, json.RawMessage(`{"op":"delete_block","match":"Q3 report"}`)))
		_, err = byMatch.currentDoc()

		require.NoError(t, err)
		assert.Equal(t, 3, byId.marshalCount)
		assert.Equal(t, byId.marshalCount, byMatch.marshalCount, "the locator adds no renders")
	})

	t.Run("structural ops still rebuild the view per op", func(t *testing.T) {
		// the contrast pin: two moveBlocks cost begin + one rebuild (for the
		// second op's view) + the final after-document — the render-work
		// bound counts exactly these ops (v2OpRebuildsView)
		fx := newV2Fixture(t)
		applier := newApplier(t, fx, editBaseDoc)
		_, err := applier.begin()
		require.NoError(t, err)

		op := json.RawMessage(`{"op":"move_block","id":"blockParent1"}`)
		for i := 0; i < 2; i++ {
			require.NoError(t, applier.apply(i, op))
		}
		_, err = applier.currentDoc()

		require.NoError(t, err)
		assert.Equal(t, 3, applier.marshalCount)
	})
}

// TestPatchExcludesSystemManagedObjects is F3: the canUpdateObject switch in
// checkEditPreconditions lost its only coverage when PUT went away. It must
// FAIL if the switch is deleted — the assertion is on the refusal itself,
// and the mutator carries no expectation, so a PATCH that got through would
// blow up on the mock too.
func TestPatchExcludesSystemManagedObjects(t *testing.T) {
	ctx := context.Background()
	for _, sbType := range []model.SmartBlockType{
		model.SmartBlockType_STRelation,
		model.SmartBlockType_STRelationOption,
		model.SmartBlockType_FileObject,
		model.SmartBlockType_Participant,
	} {
		t.Run(sbType.String(), func(t *testing.T) {
			fx := newV2Fixture(t)
			read := editRead(t, editBaseDoc)
			read.SbType = sbType
			fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()

			_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
				patchBody(`{"op":"update_block","id":"blockChild1","set":{"text":"edited"}}`), "", false, true)

			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusBadRequest, apiErr.Status)
			assert.Contains(t, apiErr.Message, "system-managed")
			assert.Contains(t, apiErr.Message, sbType.String())
		})
	}
}

func TestInvalidPayloadErrorAddressesTheCallersField(t *testing.T) {
	// The three payload doors validate inside a synthetic scaffold, so the
	// codec's pointer is never the caller's path. These are the branches that
	// decide whether a refusal is repairable — each one has produced a real
	// defect: the invented subscript (APIV2-032), the document pointer handed
	// back verbatim, and the byte-prefix match that turns cells/12 into a "2".
	codecErr := func(path string) error {
		return &anyblockjson.ValidationError{Issues: []anyblockjson.Issue{{Path: path, Message: "bad"}}}
	}
	sentText := func(member string) bool { return member == "text" }

	for _, tt := range []struct {
		name     string
		base     string
		scaffold string
		sent     func(string) bool
		path     string
		wantPath string
		wantHint bool
	}{
		{"block member the caller set", "ops[0].set", "/blocks/0", nil,
			"/blocks/0/fields/precision_update", "ops[0].set.fields.precision_update", false},
		{"whole block", "ops[0].set", "/blocks/0", nil, "/blocks/0", "ops[0].set", false},
		{"scalar property value", "ops[0].set.due_date", "", nil, "", "ops[0].set.due_date", false},
		{"list member", "ops[0].set.tags", "", nil, "/0", "ops[0].set.tags[0]", false},
		{"edited cell", "ops[0].value", "/blocks/0/rows/1/cells/1", nil,
			"/blocks/0/rows/1/cells/1/fields/x", "ops[0].value.fields.x", false},
		// cells/1 must not swallow cells/12: a byte prefix would leave "2"
		// and render it as ops[0].value[2] — a subscript nobody sent
		{"sibling cell sharing an index prefix", "ops[0].value", "/blocks/0/rows/1/cells/1", nil,
			"/blocks/0/rows/1/cells/12/type", "ops[0].value", true},
		{"untouched row", "ops[0].value", "/blocks/0/rows/1/cells/1", nil,
			"/blocks/0/rows/3/cells/0/id", "ops[0].value", true},
		{"merged member the caller did not send", "ops[0].set", "/blocks/0", sentText,
			"/blocks/0/fields/legacy", "ops[0].set", true},
		{"merged member the caller did send", "ops[0].set", "/blocks/0", sentText,
			"/blocks/0/text", "ops[0].set.text", false},
		{"merged block as a whole is always the caller's", "ops[0].set", "/blocks/0", sentText,
			"/blocks/0", "ops[0].set", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			apiErr := v2Err(t, invalidPayloadError(tt.base, tt.scaffold, tt.sent, codecErr(tt.path), nil))

			require.Len(t, apiErr.Issues, 1)
			assert.Equal(t, tt.wantPath, apiErr.Issues[0].Path)
			if tt.wantHint {
				assert.Contains(t, apiErr.Issues[0].Hint, tt.path,
					"an unattributable fault still has to say where the document is broken")
			} else {
				assert.Empty(t, apiErr.Issues[0].Hint)
			}
		})
	}
}
