package accountp2p

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/stretchr/testify/assert"
)

// recordedSchemes collects, per kind, the scheme of every event the connector
// reports to the peer observer.
type recordedSchemes struct {
	mu     sync.Mutex
	events []schemeOfKind
}

type schemeOfKind struct {
	Kind   peerobserver.Kind
	Scheme string
}

func (r *recordedSchemes) ObservePeerEvent(ev peerobserver.Event) {
	r.mu.Lock()
	r.events = append(r.events, schemeOfKind{ev.Kind, ev.Scheme})
	r.mu.Unlock()
}

func (r *recordedSchemes) got() []schemeOfKind {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]schemeOfKind(nil), r.events...)
}

func observeSchemes(fx *fixture) *recordedSchemes {
	events := &recordedSchemes{}
	a := new(app.App)
	a.Register(peerobserver.New(events))
	fx.observer = peerobserver.FromApp(a)
	return events
}

func TestConnectorEventsCarryTheIrohScheme(t *testing.T) {
	t.Run("a failed dial", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		events := observeSchemes(fx)
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return nil, errors.New("unreachable") }
		want := []schemeOfKind{
			{peerobserver.KindDialStarted, transport.Iroh},
			{peerobserver.KindDialFailed, transport.Iroh},
		}
		id, ticket, _ := fx.nextDial(time.Now())

		// when
		fx.dial(fx.ctx, id, ticket)

		// then
		assert.Equal(t, want, events.got())
	})
	t.Run("a dial that gave way reports its own close", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		events := observeSchemes(fx)
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			fx.pool.put(lanPeer("z-device"))
			return irohPeer("z-device"), nil
		}
		want := []schemeOfKind{
			{peerobserver.KindDialStarted, transport.Iroh},
			{peerobserver.KindConnected, transport.Iroh},
			{peerobserver.KindClosed, transport.Iroh},
		}
		id, ticket, _ := fx.nextDial(time.Now())

		// when
		fx.dial(fx.ctx, id, ticket)

		// then
		assert.Equal(t, want, events.got())
	})
}
