package relationutils

import (
	"cmp"
	"strings"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func OptionFromDetails(det *domain.Details) *Option {
	return &Option{
		RelationOption: &model.RelationOption{
			Id:          det.GetString(bundle.RelationKeyId),
			Text:        det.GetString(bundle.RelationKeyName),
			Color:       det.GetString(bundle.RelationKeyRelationOptionColor),
			RelationKey: det.GetString(bundle.RelationKeyRelationKey),
			OrderId:     det.GetString(bundle.RelationKeyOrderId),
		},
	}
}

type Option struct {
	*model.RelationOption
}

// OptionOrder is what option order compares for one option.
type OptionOrder struct {
	Id      string
	OrderId string
	// CreatedDate is the option's creation time (unix seconds), the
	// tie-break among options of equal orderId
	CreatedDate int64
}

// OptionOrderFromDetails reads an option's order fields from its details.
func OptionOrderFromDetails(det *domain.Details) OptionOrder {
	return OptionOrder{
		Id:          det.GetString(bundle.RelationKeyId),
		OrderId:     det.GetString(bundle.RelationKeyOrderId),
		CreatedDate: det.GetInt64(bundle.RelationKeyCreatedDate),
	}
}

// CompareOptionOrder is the order the app's option picker lists a property's
// options in (anytype-ts optionSelect: sortByOrderId, then createdDate
// descending): options with an orderId first, by orderId (the lexid the app
// writes when a user reorders options); an option without one after every
// option with one; ties by creation date, newest first; then by id, so the
// order is total.
func CompareOptionOrder(a, b OptionOrder) int {
	switch {
	case a.OrderId == "" && b.OrderId != "":
		return 1
	case a.OrderId != "" && b.OrderId == "":
		return -1
	}
	return cmp.Or(strings.Compare(a.OrderId, b.OrderId), cmp.Compare(b.CreatedDate, a.CreatedDate), strings.Compare(a.Id, b.Id))
}
