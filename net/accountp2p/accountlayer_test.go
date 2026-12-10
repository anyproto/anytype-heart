package accountp2p

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/dnsserver"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/net/accountp2p/internal/account"
	"github.com/anyproto/anytype-heart/util/privatefile"
)

const testRelay = "https://relay.example"

func deviceID(t *testing.T) string {
	t.Helper()
	_, p, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	return p.PeerId()
}

type testDevice struct {
	*accountLayer
	id, ticket string
	mu         sync.Mutex
	peers      map[string]string
	exposed    int
	// observed is what the last list exposed said of itself
	observed bool
}

func (d *testDevice) lastObserved() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.observed
}

func (d *testDevice) knows(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.peers[id]
	return ok
}

func testLayer(t *testing.T, identity crypto.PrivKey, repo string, urls ...string) *testDevice {
	t.Helper()
	d := &testDevice{id: deviceID(t)}
	cfg := config.GlobalP2P{Enabled: true, RelayURLs: []string{testRelay}, PkarrRelayURLs: urls}
	a, err := newAccountLayer(identity, d.id, cfg, "isolated", repo, func() string { return d.ticket }, func(devices []deviceTicket, observed bool) {
		peers := make(map[string]string, len(devices))
		for _, dev := range devices {
			peers[dev.peerId] = dev.ticket
		}
		d.mu.Lock()
		d.peers = peers
		d.exposed++
		d.observed = observed
		d.mu.Unlock()
	})
	require.NoError(t, err)
	d.accountLayer = a
	return d
}

func (d *testDevice) online(t *testing.T) {
	var err error
	d.ticket, err = iroh.TicketForPeer(d.id, testRelay, false)
	require.NoError(t, err)
}

func TestDiscoveryWithEmptyAndUnavailableRelay(t *testing.T) {
	ctx := context.Background()
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	good := httptest.NewServer(dnsserver.New())
	defer good.Close()
	bad := httptest.NewServer(http.NotFoundHandler())
	bad.Close()
	a := testLayer(t, identity, t.TempDir(), good.URL, bad.URL)
	a.online(t)
	require.Error(t, a.cycle(ctx), "partial failure schedules a retry")
	b := testLayer(t, identity, t.TempDir(), good.URL, bad.URL)
	require.Error(t, b.cycle(ctx))
	require.Contains(t, b.peers, a.id, "a new device resolves before it has a ticket")
	require.Empty(t, b.ticket)

	// A store restart cannot erase a sibling or suppress repair while self is fresh.
	empty := httptest.NewServer(dnsserver.New())
	defer empty.Close()
	a.client, err = account.NewClient([]string{good.URL, empty.URL})
	require.NoError(t, err)
	require.NoError(t, a.cycle(ctx))
	fresh := testLayer(t, identity, "", empty.URL)
	require.NoError(t, fresh.cycle(ctx))
	require.Contains(t, fresh.peers, a.id)
}

func putTestRecord(t *testing.T, url string, keys *account.Keys, rec account.Record) *account.SignedPacket {
	t.Helper()
	c, err := account.NewClient([]string{url})
	require.NoError(t, err)
	p, err := account.Seal(keys, rec)
	require.NoError(t, err)
	require.NoError(t, c.PublishAll(context.Background(), p, []bool{true})[0])
	return p
}

func TestDivergentDiscoveryAndCache(t *testing.T) {
	ctx := context.Background()
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	s1 := httptest.NewServer(dnsserver.New())
	defer s1.Close()
	s2 := httptest.NewServer(dnsserver.New())
	defer s2.Close()
	dir := t.TempDir()
	a := testLayer(t, identity, dir, s1.URL, s2.URL)
	a.online(t)
	dev1, dev2, excluded := deviceID(t), deviceID(t), deviceID(t)
	now := time.Now().UTC().Truncate(time.Second)
	putTestRecord(t, s1.URL, a.keys, account.Record{Devices: []account.Device{{PeerId: dev1, Relay: testRelay, LastSeen: now}}})
	putTestRecord(t, s2.URL, a.keys, account.Record{Devices: []account.Device{{PeerId: dev2, Relay: testRelay, LastSeen: now}, {PeerId: excluded, Relay: "https://relay-fr-1.anytype.io", LastSeen: now}}})
	require.NoError(t, a.cycle(ctx))
	for _, url := range []string{s1.URL, s2.URL} {
		fresh := testLayer(t, identity, "", url)
		require.NoError(t, fresh.cycle(ctx))
		require.Len(t, fresh.peers, 3)
		require.Contains(t, fresh.peers, dev1)
		require.Contains(t, fresh.peers, dev2)
		require.NotContains(t, fresh.peers, excluded)
	}
	f, err := os.Open(a.cachePath)
	require.NoError(t, err)
	info, err := f.Stat()
	require.NoError(t, err)
	require.True(t, privatefile.IsPrivate(f, info))
	require.NoError(t, f.Close())
	restored := testLayer(t, identity, dir, s2.URL, s1.URL)
	require.Equal(t, a.cachePath, restored.cachePath)
	restored.loadCache()
	require.NotNil(t, restored.last)
	other := testLayer(t, identity, dir, s2.URL)
	other.loadCache()
	require.Nil(t, other.last)
	old := testLayer(t, identity, dir, s2.URL, s1.URL)
	old.now = func() time.Time { return now.Add(account.MaxAge + time.Hour) }
	old.loadCache()
	require.Nil(t, old.last)
	require.NoError(t, os.WriteFile(a.cachePath, []byte("corrupt"), 0600))
	restored.last = nil
	restored.loadCache()
	require.Nil(t, restored.last)
}

func TestDiscoveryCacheScopedToSelectedNetwork(t *testing.T) {
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	store := httptest.NewServer(dnsserver.New())
	repo := t.TempDir()
	writer := testLayer(t, identity, repo, store.URL)
	writer.online(t)
	require.NoError(t, writer.cycle(t.Context()))
	store.Close()
	other, err := newAccountLayer(identity, deviceID(t), writer.cfg, "other", repo, func() string { return "" }, func([]deviceTicket, bool) {})
	require.NoError(t, err)
	other.loadCache()
	require.Nil(t, other.last)
	require.Error(t, other.cycle(t.Context()))
	require.Zero(t, other.known)
}

func TestPublishPreservesDevicesOnOtherRelays(t *testing.T) {
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	store := httptest.NewServer(dnsserver.New())
	defer store.Close()
	a := testLayer(t, identity, "", store.URL)
	b := testLayer(t, identity, "", store.URL)
	a.online(t)
	b.cfg.RelayURLs = []string{"https://other.example"}
	b.ticket, err = iroh.TicketForPeer(b.id, b.cfg.RelayURLs[0], false)
	require.NoError(t, err)
	for _, d := range []*testDevice{a, b, a, b} {
		require.NoError(t, d.cycle(t.Context()))
		require.Empty(t, d.peers)
	}
	reader := testLayer(t, identity, "", store.URL)
	reader.cfg.RelayURLs = append(reader.cfg.RelayURLs, b.cfg.RelayURLs...)
	require.NoError(t, reader.cycle(t.Context()))
	require.Len(t, reader.peers, 2)
}

type conflictRelay struct {
	first, second *account.SignedPacket
	reads, puts   int
	proposed      *account.SignedPacket
}

func (c *conflictRelay) Close() {}

func (c *conflictRelay) ResolveAll(context.Context, account.PublicKey, func(*account.SignedPacket)) []account.RelayResult {
	c.reads++
	if c.reads == 1 {
		return []account.RelayResult{{Packet: c.first}, {}}
	}
	return []account.RelayResult{{Packet: c.proposed}, {Packet: c.second}}
}
func (c *conflictRelay) PublishAll(_ context.Context, p *account.SignedPacket, _ []bool) []error {
	c.puts++
	c.proposed = p
	if c.puts == 1 {
		return []error{nil, account.ErrStale}
	}
	return []error{nil, nil}
}

func TestCacheUsesOpenedPacketAtLatestTimestamp(t *testing.T) {
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	bad := httptest.NewServer(dnsserver.New())
	defer bad.Close()
	good := httptest.NewServer(dnsserver.New())
	defer good.Close()
	a := testLayer(t, identity, t.TempDir(), bad.URL, good.URL)
	a.online(t)
	now := time.Now().UTC().Truncate(time.Second)
	a.now = func() time.Time { return now }
	stamp := account.Timestamp(now.Add(time.Minute).UnixMicro())
	record := account.Record{Devices: []account.Device{{PeerId: a.id, Relay: homeRelay(a.ticket), LastSeen: now}}}
	valid, err := account.SealAt(a.keys, record, stamp)
	require.NoError(t, err)
	invalid, err := account.SealRaw(a.keys, []byte{0}, stamp)
	require.NoError(t, err)
	require.Equal(t, valid.Timestamp(), invalid.Timestamp())
	require.NoError(t, a.client.PublishAll(t.Context(), invalid, []bool{true, false})[0])
	require.NoError(t, a.client.PublishAll(t.Context(), valid, []bool{false, true})[1])

	require.ErrorIs(t, a.cycle(t.Context()), account.ErrBadRecord)
	a.last = nil
	a.loadCache()
	require.NotNil(t, a.last)
	require.Equal(t, valid.RelayPayload(), a.last.RelayPayload())
}

func TestSplitConflictRetry(t *testing.T) {
	for _, future := range []bool{false, true} {
		identity, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		a := testLayer(t, identity, t.TempDir(), "https://pkarr.example")
		a.online(t)
		first, second := deviceID(t), deviceID(t)
		record := func(peer string) account.Record {
			return account.Record{Devices: []account.Device{{PeerId: peer, Relay: testRelay, LastSeen: time.Now()}}}
		}
		c := new(conflictRelay)
		c.first, err = account.Seal(a.keys, record(first))
		require.NoError(t, err)
		b, err := account.Encode(record(second))
		require.NoError(t, err)
		if future {
			b[0]++
		}
		c.second, err = account.SealRaw(a.keys, b, 0)
		require.NoError(t, err)
		a.client = c
		require.NoError(t, a.cycle(context.Background()))
		require.Equal(t, 2, c.reads)
		require.Contains(t, a.peers, first)
		require.Contains(t, a.peers, second)
		if future {
			require.Equal(t, 1, c.puts)
			a.last = nil
			a.loadCache()
			rec, err := account.Open(a.keys, a.last)
			require.NoError(t, err)
			require.Equal(t, uint8(account.RecordVersion+1), rec.Version)
		} else {
			require.Equal(t, 2, c.puts)
			rec, err := account.Open(a.keys, c.proposed)
			require.NoError(t, err)
			require.Len(t, rec.Devices, 3)
		}
	}
}

func TestPKARRRefusesRedirect(t *testing.T) {
	var reached atomic.Int32
	dst := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer dst.Close()
	src := httptest.NewServer(http.RedirectHandler(dst.URL, 307))
	defer src.Close()
	sk, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a := testLayer(t, sk, "", src.URL)
	err = a.cycle(context.Background())
	require.Error(t, err)
	require.False(t, errors.Is(err, account.ErrStale))
	require.Zero(t, reached.Load())
}

func TestFirstValidRecordIsUsedBeforeSlowRelayAnswers(t *testing.T) {
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	good := httptest.NewServer(dnsserver.New())
	defer good.Close()
	release := make(chan struct{})
	var slowAsked atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowAsked.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.NotFound(w, r)
	}))
	defer slow.Close()

	writer := testLayer(t, identity, "", good.URL)
	writer.online(t)
	require.NoError(t, writer.cycle(t.Context()))

	reader := testLayer(t, identity, "", good.URL, slow.URL)
	done := make(chan error, 1)
	go func() { done <- reader.cycle(t.Context()) }()

	// the sibling is known while the slow relay still holds its answer back
	require.Eventually(t, func() bool { return reader.knows(writer.id) }, 5*time.Second, 5*time.Millisecond)
	require.EqualValues(t, 1, slowAsked.Load())
	select {
	case err := <-done:
		t.Fatalf("the cycle ended before the slow relay answered: %v", err)
	default:
	}
	close(release)
	require.NoError(t, <-done)
	require.True(t, reader.knows(writer.id))
}

func TestWithdrawRemovesOwnEntry(t *testing.T) {
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	store := httptest.NewServer(dnsserver.New())
	defer store.Close()
	a := testLayer(t, identity, "", store.URL)
	a.online(t)
	b := testLayer(t, identity, "", store.URL)
	b.online(t)
	require.NoError(t, a.cycle(t.Context()))
	require.NoError(t, b.cycle(t.Context()))

	reader := testLayer(t, identity, "", store.URL)
	require.NoError(t, reader.cycle(t.Context()))
	require.True(t, reader.knows(a.id))
	require.True(t, reader.knows(b.id))

	require.NoError(t, a.withdrawOnce(t.Context()))

	reader = testLayer(t, identity, "", store.URL)
	require.NoError(t, reader.cycle(t.Context()))
	require.False(t, reader.knows(a.id))
	require.True(t, reader.knows(b.id), "the withdrawal keeps the other devices")
	require.False(t, a.withdraw)
}

func TestOwnEntryIsPublishedOnlyOnceTheAccountIsReady(t *testing.T) {
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	store := httptest.NewServer(dnsserver.New())
	defer store.Close()
	sibling := testLayer(t, identity, "", store.URL)
	sibling.online(t)
	require.NoError(t, sibling.cycle(t.Context()))

	// given: a device that is still restoring the account
	var ready atomic.Bool
	restoring := testLayer(t, identity, "", store.URL)
	restoring.online(t)
	restoring.ready = ready.Load

	// when
	require.NoError(t, restoring.cycle(t.Context()))

	// then: it reads the record and can dial out, and is no entry itself
	require.True(t, restoring.knows(sibling.id))
	reader := testLayer(t, identity, "", store.URL)
	require.NoError(t, reader.cycle(t.Context()))
	require.False(t, reader.knows(restoring.id), "a device that is not ready published itself")
	require.True(t, reader.knows(sibling.id))

	// when: the account is ready
	ready.Store(true)
	require.NoError(t, restoring.cycle(t.Context()))

	// then
	reader = testLayer(t, identity, "", store.URL)
	require.NoError(t, reader.cycle(t.Context()))
	require.True(t, reader.knows(restoring.id))
}

// A device whose clock ran ahead when it published, and was corrected before
// it opted out, stamps its withdrawal earlier than its entry. A sibling that
// cached the entry must not bring it back.
func TestWithdrawalBeatsAnEntryStampedByAClockThatRanAhead(t *testing.T) {
	// given: a publishes five minutes ahead of the real time
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	store := httptest.NewServer(dnsserver.New())
	defer store.Close()
	real := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	at := func(d time.Duration) func() time.Time { return func() time.Time { return real.Add(d) } }
	a := testLayer(t, identity, "", store.URL)
	a.online(t)
	a.now = at(5 * time.Minute)
	require.NoError(t, a.cycle(t.Context()))
	// its sibling, whose clock is right, reads and caches that entry
	b := testLayer(t, identity, t.TempDir(), store.URL)
	b.online(t)
	b.now = at(time.Minute)
	require.NoError(t, b.cycle(t.Context()))
	require.True(t, b.knows(a.id))

	// when: a's clock is corrected and it opts out
	a.now = at(2 * time.Minute)
	require.NoError(t, a.withdrawOnce(t.Context()))

	// then: the sibling, which still holds the entry stamped later than the
	// withdrawal was made, takes the withdrawal
	for _, later := range []time.Duration{3 * time.Minute, 6 * time.Minute} {
		b.now = at(later)
		require.NoError(t, b.cycle(t.Context()))
		require.False(t, b.knows(a.id), "the cached entry came back %s in", later)
	}
	// and so does a device that reads the record after the sibling wrote it
	reader := testLayer(t, identity, "", store.URL)
	reader.now = at(7 * time.Minute)
	require.NoError(t, reader.cycle(t.Context()))
	require.False(t, reader.knows(a.id))
	require.True(t, reader.knows(b.id))
}

// relayRecord reads the record one relay holds.
func relayRecord(t *testing.T, url string, keys *account.Keys) account.Record {
	t.Helper()
	c, err := account.NewClient([]string{url})
	require.NoError(t, err)
	results := c.ResolveAll(t.Context(), keys.Public(), nil)
	require.NoError(t, results[0].Err)
	require.NotNil(t, results[0].Packet)
	rec, err := account.Open(keys, results[0].Packet)
	require.NoError(t, err)
	return rec
}

// Twelve siblings stamped in the same second as the withdrawal, whose ids
// sort before this device's, fill the record. The cap used to drop the
// tombstone, and the withdrawal was settled all the same.
func TestWithdrawalKeepsItsTombstoneWhenTheRecordIsFull(t *testing.T) {
	for _, tc := range []struct {
		name string
		// ownEntryOnSecondRelay: a second relay holds this device's live
		// entry, so the pass publishes; otherwise the only relay holds the
		// twelve siblings already, so the pass finds nothing to repair
		ownEntryOnSecondRelay bool
	}{
		{name: "the relay holds the twelve siblings already"},
		{name: "a second relay holds the live entry of this device", ownEntryOnSecondRelay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			identity, _, err := crypto.GenerateRandomEd25519KeyPair()
			require.NoError(t, err)
			first := httptest.NewServer(dnsserver.New())
			t.Cleanup(first.Close)
			urls := []string{first.URL}
			if tc.ownEntryOnSecondRelay {
				second := httptest.NewServer(dnsserver.New())
				t.Cleanup(second.Close)
				urls = append(urls, second.URL)
			}
			ids := make([]string, account.MaxDevices+1)
			for i := range ids {
				ids[i] = deviceID(t)
			}
			slices.Sort(ids)
			self := ids[account.MaxDevices]
			now := time.Now().UTC().Truncate(time.Second)
			a := testLayer(t, identity, "", urls...)
			a.id, a.self = self, self
			a.now = func() time.Time { return now }
			siblings := make([]account.Device, 0, account.MaxDevices)
			for _, id := range ids[:account.MaxDevices] {
				siblings = append(siblings, account.Device{PeerId: id, Relay: testRelay, LastSeen: now})
			}
			putTestRecord(t, first.URL, a.keys, account.Record{Devices: siblings})
			if tc.ownEntryOnSecondRelay {
				putTestRecord(t, urls[1], a.keys, account.Record{Devices: []account.Device{{PeerId: self, Relay: testRelay, LastSeen: now.Add(-time.Minute)}}})
			}
			want := account.Device{PeerId: self, Relay: account.WithdrawnRelay, LastSeen: now}

			// when
			err = a.withdrawOnce(t.Context())

			// then: the withdrawal is settled, and every relay holds the
			// tombstone in a full record
			require.NoError(t, err)
			for _, url := range urls {
				got := relayRecord(t, url, a.keys)
				assert.Contains(t, got.Devices, want, "relay %s", url)
				assert.Len(t, got.Devices, account.MaxDevices, "relay %s", url)
			}
		})
	}
}

// cutShortRelay answers a lookup with one packet and then the lookup is cut
// short, as when the app goes to the background while another relay has not
// answered yet.
type cutShortRelay struct {
	packet *account.SignedPacket
	cancel context.CancelFunc
	puts   int
}

func (c *cutShortRelay) Close() {}

func (c *cutShortRelay) ResolveAll(_ context.Context, _ account.PublicKey, early func(*account.SignedPacket)) []account.RelayResult {
	early(c.packet)
	c.cancel()
	return []account.RelayResult{{Err: context.Canceled}, {Err: context.Canceled}}
}

func (c *cutShortRelay) PublishAll(_ context.Context, _ *account.SignedPacket, writable []bool) []error {
	c.puts++
	return make([]error, len(writable))
}

func TestANewerRecordVersionIsRememberedWhenTheLookupIsCutShort(t *testing.T) {
	// given: one relay answers with a record of a later version, and the
	// lookup ends before the other relay answered
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a := testLayer(t, identity, t.TempDir(), "https://pkarr.example")
	a.online(t)
	plain, err := account.Encode(account.Record{Devices: []account.Device{{PeerId: deviceID(t), Relay: testRelay, LastSeen: time.Now()}}})
	require.NoError(t, err)
	plain[0]++
	newer, err := account.SealRaw(a.keys, plain, 0)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	relay := &cutShortRelay{packet: newer, cancel: cancel}
	a.client = relay

	// when
	require.Error(t, a.cycle(ctx))

	// then: the device knows of the later version, also after a restart, so
	// its next cycle does not publish this version over it
	require.NotNil(t, a.last)
	a.last = nil
	a.loadCache()
	require.NotNil(t, a.last)
	rec, err := account.Open(a.keys, a.last)
	require.NoError(t, err)
	assert.Equal(t, uint8(account.RecordVersion+1), rec.Version)
	assert.Zero(t, relay.puts)
}
