package editor

import (
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/domain"
)

// required relations for device beside the bundle.RequiredInternalRelations
var deviceRequiredRelations = []domain.RelationKey{}

// DevicesObject is the Object of the retired devices list. Nothing in this
// version reads or writes it, but older clients still change it, and its
// tree must keep loading and syncing: the editor stays for that.
type DevicesObject struct {
	smartblock.SmartBlock
}

func NewDevicesObject(sb smartblock.SmartBlock) *DevicesObject {
	return &DevicesObject{
		SmartBlock: sb,
	}
}

func (d *DevicesObject) Init(ctx *smartblock.InitContext) (err error) {
	ctx.RequiredInternalRelationKeys = append(ctx.RequiredInternalRelationKeys, deviceRequiredRelations...)
	if err = d.SmartBlock.Init(ctx); err != nil {
		return
	}
	return nil
}
