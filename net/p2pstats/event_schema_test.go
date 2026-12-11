package p2pstats

import (
	"fmt"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// propSpec is what the schema allows for one key.
type propSpec struct {
	kind  propKind
	enums []string
}

// schema is the closed list of what an event may carry: every key, the type
// of its value, and for a string the values it may take. It is written out
// from the names alone, apart from properties, so that a property that
// properties sends and the schema does not know fails the test that compares
// the two. relays is the number of relays in the packaged list: each has its
// keys, so a relay added to that list adds them.
func schema(relays int) map[string]propSpec {
	s := map[string]propSpec{
		"schema":             {kind: propCount},
		"collection_day":     {kind: propDay},
		"collected_version":  {kind: propVersion},
		"devices_known":      {kind: propEnum, enums: devicesKnownNames},
		"adoption":           {kind: propEnum, enums: adoptionEnum()},
		"withdrawal_pending": {kind: propFlag},
		"file_rescued":       {kind: propFlag},
	}
	counts := []string{
		"s_nolan_iroh", "s_nolan_none", "inbound_live", "lan_takeover", "lan_to_iroh_censored",
		"withdrawal_lookups", "withdrawal_pending_sets", "home_up_min", "home_down_min", "endpoint_unopened_min", "endpoint_opens",
		"adoption_changes", "hsync_bytes",
	}
	add := func(format string, names ...string) {
		for _, name := range names {
			counts = append(counts, fmt.Sprintf(format, name))
		}
	}
	hist := func(key string) { add(key+"%s", histSuffixes[:]...) }
	for network := p2pobs.Network(0); network < p2pobs.NumNetworks; network++ {
		add("s_%s_"+network.String(), sessionOutcomeNames[:]...)
	}
	for _, h := range []string{"s_first_ms", "dial_handshake_ms", "lan_to_iroh_ms", "lookup_first_ms"} {
		hist(h)
	}
	for o := p2pobs.DialOutcome(0); o < p2pobs.NumDialOutcomes; o++ {
		add("dial_%s", o.String())
	}
	add("plan_%s", planCallNames[:]...)
	add("cand_%s", candidateNames[:]...)
	for r := p2pobs.IncomingResult(0); r < p2pobs.NumIncomingResults; r++ {
		add("in_%s", r.String())
	}
	for r := p2pobs.HandshakeResult(0); r < p2pobs.NumHandshakeResults; r++ {
		add("hs_%s", r.String())
	}
	for route := p2pobs.Coverage(0); route < p2pobs.NumCoverage; route++ {
		add("cov_%s_min", route.String())
	}
	add("file_%s", fileSlotNames[:]...)
	add("file_bytes_%s", byteSourceNames[:]...)
	add("%s", deviceErrNames[:]...)
	for r := p2pobs.HeadSyncResult(0); r < p2pobs.NumHeadSyncResults; r++ {
		add("hsync_%s", r.String())
	}
	for o := p2pobs.LookupOutcome(0); o < p2pobs.NumLookupOutcomes; o++ {
		add("lookup_%s", o.String())
	}
	add("lookup_cache_%s", cacheNames[:]...)
	for _, slot := range relaySlots(relays) {
		name := "relay_" + relaySlotName(slot)
		for r := p2pobs.RelayGetResult(0); r < p2pobs.NumRelayGetResults; r++ {
			add(name+"_get_%s", r.String())
		}
		hist(name + "_get_ms")
		for r := p2pobs.RelayPutResult(0); r < p2pobs.NumRelayPutResults; r++ {
			add(name+"_put_%s", r.String())
		}
	}
	add("home_%s", homeRelayNames[:]...)
	add("endpoint_fail_%s", stageNames[:]...)
	for _, state := range adoptionEnum() {
		add("adoption_%s_min", state)
	}
	for _, key := range counts {
		s[key] = propSpec{kind: propCount}
	}
	return s
}

func adoptionEnum() []string {
	out := make([]string, 0, p2pobs.NumAdoption)
	for a := p2pobs.Adoption(0); a < p2pobs.NumAdoption; a++ {
		out = append(out, a.String())
	}
	return out
}
