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

	"github.com/anyproto/anytype-heart/net/accountp2p"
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
	accounts  *peerstore.AccountRoutes
	connector peerstore.AccountConnector
	pool      pool.Pool
	peerStore peerstore.PeerStore
}

func (s *service) Init(a *app.App) (err error) {
	s.pool = a.MustComponent(pool.CName).(pool.Pool)
	if accounts, err := app.GetComponent[*peerstore.AccountRoutes](a); err == nil {
		s.accounts = accounts
	}
	s.connector, _ = a.Component(accountp2p.CName).(peerstore.AccountConnector)
	s.peerStore = a.MustComponent(peerstore.CName).(peerstore.PeerStore)
	return
}

func (s *service) Name() (name string) {
	return CName
}

func (s *service) NewStore() RpcStore {
	store := newStore(s.pool, s.peerStore)
	store.accounts, store.connector = s.accounts, s.connector
	return store
}
