package relationutils

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCompareOptionOrder(t *testing.T) {
	// given: orderIds out of name order, two unranked options, an orderId tie
	options := []OptionOrder{
		{Id: "4", CreatedDate: 10},
		{Id: "1", OrderId: "c"},
		{Id: "5", CreatedDate: 20},
		{Id: "2", OrderId: "a"},
		{Id: "6", OrderId: "b", CreatedDate: 5},
		{Id: "3", OrderId: "b", CreatedDate: 7},
		{Id: "0", CreatedDate: 20},
	}

	// when
	slices.SortFunc(options, CompareOptionOrder)

	// then: by orderId, the unranked last; ties newest first (the app's
	// option picker), then by id
	ids := make([]string, 0, len(options))
	for _, option := range options {
		ids = append(ids, option.Id)
	}
	assert.Equal(t, []string{"2", "3", "6", "1", "0", "5", "4"}, ids)
}
