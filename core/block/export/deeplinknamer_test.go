package export

import (
	"net/url"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/simple"
	"github.com/anyproto/anytype-heart/core/converter/md"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// noObjects resolves nothing: every link target is one the export does not hold.
type noObjects struct{}

func (noObjects) ResolveRelation(string) (*domain.Details, error)          { return nil, nil }
func (noObjects) ResolveType(string) (*domain.Details, error)              { return nil, nil }
func (noObjects) ResolveRelationOptions(string) ([]*domain.Details, error) { return nil, nil }
func (noObjects) ResolveObject(string) (*domain.Details, bool)             { return nil, false }
func (noObjects) GetRelationByKey(string) (*domain.Details, error)         { return nil, nil }

// TestDeepLinkNamerLinksUnresolvedTargetsByTheirIds runs the single-object md
// export's real namer: an Object mark and a Mention whose targets the store
// does not hold render as deep links, built with the one builder, so parsing
// each destination recovers the stored object id and the space id whatever
// delimiters they hold.
func TestDeepLinkNamerLinksUnresolvedTargetsByTheirIds(t *testing.T) {
	// given
	text := &model.Block{Id: "text1", Content: &model.BlockContentOfText{Text: &model.BlockContentText{
		Text: "obj and men",
		Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{
			{Type: model.BlockContentTextMark_Object, Param: "a&b", Range: &model.Range{From: 0, To: 3}},
			{Type: model.BlockContentTextMark_Mention, Param: "A#B", Range: &model.Range{From: 8, To: 11}},
		}},
	}}}
	st := state.NewDoc("root", map[string]simple.Block{
		"root":  simple.New(&model.Block{Id: "root", ChildrenIds: []string{"text1"}}),
		"text1": simple.New(text),
	}).NewState()
	namer := &deepLinkNamer{spaceId: "space&1"}

	// when
	out := string(md.NewMDConverterWithResolver(st, namer, false, false, noObjects{}).Convert(model.SmartBlockType_Page))

	// then
	dests := regexp.MustCompile(`\]\((anytype://[^)]*)\)`).FindAllStringSubmatch(out, -1)
	require.Len(t, dests, 2, out)
	for i, want := range []string{"a&b", "A#B"} {
		u, err := url.Parse(dests[i][1])
		require.NoError(t, err)
		assert.Empty(t, u.Fragment, dests[i][1])
		assert.Equal(t, want, u.Query().Get("objectId"), dests[i][1])
		assert.Equal(t, "space&1", u.Query().Get("spaceId"), dests[i][1])
	}
	// and a resolved object's link comes from the same builder
	assert.Equal(t, domain.ObjectDeepLink("space&1", "a&b"), namer.Get("", "a&b", "t", ".md"))
}
