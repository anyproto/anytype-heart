package p2pstats

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fastjson"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// maximalWindow has every counter set, so its event carries every property.
func maximalWindow(t *testing.T) Window {
	t.Helper()
	w := newWindow("2026-12-09", testVersion, testRelays)
	// every number of the document becomes a large one: the stored form is
	// rewritten, which also covers a counter added later
	data, err := encodeWindow(&w)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	var fill func(v any) any
	fill = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				x[k] = fill(e)
			}
			return x
		case []any:
			for i, e := range x {
				x[i] = fill(e)
			}
			return x
		case float64:
			return float64(4_000_000_000)
		}
		return v
	}
	counters := fill(doc["counters"]).(map[string]any)
	counters["adoption"] = float64(p2pobs.AdoptionNetworkUnavailable)
	counters["devicesKnown"] = float64(2)
	counters["withdrawalPending"] = true
	counters["withdrawalPendingSets"] = float64(maxWithdrawalPendingSets)
	for _, key := range []string{"coverageNs", "adoptionNs"} {
		for i := range counters[key].([]any) {
			counters[key].([]any)[i] = float64(int64(1000 * time.Hour))
		}
	}
	for _, key := range []string{"relayUpNs", "relayDownNs", "unopenedNs"} {
		counters[key] = float64(int64(1000 * time.Hour))
	}
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	filled, err := decodeWindow(data)
	require.NoError(t, err)
	return *filled
}

// withRelays is the window as one that was collected with that many relays
// in the packaged list.
func withRelays(w Window, relays int) *Window {
	w.Relays = relays
	return &w
}

func TestEveryPropertyIsInTheSchema(t *testing.T) {
	// The packaged list grows: with every number of relays it may have, the
	// event that carries everything has exactly the keys of the schema.
	for _, relays := range []int{0, 1, config.PackagedGlobalP2PRelays(), 5, maxPackagedRelays} {
		t.Run(fmt.Sprintf("%d relays in the packaged list", relays), func(t *testing.T) {
			// given: the event that carries everything
			w := maximalWindow(t)
			allowed := schema(relays)

			// when
			props := wire(t, newEvent(withRelays(w, relays)))

			// then: exactly the keys the schema lists, each of its type
			got := make([]string, 0, len(props))
			for key := range props {
				got = append(got, key)
			}
			want := make([]string, 0, len(allowed))
			for key := range allowed {
				want = append(want, key)
			}
			sort.Strings(got)
			sort.Strings(want)
			assert.Equal(t, want, got)
			for key, value := range props {
				assertAllowed(t, allowed, key, value)
			}
		})
	}
}

func TestARelayAddedToThePackagedListAddsItsKeys(t *testing.T) {
	// given
	today := config.PackagedGlobalP2PRelays()
	require.Positive(t, today, "the packaged network names no account-record relay")
	require.LessOrEqual(t, today, maxPackagedRelays, "the stored document has no room for the packaged list")
	now, grown := schema(today), schema(today+1)
	perRelay := int(p2pobs.NumRelayGetResults) + len(histSuffixes) + int(p2pobs.NumRelayPutResults)
	wantNew := []string{}
	for key := range schema(1) {
		if strings.HasPrefix(key, "relay_0_") {
			wantNew = append(wantNew, strings.Replace(key, "relay_0_", fmt.Sprintf("relay_%d_", today), 1))
		}
	}

	// when
	added := []string{}
	for key := range grown {
		if _, known := now[key]; !known {
			added = append(added, key)
		}
	}

	// then: the keys of one more relay, and nothing else
	assert.Len(t, added, perRelay)
	assert.ElementsMatch(t, wantNew, added)
	for key := range now {
		assert.Contains(t, grown, key)
	}
}

var (
	keyPattern = regexp.MustCompile(`^[a-z0-9_]{1,48}$`)
	dayPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// assertAllowed checks one property of an event against the schema: a known
// key, a value of its type, within its bounds.
func assertAllowed(t *testing.T, allowed map[string]propSpec, key string, value *fastjson.Value) {
	t.Helper()
	spec, known := allowed[key]
	if !assert.True(t, known, "property %q is not in the schema", key) {
		return
	}
	assert.Regexp(t, keyPattern, key)
	switch spec.kind {
	case propCount:
		n, err := value.Uint64()
		if assert.NoError(t, err, "%s is not a count: %s", key, value) {
			assert.LessOrEqual(t, n, uint64(1)<<53, "%s does not fit a JSON number", key)
		}
	case propFlag:
		assert.Contains(t, []fastjson.Type{fastjson.TypeTrue, fastjson.TypeFalse}, value.Type(), key)
	case propEnum:
		assert.Contains(t, spec.enums, string(value.GetStringBytes()), key)
	case propDay:
		assert.Regexp(t, dayPattern, string(value.GetStringBytes()), key)
	case propVersion:
		assert.Regexp(t, versionPattern, string(value.GetStringBytes()), key)
	default:
		t.Errorf("%s: unknown kind", key)
	}
}

// TestMaximalEventSize measures the event that carries every property, with
// the relays the packaged network has today. The numbers are the ones to
// weigh against the backend's limits; the bounds here only catch a property
// family that grew without anybody looking. A relay added to the packaged
// list adds 16 properties and about 500 bytes.
func TestMaximalEventSize(t *testing.T) {
	// given
	w := maximalWindow(t)
	relays := config.PackagedGlobalP2PRelays()

	// when
	ev := newEvent(withRelays(w, relays))
	arena := &fastjson.Arena{}
	size := len((*fastjson.Value)(ev.MarshalFastJson(arena)).MarshalTo(nil))
	t.Logf("maximal event with %d packaged relays: %d properties, %d bytes", relays, len(ev.props), size)

	// then
	assert.Equal(t, len(schema(relays)), len(ev.props))
	assert.LessOrEqual(t, len(ev.props), 213+16*relays)
	assert.LessOrEqual(t, size, 7500+600*relays)
}

func TestTypicalEventOmitsWhatDidNotHappen(t *testing.T) {
	// given: a desktop on which one device connected once
	fx := newFixture(t)
	fx.Adoption(p2pobs.AdoptionOn)
	fx.RecordTickets(1)
	fx.SessionStarted(0)
	fx.DialStarted()
	fx.DeviceLive("sibling", 1, false)
	fx.DialSettled(p2pobs.DialOKStable, 700*time.Millisecond)
	fx.SessionEnded(p2pobs.SessionEndStopped)
	want := []string{
		"adoption", "collected_version", "collection_day", "devices_known",
		"dial_handshake_ms_le1000", "dial_handshake_ms_n", "dial_ok_stable",
		"s_first_ms_le500", "s_first_ms_n", "s_iroh_unknown", "s_nolan_iroh", "schema",
	}

	// when
	fx.clock.advance(24 * time.Hour)
	fx.check(true)

	// then
	props := wire(t, fx.sender.events()[0])
	got := make([]string, 0, len(props))
	for key := range props {
		// the minutes of the day it ran are there as well
		if !strings.HasSuffix(key, "_min") {
			got = append(got, key)
		}
	}
	sort.Strings(got)
	assert.Equal(t, want, got)
	assert.Equal(t, "on", string(props["adoption"].GetStringBytes()))
	assert.Equal(t, "1", string(props["devices_known"].GetStringBytes()))
}

func TestExposureIsRoundedToMinutesOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want uint64
	}{
		{0, 0}, {29 * time.Second, 0}, {30 * time.Second, 1}, {89 * time.Second, 1}, {90 * time.Second, 2}, {time.Hour, 60},
	} {
		assert.Equal(t, tc.want, minutes(int64(tc.d)), tc.d.String())
	}
}

func TestWithdrawalPendingIsAFlagAndACount(t *testing.T) {
	for _, tc := range []struct {
		name string
		owed bool
		sets uint32
		want map[string]string
	}{
		{name: "nothing owed", want: map[string]string{}},
		{name: "owed on two relay sets", owed: true, sets: 2, want: map[string]string{"withdrawal_pending": "true", "withdrawal_pending_sets": "2"}},
		{name: "owed everywhere, on no named relay set", owed: true, want: map[string]string{"withdrawal_pending": "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			w := newWindow("2026-12-09", testVersion, testRelays)
			w.Counters.WithdrawalPending, w.Counters.WithdrawalPendingSets = tc.owed, tc.sets

			// when
			props := wire(t, newEvent(&w))

			// then
			got := map[string]string{}
			for key, v := range props {
				if strings.HasPrefix(key, "withdrawal_pending") {
					got[key] = v.String()
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestStoredWindowIsTheTypedDocumentOnly(t *testing.T) {
	valid := newWindow("2026-12-09", testVersion, testRelays)
	data, err := encodeWindow(&valid)
	require.NoError(t, err)
	mutate := func(edit func(doc map[string]any)) []byte {
		var doc map[string]any
		require.NoError(t, json.Unmarshal(data, &doc))
		edit(doc)
		out, err := json.Marshal(doc)
		require.NoError(t, err)
		return out
	}
	t.Run("the document as it is written", func(t *testing.T) {
		got, err := decodeWindow(data)
		require.NoError(t, err)
		assert.Equal(t, &valid, got)
	})
	t.Run("as many withdrawal sets as are ever counted", func(t *testing.T) {
		doc := mutate(func(doc map[string]any) {
			doc["counters"].(map[string]any)["withdrawalPending"] = true
			doc["counters"].(map[string]any)["withdrawalPendingSets"] = maxWithdrawalPendingSets
		})
		got, err := decodeWindow(doc)
		require.NoError(t, err)
		assert.Equal(t, uint32(maxWithdrawalPendingSets), got.Counters.WithdrawalPendingSets)
	})
	for name, doc := range map[string][]byte{
		"a field the document does not have":        mutate(func(doc map[string]any) { doc["peerId"] = "12D3KooW" }),
		"a counter field it does not have":          mutate(func(doc map[string]any) { doc["counters"].(map[string]any)["lastError"] = "dial tcp 10.0.0.1:443" }),
		"text where a number belongs":               mutate(func(doc map[string]any) { doc["counters"].(map[string]any)["inboundLive"] = "12D3KooW" }),
		"a day that is not a date":                  mutate(func(doc map[string]any) { doc["collection_day"] = "https://relay.example" }),
		"a version that is an address":              mutate(func(doc map[string]any) { doc["collected_version"] = "https://relay.example/pkarr" }),
		"a version that is an address and its port": mutate(func(doc map[string]any) { doc["collected_version"] = "192.0.2.1:4006/middle:v1" }),
		"no counters":                               mutate(func(doc map[string]any) { doc["counters"] = nil }),
		"a counter that is missing":                 mutate(func(doc map[string]any) { delete(doc["counters"].(map[string]any), "inboundLive") }),
		"a family that is too short":                mutate(func(doc map[string]any) { doc["counters"].(map[string]any)["dials"] = []int{1, 2} }),
		"a family that is too long":                 mutate(func(doc map[string]any) { doc["counters"].(map[string]any)["planCalls"] = []int{1, 2, 3, 4} }),
		"more relays than there is room for":        mutate(func(doc map[string]any) { doc["relays"] = 99 }),
		"another schema":                            mutate(func(doc map[string]any) { doc["schema"] = 2 }),
		"an adoption state that is none":            mutate(func(doc map[string]any) { doc["counters"].(map[string]any)["adoption"] = 9 }),
		"a negative duration":                       mutate(func(doc map[string]any) { doc["counters"].(map[string]any)["relayUpNs"] = -1 }),
		"more withdrawal sets than are ever counted": mutate(func(doc map[string]any) {
			doc["counters"].(map[string]any)["withdrawalPending"] = true
			doc["counters"].(map[string]any)["withdrawalPendingSets"] = maxWithdrawalPendingSets + 1
		}),
		"not a document": []byte(`"12D3KooW"`),
	} {
		t.Run(name+" is refused", func(t *testing.T) {
			_, err := decodeWindow(doc)
			require.ErrorIs(t, err, errInvalidWindow)
		})
	}
	t.Run("a stored document that is refused is not carried on", func(t *testing.T) {
		// given
		fx := newFixture(t, func(fx *fixture) {
			fx.store.data = mutate(func(doc map[string]any) { doc["peerId"] = "12D3KooW" })
		})

		// when
		fx.DialSettled(p2pobs.DialOKStable, time.Second)
		fx.check(true)

		// then: a new window took its place
		assert.Empty(t, fx.sender.events())
		assert.False(t, bytes.Contains(fx.store.bytes(), []byte("12D3KooW")))
		assert.Equal(t, uint32(1), fx.store.stored(t).Counters.Dials[p2pobs.DialOKStable])
	})
}

// TestNoIdentifierLeavesTheCollector feeds the collector what the producers
// hold (peer ids, Space ids, relay indices out of range) and checks what is
// stored and what is sent: only the typed document, only properties of the
// schema, and none of those strings.
func TestNoIdentifierLeavesTheCollector(t *testing.T) {
	// given
	secrets := []string{"12D3KooWPeerIdOfASibling", "bafyreispaceid.35ks"}
	fx := newFixture(t)
	fx.Adoption(p2pobs.AdoptionOn)
	fx.SessionStarted(0)
	fx.LANProof("12D3KooWPeerIdOfASibling", true)
	fx.LANConn("12D3KooWPeerIdOfASibling", 1, true)
	fx.DeviceLive("12D3KooWPeerIdOfASibling", 1, true)
	fx.SpaceRoute("bafyreispaceid.35ks", 1, p2pobs.CoverageDevice)
	fx.RelayGet(9999, p2pobs.RelayGetError, time.Second)
	fx.RelayGet(p2pobs.RelayCustom, p2pobs.RelayGetOK, time.Second)
	feedEverything(fx.Collector, 40)

	// when: a checkpoint, then the window is sent
	fx.check(true)
	stored := fx.store.bytes()
	fx.clock.advance(24 * time.Hour)
	fx.check(true)
	require.Len(t, fx.sender.events(), 1)
	ev := fx.sender.events()[0]
	arena := &fastjson.Arena{}
	sent := (*fastjson.Value)(ev.MarshalFastJson(arena)).MarshalTo(nil)

	// then
	_, err := decodeWindow(stored)
	require.NoError(t, err, "what is stored is not the typed document")
	allowed := schema(testRelays)
	for key, value := range wire(t, ev) {
		assertAllowed(t, allowed, key, value)
	}
	for _, secret := range secrets {
		assert.NotContains(t, string(stored), secret, "stored")
		assert.NotContains(t, string(sent), secret, "sent")
	}
}

func TestWindowStoreInTheCommonDatabase(t *testing.T) {
	ctx := context.Background()
	open := func(t *testing.T) windowStore {
		db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "common.db"), nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		store, err := newWindowStore(db)
		require.NoError(t, err)
		return store
	}
	t.Run("nothing is stored at first, and deleting nothing is no error", func(t *testing.T) {
		// given
		store := open(t)

		// when
		_, found, err := store.Load(ctx)

		// then
		require.NoError(t, err)
		assert.False(t, found)
		require.NoError(t, store.Delete(ctx))
	})
	t.Run("a window comes back as it was saved, the last one saved", func(t *testing.T) {
		// given
		store := open(t)
		first := newWindow("2026-12-08", testVersion, testRelays)
		want := maximalWindow(t)

		// when
		require.NoError(t, store.Save(ctx, &first))
		require.NoError(t, store.Save(ctx, &want))
		got, found, err := store.Load(ctx)

		// then
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, &want, got)
	})
	t.Run("a deleted window is gone", func(t *testing.T) {
		// given
		store := open(t)
		w := newWindow("2026-12-08", testVersion, testRelays)
		require.NoError(t, store.Save(ctx, &w))

		// when
		require.NoError(t, store.Delete(ctx))
		_, found, err := store.Load(ctx)

		// then
		require.NoError(t, err)
		assert.False(t, found)
	})
}

func TestCollectedVersion(t *testing.T) {
	for _, tc := range []struct {
		name, appVersion, want string
	}{
		{"the app version of the first app of a process", testAppVersion, testVersion},
		{"the same build after an account restart, with the any-sync part empty", testVersion + "/any-sync:", testVersion},
		{"a client without a version of its own", "cli/middle:v0.45.0/any-sync:v1", "cli/middle:v0.45.0"},
		{"an address", "https://relay.example/pkarr", versionUnknown},
		{"a host and a path", "relay.example/pkarr", versionUnknown},
		{"an address with its port as the client", "192.0.2.1:4006/middle:v1", versionUnknown},
		{"a host name as the client", "relay.example:443/middle:v1", versionUnknown},
		{"characters a version does not have", "ios:1.2(3)/middle:v1", versionUnknown},
		{"too long", strings.Repeat("9", 500) + "/middle:v1", versionUnknown},
		{"nothing", "", versionUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// when
			got := collectedVersion(tc.appVersion)

			// then
			assert.Equal(t, tc.want, got)
			assert.Regexp(t, versionPattern, got)
		})
	}
}

func TestWindow_CoverageGrowsAtTheEnd(t *testing.T) {
	t.Run("a persisted window whose coverageNs has 5 entries still loads", func(t *testing.T) {
		// given: a window written before the read-only node had a slot of its own
		w := newWindow("2026-12-09", testVersion, testRelays)
		for route := range w.Counters.CoverageNs {
			w.Counters.CoverageNs[route] = int64(route+1) * int64(time.Minute)
		}
		data, err := encodeWindow(&w)
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, json.Unmarshal(data, &doc))
		counters := doc["counters"].(map[string]any)
		older := counters["coverageNs"].([]any)
		require.Len(t, older, int(p2pobs.NumCoverage))
		counters["coverageNs"] = older[:5]
		data, err = json.Marshal(doc)
		require.NoError(t, err)
		want := w.Counters.CoverageNs
		want[p2pobs.CoverageNodeReadOnly] = 0

		// when
		loaded, err := decodeWindow(data)

		// then: the five keep their slots, the new one starts empty
		require.NoError(t, err)
		assert.Equal(t, want, loaded.Counters.CoverageNs)
	})
	t.Run("a window that lacks more than that one entry, or lacks another one, is still no whole document", func(t *testing.T) {
		for name, cut := range map[string]func(counters map[string]any){
			"two coverage entries less": func(counters map[string]any) {
				counters["coverageNs"] = counters["coverageNs"].([]any)[:4]
			},
			"an adoption entry less": func(counters map[string]any) {
				adoption := counters["adoptionNs"].([]any)
				counters["adoptionNs"] = adoption[:len(adoption)-1]
			},
		} {
			t.Run(name, func(t *testing.T) {
				// given
				w := newWindow("2026-12-09", testVersion, testRelays)
				data, err := encodeWindow(&w)
				require.NoError(t, err)
				var doc map[string]any
				require.NoError(t, json.Unmarshal(data, &doc))
				cut(doc["counters"].(map[string]any))
				data, err = json.Marshal(doc)
				require.NoError(t, err)

				// when
				_, err = decodeWindow(data)

				// then
				require.ErrorIs(t, err, errInvalidWindow)
			})
		}
	})
	t.Run("a window of today, with all six entries, loads as it was written", func(t *testing.T) {
		// given
		w := newWindow("2026-12-09", testVersion, testRelays)
		w.Counters.CoverageNs[p2pobs.CoverageNodeReadOnly] = int64(time.Minute)
		data, err := encodeWindow(&w)
		require.NoError(t, err)

		// when
		loaded, err := decodeWindow(data)

		// then
		require.NoError(t, err)
		assert.Equal(t, w.Counters.CoverageNs, loaded.Counters.CoverageNs)
	})
	t.Run("the new route is the last one, and the five before it keep their numbers and names", func(t *testing.T) {
		// given
		want := []string{"node", "lan", "device", "none", "unknown", "node_read_only"}

		// when
		var got []string
		for route := p2pobs.Coverage(0); route < p2pobs.NumCoverage; route++ {
			got = append(got, route.String())
		}

		// then
		assert.Equal(t, want, got)
		assert.Equal(t, p2pobs.Coverage(5), p2pobs.CoverageNodeReadOnly)
	})
}
