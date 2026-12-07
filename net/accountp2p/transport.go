package accountp2p

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/tmc/go-iroh/endpointticket"

	"github.com/anyproto/anytype-heart/core/anytype/config"
)

var (
	errDifferentAccount  = errors.New("iroh handshake did not prove the selected account")
	errUnconfiguredRelay = errors.New("iroh ticket has no configured relay")
	log                  = logger.NewNamed("net.accountp2p")
)

type connectionKey struct{}

var nextConnection atomic.Uint64

// ConnectionID identifies one authenticated iroh connection across its DRPC streams.
func ConnectionID(ctx context.Context) uint64 {
	id, _ := ctx.Value(connectionKey{}).(uint64)
	return id
}

type accountConnection struct {
	transport.MultiConn
	ctx context.Context
}

func (c accountConnection) Context() context.Context { return c.ctx }

func withConnectionID(mc transport.MultiConn) transport.MultiConn {
	return accountConnection{MultiConn: mc, ctx: context.WithValue(mc.Context(), connectionKey{}, nextConnection.Add(1))}
}

type globalConfig interface {
	GlobalP2PConfig() config.GlobalP2P
	GetNodeConf() nodeconf.Configuration
	GetRepoPath() string
}

// Transport verifies the selected account before handing a connection to the connector.
type Transport struct {
	inner           iroh.Iroh
	cfg             config.GlobalP2P
	account         crypto.PubKey
	isKnown         func(string) bool
	onAuthenticated func(string) bool
	admission       unknownBudget
	active          atomic.Bool
	cancel          context.CancelFunc
	wg              sync.WaitGroup
}

func (t *Transport) Name() string                     { return CName + ".transport" }
func (t *Transport) SetAccepter(a transport.Accepter) { t.inner.SetAccepter(a) }

func (t *Transport) Init(a *app.App) error {
	t.cfg = app.MustComponent[globalConfig](a).GlobalP2PConfig()
	if !t.cfg.Enabled {
		return nil
	}
	t.account = app.MustComponent[accountservice.Service](a).Account().SignKey.GetPublic()
	t.inner.SetIncomingFilter(func(id string) bool { return t.active.Load() && (t.isKnown(id) || t.admission.allow(time.Now(), id)) })
	t.inner.SetHandshakeFilter(func(id string, key crypto.PubKey) bool {
		ok := t.active.Load() && key != nil && t.account.Equals(key)
		t.admission.settle(time.Now(), id, ok)
		if ok {
			return t.onAuthenticated(id)
		}
		return ok
	})
	return t.inner.Init(a)
}

func (t *Transport) Run(ctx context.Context) error {
	if !t.cfg.Enabled {
		return nil
	}
	ctx, t.cancel = context.WithCancel(ctx)
	t.active.Store(true)
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		delay := time.Second
		for ctx.Err() == nil {
			if err := t.inner.Run(ctx); err == nil {
				return
			}
			log.Warn("iroh endpoint unavailable; retrying")
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(2*delay, time.Minute)
		}
	}()
	return nil
}

func (t *Transport) Dial(ctx context.Context, ticket string) (transport.MultiConn, error) {
	if !t.active.Load() {
		return nil, iroh.ErrNotRunning
	}
	// Check the relay allowlist again at dial time, including cached tickets.
	if len(ticket) > 2048 {
		return nil, errUnconfiguredRelay
	}
	addr, err := endpointticket.Decode(ticket)
	if err != nil || len(addr.IPAddrs()) != 0 || len(addr.RelayURLs()) == 0 {
		return nil, errUnconfiguredRelay
	}
	for _, relay := range addr.RelayURLs() {
		if !t.cfg.AllowsRelay(relay.String()) {
			return nil, errUnconfiguredRelay
		}
	}
	mc, err := t.inner.Dial(ctx, ticket)
	if err != nil {
		return nil, err
	}
	key, err := peer.CtxPubKey(mc.Context())
	if err != nil || key == nil || !t.account.Equals(key) || !t.active.Load() {
		_ = mc.Close()
		return nil, errDifferentAccount
	}
	return mc, nil
}

func (t *Transport) Close(_ context.Context) error {
	if !t.cfg.Enabled {
		return nil
	}
	t.active.Store(false)
	if t.cancel != nil {
		t.cancel()
	}
	t.wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return t.inner.Close(ctx)
}
