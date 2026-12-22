package personalspace

import (
	"context"

	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/loader"
)

type personalLoader struct {
	loader.Loader
	newLoader func() loader.Loader
}

func (p *personalLoader) Start(ctx context.Context) (err error) {
	p.Loader = p.newLoader()
	return p.Loader.Start(ctx)
}

// LoadedNow forwards the readiness that does not wait (loader.NowLoaded): the wrapper
// would hide it otherwise, and who asks whether the personal space is loaded now would
// have to wait for the loader's lock.
func (p *personalLoader) LoadedNow() (clientspace.Space, bool) {
	if now, ok := p.Loader.(loader.NowLoaded); ok {
		return now.LoadedNow()
	}
	return nil, false
}
