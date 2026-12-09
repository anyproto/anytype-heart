package accountp2p

import (
	"sync"
	"time"
)

const (
	// unknownInflight bounds the unknown peers between the incoming
	// filter and the handshake verdict: each one costs an any-sync
	// handshake, and concurrency is that cost's only lever.
	unknownInflight = 2
	// unknownInflightTTL frees a slot whose handshake never reported a
	// verdict (the transport gave up on it).
	unknownInflightTTL = 20 * time.Second
	// unknownPerMinute bounds the DISTINCT unknown peer ids admitted per
	// minute; an id counted in the window is refused on repeat, so a
	// retrying stranger cannot recharge.
	unknownPerMinute = 30
	// unknownDenyFor is how long a peer that failed the identity check
	// is refused before the handshake, without spending anything.
	unknownDenyFor = 10 * time.Minute
	// unknownTracked bounds the budget's bookkeeping.
	unknownTracked = 1024
	// knownNoVerdictDenyFor is how long a known device is refused after a
	// handshake of its id that never reported a verdict. It is short: the
	// device proved the account before, and a handshake can also die with
	// the network. It only stops an id from buying one handshake after
	// another with credentials the transport turns down.
	knownNoVerdictDenyFor = time.Minute
)

// unknownBudget rations the handshakes unknown inbound peers may buy: a
// few in flight at once (the handshake is the cost), a bounded number of
// distinct ids per minute (a retrying id is refused, so it cannot
// recharge), and a denial period for ids that failed the identity
// check. A flood of fresh ids cannot starve a genuine sibling for more
// than a window.
type unknownBudget struct {
	mu       sync.Mutex
	inflight map[string]time.Time
	seen     map[string]time.Time
	denied   map[string]time.Time
	// expected holds the handshakes of known devices that have not reported
	// a verdict yet. They spend nothing of the budget.
	expected map[string]time.Time
}

// isDenied reports whether the peer id is barred after a failed identity
// check. It holds for every id, also one the account record names: a record
// entry does not vouch for whoever answers at it.
func (b *unknownBudget) isDenied(now time.Time, peerId string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneLocked(now)
	until, ok := b.denied[peerId]
	return ok && now.Before(until)
}

// allow admits one attempt by an unknown peer id.
func (b *unknownBudget) allow(now time.Time, peerId string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneLocked(now)
	if until, ok := b.denied[peerId]; ok && now.Before(until) {
		return false
	}
	if _, dup := b.seen[peerId]; dup {
		return false
	}
	if len(b.inflight) >= unknownInflight || len(b.seen) >= unknownPerMinute {
		return false
	}
	if b.inflight == nil {
		b.inflight = map[string]time.Time{}
		b.seen = map[string]time.Time{}
	}
	b.inflight[peerId] = now
	b.seen[peerId] = now
	return true
}

// expect notes that a known device starts a handshake. The transport turns a
// handshake with malformed credentials down before the filter that reports
// the verdict runs, so for a known device, which reserves nothing, a missing
// verdict is the only trace of it.
func (b *unknownBudget) expect(now time.Time, peerId string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.expected == nil {
		b.expected = map[string]time.Time{}
	}
	if len(b.expected) >= unknownTracked {
		return
	}
	if _, waiting := b.expected[peerId]; !waiting {
		b.expected[peerId] = now
	}
}

// settle frees the attempt's slot once the handshake reported a
// verdict; a failed identity check denies the id for a while.
func (b *unknownBudget) settle(now time.Time, peerId string, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.inflight, peerId)
	delete(b.expected, peerId)
	if !ok {
		if b.denied == nil {
			b.denied = map[string]time.Time{}
		}
		b.denied[peerId] = now.Add(unknownDenyFor)
	}
}

// pruneLocked drops stale bookkeeping: a window-old distinct id, an
// in-flight slot past its TTL, an expired denial; oversized tables are
// reset.
func (b *unknownBudget) pruneLocked(now time.Time) {
	for id, at := range b.seen {
		if now.Sub(at) >= time.Minute {
			delete(b.seen, id)
		}
	}
	for id, at := range b.inflight {
		if now.Sub(at) >= unknownInflightTTL {
			// No verdict came: the transport turned the handshake down
			// before the filter saw it (bad credentials), or it hung. Either
			// way the id did not prove the account.
			delete(b.inflight, id)
			if b.denied == nil {
				b.denied = map[string]time.Time{}
			}
			b.denied[id] = at.Add(unknownInflightTTL + unknownDenyFor)
		}
	}
	for id, at := range b.expected {
		if now.Sub(at) >= unknownInflightTTL {
			delete(b.expected, id)
			if b.denied == nil {
				b.denied = map[string]time.Time{}
			}
			if until := at.Add(unknownInflightTTL + knownNoVerdictDenyFor); until.After(b.denied[id]) {
				b.denied[id] = until
			}
		}
	}
	for id, until := range b.denied {
		if !now.Before(until) {
			delete(b.denied, id)
		}
	}
	if len(b.seen) > unknownTracked {
		b.seen = map[string]time.Time{}
	}
	if len(b.denied) > unknownTracked {
		b.denied = map[string]time.Time{}
	}
}
