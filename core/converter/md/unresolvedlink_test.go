package md

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/simple"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// deepLinkTestNamer links every object by id, as the single-object
// deep-link export does, and so can link one it holds no details for.
type deepLinkTestNamer struct{}

func (deepLinkTestNamer) Get(path, hash, title, ext string) string {
	return "anytype://object?objectId=" + hash + "&spaceId=space1"
}

func (deepLinkTestNamer) UnresolvedObjectLink(objectId string) string {
	return "anytype://object?objectId=" + objectId + "&spaceId=space1"
}

func TestMD_ObjectMarkToAnUnresolvedTarget(t *testing.T) {
	newState := func() *state.State {
		text := &model.Block{Id: "text1", Content: &model.BlockContentOfText{Text: &model.BlockContentText{
			Text: "see known and ghost",
			Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{
				{Type: model.BlockContentTextMark_Object, Param: "known1", Range: &model.Range{From: 4, To: 9}},
				{Type: model.BlockContentTextMark_Object, Param: "ghost1", Range: &model.Range{From: 14, To: 19}},
			}},
		}}}
		return state.NewDoc("root", map[string]simple.Block{
			"root":  simple.New(&model.Block{Id: "root", ChildrenIds: []string{"text1"}}),
			"text1": simple.New(text),
		}).NewState()
	}
	resolver := &testResolver{objects: map[string]*domain.Details{
		"known1": domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{bundle.RelationKeyName: domain.String("Known")}),
	}}

	t.Run("a namer that links by id keeps the unresolved target as a link", func(t *testing.T) {
		// when
		out := string(NewMDConverterWithResolver(newState(), deepLinkTestNamer{}, false, false, resolver).Convert(model.SmartBlockType_Page))

		// then
		assert.Contains(t, out, "[known](anytype://object?objectId=known1&spaceId=space1)")
		assert.Contains(t, out, "[ghost](anytype://object?objectId=ghost1&spaceId=space1)")
	})

	t.Run("a namer that writes files renders the unresolved target as its label, as before", func(t *testing.T) {
		// when
		out := string(NewMDConverterWithResolver(newState(), &testFileNamer{}, false, false, resolver).Convert(model.SmartBlockType_Page))

		// then
		assert.Contains(t, out, "[known](Known.md)")
		assert.Contains(t, out, " ghost")
		assert.NotContains(t, out, "ghost1")
	})
}

// TestMD_MarkRangesCountUTF16Units: stored mark ranges count UTF-16 units,
// so a character outside the BMP counts two. The writer walks runes; before
// it converted the ranges, every such character shifted the marks after it
// by one, and a mark that ended past the last rune was never closed.
func TestMD_MarkRangesCountUTF16Units(t *testing.T) {
	// given: "😀 x b" with an unresolved object link over the emoji and bold over "b"
	text := &model.Block{Id: "text1", Content: &model.BlockContentOfText{Text: &model.BlockContentText{
		Text: "😀 x b",
		Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{
			{Type: model.BlockContentTextMark_Object, Param: "ghost1", Range: &model.Range{From: 0, To: 2}},
			{Type: model.BlockContentTextMark_Bold, Range: &model.Range{From: 5, To: 6}},
		}},
	}}}
	st := state.NewDoc("root", map[string]simple.Block{
		"root":  simple.New(&model.Block{Id: "root", ChildrenIds: []string{"text1"}}),
		"text1": simple.New(text),
	}).NewState()

	// when
	out := string(NewMDConverterWithResolver(st, deepLinkTestNamer{}, false, false, &testResolver{}).Convert(model.SmartBlockType_Page))

	// then
	assert.Contains(t, out, "[😀](anytype://object?objectId=ghost1&spaceId=space1) x **b**")
}
