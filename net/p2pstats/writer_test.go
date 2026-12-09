package p2pstats

import (
	"context"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// sentWindow is what the tests compare of an event.
type sentWindow struct {
	Day     string
	Version string
	Dials   string
}

func sentWindows(t *testing.T, fx *fixture) []sentWindow {
	t.Helper()
	var out []sentWindow
	for _, ev := range fx.sender.events() {
		props := wire(t, ev)
		w := sentWindow{
			Day:     string(props["collection_day"].GetStringBytes()),
			Version: string(props["collected_version"].GetStringBytes()),
		}
		if v, ok := props["dial_ok_stable"]; ok {
			w.Dials = v.String()
		}
		out = append(out, w)
	}
	return out
}

func TestWindowIsOneUTCDay(t *testing.T) {
	t.Run("nothing is sent while the day lasts", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.DialSettled(p2pobs.DialOKStable, time.Second)

		// when: the check at a session start, and the hourly ones
		fx.check(true)
		fx.clock.advance(11 * time.Hour)
		fx.check(true)

		// then: a checkpoint, and no event
		assert.Empty(t, fx.sender.events())
		assert.Equal(t, uint32(1), fx.store.stored(t).Counters.Dials[p2pobs.DialOKStable])
	})
	t.Run("the first check after the day ends sends the window and starts the next", func(t *testing.T) {
		// given: two dials on day one
		fx := newFixture(t)
		fx.DialSettled(p2pobs.DialOKStable, time.Second)
		fx.DialSettled(p2pobs.DialOKStable, time.Second)
		fx.check(true)
		want := []sentWindow{{Day: "2026-12-09", Version: testVersion, Dials: "2"}}

		// when: a check on day two, and one more dial after it
		fx.clock.advance(13 * time.Hour)
		fx.check(true)
		fx.DialSettled(p2pobs.DialOKStable, time.Second)
		fx.check(true)

		// then: day one is sent once, and day two holds only its own
		assert.Equal(t, want, sentWindows(t, fx))
		stored := fx.store.stored(t)
		assert.Equal(t, "2026-12-10", stored.Day)
		assert.Equal(t, uint32(1), stored.Counters.Dials[p2pobs.DialOKStable])
	})
	t.Run("time is split at midnight", func(t *testing.T) {
		// given: a Space on its node from noon on
		fx := newFixture(t)
		fx.SpaceRoute("space", 1, p2pobs.CoverageNode)

		// when: the first check comes at 01:00 of the next day
		fx.clock.advance(13 * time.Hour)
		fx.check(true)

		// then: twelve hours belong to the day that closed, one to the new
		props := wire(t, fx.sender.events()[0])
		assert.Equal(t, "720", props["cov_node_min"].String())
		assert.Equal(t, int64(time.Hour), fx.store.stored(t).Counters.CoverageNs[p2pobs.CoverageNode])
	})
	t.Run("a window found at the start that is of an earlier day is sent at the first check", func(t *testing.T) {
		// given: the app last ran three days ago
		old := newWindow("2026-12-06", testVersion, testRelays)
		old.Counters.Dials[p2pobs.DialOKStable] = 5
		old.Counters.CoverageNs[p2pobs.CoverageNode] = int64(time.Hour)
		fx := newFixture(t, withStored(t, old))
		want := []sentWindow{{Day: "2026-12-06", Version: testVersion, Dials: "5"}}

		// when
		fx.check(true)

		// then: with what it counted then, and none of the days in between
		assert.Equal(t, want, sentWindows(t, fx))
		assert.Equal(t, "60", wire(t, fx.sender.events()[0])["cov_node_min"].String())
		assert.Equal(t, "2026-12-09", fx.store.stored(t).Day)
	})
	t.Run("a window of the same day goes on after a restart", func(t *testing.T) {
		// given
		before := newWindow("2026-12-09", testVersion, testRelays)
		before.Counters.Dials[p2pobs.DialOKStable] = 5
		fx := newFixture(t, withStored(t, before))

		// when
		fx.DialSettled(p2pobs.DialOKStable, time.Second)
		fx.check(true)

		// then
		assert.Empty(t, fx.sender.events())
		assert.Equal(t, uint32(6), fx.store.stored(t).Counters.Dials[p2pobs.DialOKStable])
	})
}

func TestWindowClosesEarlyOnAVersionChange(t *testing.T) {
	// given: a window of today that an earlier version collected
	const oldVersion = "desktop:0.49.0/middle:v0.44.0"
	before := newWindow("2026-12-09", oldVersion, testRelays)
	before.Counters.Dials[p2pobs.DialOKStable] = 3
	fx := newFixture(t, withStored(t, before))
	want := []sentWindow{{Day: "2026-12-09", Version: oldVersion, Dials: "3"}}

	// when
	fx.check(true)
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.check(true)

	// then: it is sent under the version that collected it
	assert.Equal(t, want, sentWindows(t, fx))
	stored := fx.store.stored(t)
	assert.Equal(t, testVersion, stored.Version)
	assert.Equal(t, uint32(1), stored.Counters.Dials[p2pobs.DialOKStable])
}

func TestStaleCheckpointDoesNotRestoreARotatedWindow(t *testing.T) {
	// given: a checkpoint of day one that was taken and not written yet
	fx := newFixture(t)
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.mu.Lock()
	late := checkpoint{win: fx.win, gen: fx.gen}
	fx.mu.Unlock()

	// when: the window is rotated and sent, and then the checkpoint is written
	fx.clock.advance(13 * time.Hour)
	fx.check(true)
	require.Len(t, fx.sender.events(), 1)
	require.NoError(t, fx.writeCheckpoint(context.Background(), late))

	// then: the stored window is day two's, not the one that was sent
	stored := fx.store.stored(t)
	assert.Equal(t, "2026-12-10", stored.Day)
	assert.Zero(t, stored.Counters.Dials[p2pobs.DialOKStable])
}

func TestWithoutConsentNothingIsKept(t *testing.T) {
	// given: a window an earlier run stored, and a device without consent
	before := newWindow("2026-12-08", testVersion, testRelays)
	before.Counters.Dials[p2pobs.DialOKStable] = 5
	fx := newFixture(t, withStored(t, before), withoutConsent)

	// when: everything is reported, checked and closed
	feedEverything(fx.Collector, 3)
	fx.clock.advance(48 * time.Hour)
	fx.check(true)
	require.NoError(t, fx.Close(context.Background()))

	// then
	assert.Empty(t, fx.store.bytes(), "the stored window was not deleted")
	assert.Zero(t, fx.store.saves)
	assert.Empty(t, fx.sender.events())
	assert.Equal(t, Window{}, fx.win, "something was recorded")
}

func TestCloseSendsNothing(t *testing.T) {
	// given: a window whose day is over, which the next check would send
	fx := newFixture(t)
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.clock.advance(48 * time.Hour)

	// when
	require.NoError(t, fx.Close(context.Background()))

	// then: a checkpoint, and no event
	assert.Empty(t, fx.sender.events())
	stored := fx.store.stored(t)
	assert.Equal(t, "2026-12-09", stored.Day)
	assert.Equal(t, uint32(1), stored.Counters.Dials[p2pobs.DialOKStable])
}

func TestBackgroundAsksForACheckpoint(t *testing.T) {
	// given
	fx := newFixture(t, onMobile)
	asked := 0
	fx.Collector.kick = func() { asked++ }
	fx.AccountActive(true)
	require.Zero(t, asked)

	// when
	fx.AccountActive(false)

	// then
	assert.Equal(t, 1, asked)
}

// feedEverything reports every kind of fact n times.
func feedEverything(r p2pobs.Recorder, n int) {
	for i := 0; i < n; i++ {
		gen := uint64(i + 1)
		id := "peer-" + strconv.Itoa(i)
		r.AccountActive(true)
		r.NetworkType(p2pobs.Network(i % int(p2pobs.NumNetworks)))
		r.Adoption(p2pobs.Adoption(i % int(p2pobs.NumAdoption)))
		r.WithdrawalPending(day1.Add(-72 * time.Hour))
		r.SessionStarted(0)
		r.EndpointOpenAttempt()
		r.EndpointOpenFailed(p2pobs.EndpointStage(i % int(p2pobs.NumEndpointStages)))
		r.EndpointOpened()
		r.HomeRelay(i%2 == 0)
		r.RecordTickets(i)
		r.LANProof(id, true)
		r.LANConn(id, gen, true)
		r.LANTakeover()
		r.DialStarted()
		r.DialSettled(p2pobs.DialOutcome(i%int(p2pobs.NumDialOutcomes)), time.Duration(i)*time.Second)
		r.Planned(p2pobs.Plan{NoHomeRelay: i%2 == 0, RateLimited: i%3 == 0, Dialable: i, Considered: i, Backoff: i, Pending: i, Capacity: i, LANPooled: i})
		r.IncomingFilter(p2pobs.IncomingResult(i % int(p2pobs.NumIncomingResults)))
		r.HandshakeFilter(p2pobs.HandshakeResult(i % int(p2pobs.NumHandshakeResults)))
		r.DeviceLive(id, gen, i%2 == 0)
		r.SpaceRoute("space-"+strconv.Itoa(i%4), gen, p2pobs.Coverage(i%int(p2pobs.NumCoverage)))
		r.FileRead(p2pobs.FileResult(i%int(p2pobs.NumFileResults)), p2pobs.BackupClass(i%int(p2pobs.NumBackupClasses)), i)
		r.DeviceReadFailed(p2pobs.DeviceReadError(i % int(p2pobs.NumDeviceReadErrors)))
		r.HeadSyncRound(p2pobs.HeadSyncResult(i%int(p2pobs.NumHeadSyncResults)), int64(i))
		r.Lookup(p2pobs.LookupOutcome(i%int(p2pobs.NumLookupOutcomes)), p2pobs.CacheEvidence(i%3), time.Duration(i)*time.Second, i%2 == 0)
		r.WithdrawalLookup()
		r.RelayGet(i%10-1, p2pobs.RelayGetResult(i%int(p2pobs.NumRelayGetResults)), time.Duration(i)*time.Second)
		r.RelayPut(i%10-1, p2pobs.RelayPutResult(i%int(p2pobs.NumRelayPutResults)))
		r.LANConn(id, gen, false)
		r.LANProof(id, false)
		r.DeviceGone(id, gen)
		r.SpaceClosed("space-"+strconv.Itoa(i%4), gen)
		r.WakeGap(time.Duration(i) * time.Millisecond)
		r.EndpointClosed(gen)
		r.RecordReset()
		r.SessionEnded(p2pobs.SessionEnd(i % 3))
		r.AccountActive(false)
	}
}

// TestCallbacksNeverWaitForTheWriter is the contract of the hot path: a
// Recorder call does not wait for the database or the sender, whatever the
// writer is doing, and membership may change from any number of goroutines
// at once.
func TestCallbacksNeverWaitForTheWriter(t *testing.T) {
	// given: a writer that is stuck in the database, in the middle of a
	// rotation, for as long as the test says
	fx := newFixture(t)
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.clock.advance(48 * time.Hour)
	inSave, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	fx.store.beforeSave = func() {
		once.Do(func() { close(inSave) })
		<-release
	}
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		fx.check(true)
	}()
	<-inSave

	// when: every kind of fact is reported from many goroutines meanwhile
	const reporters = 8
	reported := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < reporters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			feedEverything(fx.Collector, 50)
		}()
	}
	go func() {
		wg.Wait()
		close(reported)
	}()

	// then: they all return while the writer is still stuck
	select {
	case <-reported:
	case <-time.After(10 * time.Second):
		t.Fatal("a Recorder call waited for the writer")
	}
	select {
	case <-writerDone:
		t.Fatal("the writer was not stuck: the test proved nothing")
	default:
	}
	close(release)
	<-writerDone
}

// TestCollectorCannotReachThePool pins the other half of the contract by the
// imports: what the collector cannot name, it cannot call from a callback.
func TestCollectorCannotReachThePool(t *testing.T) {
	forbidden := []string{
		"github.com/anyproto/any-sync/net/pool",
		"github.com/anyproto/any-sync/net/peer",
		"github.com/anyproto/any-sync/net/peerservice",
		"github.com/anyproto/anytype-heart/net/accountp2p",
		"github.com/anyproto/anytype-heart/space",
		"github.com/anyproto/anytype-heart/core",
	}
	for dir, heartAllowed := range map[string]bool{".": true, "p2pobs": false} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		require.NotEmpty(t, files)
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			src, err := os.ReadFile(file)
			require.NoError(t, err)
			parsed, err := parser.ParseFile(token.NewFileSet(), file, src, parser.ImportsOnly)
			require.NoError(t, err)
			for _, imp := range parsed.Imports {
				path, err := strconv.Unquote(imp.Path.Value)
				require.NoError(t, err)
				for _, bad := range forbidden {
					assert.False(t, path == bad || strings.HasPrefix(path, bad+"/"), "%s imports %s", file, path)
				}
				if !heartAllowed {
					assert.False(t, strings.HasPrefix(path, "github.com/anyproto/anytype-heart/"), "the leaf package %s imports Heart's %s", file, path)
				}
			}
		}
	}
}
