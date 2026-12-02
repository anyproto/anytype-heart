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

// CompareOptionOrder is the order select options are shown in, and the order
// a board grouped by a select property shows its columns in when no stored
// group order arranges them: by orderId (the lexid the app writes when a user
// reorders options, and the API writes in the order a request listed them),
// an option without one after every option with one, then by name, then by
// id so the order is total.
func CompareOptionOrder(a, b *model.RelationOption) int {
	switch {
	case a.OrderId == "" && b.OrderId != "":
		return 1
	case a.OrderId != "" && b.OrderId == "":
		return -1
	}
	return cmp.Or(strings.Compare(a.OrderId, b.OrderId), strings.Compare(a.Text, b.Text), strings.Compare(a.Id, b.Id))
}
