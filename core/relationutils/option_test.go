package relationutils

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func TestCompareOptionOrder(t *testing.T) {
	// given: orderIds out of name order, two options without one, a name tie
	options := []*model.RelationOption{
		{Id: "4", Text: "Zeta"},
		{Id: "1", Text: "Watched", OrderId: "c"},
		{Id: "5", Text: "Alpha"},
		{Id: "2", Text: "Suggested", OrderId: "a"},
		{Id: "3", Text: "Upcoming", OrderId: "b"},
		{Id: "0", Text: "Alpha"},
	}

	// when
	slices.SortFunc(options, CompareOptionOrder)

	// then: by orderId, those without one last, ties by name, then by id
	ids := make([]string, 0, len(options))
	for _, option := range options {
		ids = append(ids, option.Id)
	}
	assert.Equal(t, []string{"2", "3", "1", "0", "5", "4"}, ids)
}
