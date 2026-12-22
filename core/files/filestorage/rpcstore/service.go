package rpcstore

/*
AI generated

Name: Remote File Block Store Factory
Scope: global

## Responsibility
- Factory for creating RpcStore instances that communicate with file node peers
- Provides pool and peer store dependencies to each RpcStore instance
*/

import (
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/net/pool"

	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

const CName = "common.commonfile.rpcstore"

var log = logger.NewNamed(CName)

func New() Service {
	return &service{}
}

type Service interface {
	NewStore() RpcStore
	app.Component
}

type service struct {
	pool      pool.Pool
	peerStore peerstore.PeerStore
	// devices is the own-device layer over iroh, when it is part of the app
	devices deviceSource
	// rec counts the block reads (net/p2pstats)
	rec p2pobs.Recorder
	// grants is told of the file writes a node denies
	grants syncgrants.Service
}

func (s *service) Init(a *app.App) (err error) {
	s.pool = a.MustComponent(pool.CName).(pool.Pool)
	s.peerStore = a.MustComponent(peerstore.CName).(peerstore.PeerStore)
	s.devices, _ = a.Component(deviceLayerCName).(deviceSource)
	s.rec = p2pobs.FromApp(a)
	s.grants = syncgrants.FromApp(a)
	return
}

func (s *service) Name() (name string) {
	return CName
}

func (s *service) NewStore() RpcStore {
	st := newStore(s.pool, s.peerStore)
	st.devices = s.devices
	st.rec = s.rec
	st.grants = s.grants
	return st
}
