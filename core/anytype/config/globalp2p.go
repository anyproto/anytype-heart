package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/nodeconf"
	"gopkg.in/yaml.v3"

	"github.com/anyproto/anytype-heart/core/anytype/config/loadenv"
	"github.com/anyproto/anytype-heart/pb"
)

// GlobalP2P carries the active network's account discovery and transport
// endpoints. Enabled says the network offers it; whether this device uses it
// is the opt-out (see GlobalP2POptedOut).
type GlobalP2P struct {
	Enabled           bool     `yaml:"enabled"`
	RelayURLs         []string `yaml:"relayUrls"`
	PkarrRelayURLs    []string `yaml:"pkarrRelayUrls"`
	allowLoopbackHTTP bool
}

type networkConfig struct {
	nodeconf.Configuration `yaml:",inline"`
	P2P                    struct {
		Global GlobalP2P `yaml:"global"`
	} `yaml:"p2p"`
	// globalErr is why the p2p.global block was rejected; the block is then off
	globalErr error
	// packaged: the configuration is the one packaged with the app, not a
	// file
	packaged bool
}

// readNetwork selects a single YAML source for both node identities and global P2P.
func (c *Config) readNetwork() (networkConfig, error) {
	var n networkConfig
	if c.IsLocalOnlyMode() {
		return n, nil
	}
	path := loadenv.Get("ANY_SYNC_NETWORK")
	switch c.NetworkMode {
	case pb.RpcAccount_CustomConfig:
		if path == "" {
			path = c.NetworkCustomConfigFilePath
		} else if c.NetworkCustomConfigFilePath != "" && path != c.NetworkCustomConfigFilePath {
			return n, fmt.Errorf("%w: conflicting network configuration paths", ErrNetworkFileFailedToRead)
		}
		if path == "" {
			return n, fmt.Errorf("%w: custom network configuration path is empty", ErrNetworkFileFailedToRead)
		}
	case pb.RpcAccount_DefaultConfig:
	default:
		return n, fmt.Errorf("%w: unknown network mode %d", ErrNetworkFileFailedToRead, c.NetworkMode)
	}
	data := nodesConfYmlBytes
	// a custom network that is built into the binary is not the packaged
	// production one: its relays have no place in the production list
	n.packaged = path == "" && !packagedNetworkIsCustom
	if path != "" {
		var err error
		data, err = os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return n, errors.Join(ErrNetworkFileNotFound, err)
		}
		if err != nil {
			return n, errors.Join(ErrNetworkFileFailedToRead, err)
		}
	}
	// The nodes and the p2p.global block are decoded apart: a block that
	// does not even parse must not take the node configuration with it, or a
	// device that opted out could not open its account.
	if err := yaml.Unmarshal(data, &n.Configuration); err != nil {
		return n, errors.Join(ErrNetworkFileFailedToRead, err)
	}
	var block struct {
		P2P struct {
			Global GlobalP2P `yaml:"global"`
		} `yaml:"p2p"`
	}
	if err := yaml.Unmarshal(data, &block); err != nil {
		n.globalErr = errors.Join(ErrNetworkFileFailedToRead, fmt.Errorf("p2p.global: %w", err))
	} else {
		n.P2P.Global = block.P2P.Global
	}
	if id := c.NetworkId(); !c.DisableNetworkIdCheck && id != "" && id != n.NetworkId {
		return n, fmt.Errorf("%w: %s != %s", ErrNetworkIdMismatch, id, n.NetworkId)
	}
	n.P2P.Global.allowLoopbackHTTP = c.loopbackTestRelays
	if n.globalErr != nil {
		n.P2P.Global = GlobalP2P{}
		return n, nil
	}
	if err := n.P2P.Global.validate(); err != nil {
		// The caller decides: a device that opted out must still start
		n.globalErr = errors.Join(ErrNetworkFileFailedToRead, fmt.Errorf("p2p.global: %w", err))
		n.P2P.Global = GlobalP2P{}
	}
	return n, nil
}

// ValidateNetworkGlobalP2P checks the p2p.global block of the network
// configuration a start with the given mode and file would read, whatever
// its source: the file, the one ANY_SYNC_NETWORK names, or the bundled one.
// It lets a caller refuse a configuration before it stops a running account
// for it. The network id is not checked here.
func (c *Config) ValidateNetworkGlobalP2P(mode pb.RpcAccountNetworkMode, customConfigFilePath string) error {
	probe := New()
	probe.NetworkMode = mode
	probe.NetworkCustomConfigFilePath = customConfigFilePath
	probe.DisableNetworkIdCheck = true
	probe.loopbackTestRelays = c.loopbackTestRelays
	network, err := probe.readNetwork()
	if err != nil {
		return fmt.Errorf("read network configuration: %w", err)
	}
	return network.globalErr
}

func (g *GlobalP2P) validate() error {
	if !g.Enabled {
		return nil
	}
	if len(g.RelayURLs) == 0 || len(g.PkarrRelayURLs) == 0 {
		return errors.New("p2p.global.enabled requires relayUrls and pkarrRelayUrls")
	}
	for i, raw := range g.RelayURLs {
		// go-iroh (since v0.5.1) joins its relay path onto the path of the URL,
		// as the Rust client does: https://host/relay is dialed at
		// /relay/relay, where v0.3.0 dialed /relay. A relay is
		// therefore named by its origin only, and a URL with a path is
		// refused rather than read either way. Pkarr relays keep their path.
		if u, err := url.Parse(raw); err == nil && u.EscapedPath() != "" && u.EscapedPath() != "/" {
			return fmt.Errorf("global P2P relay URL at index %d has a path; name the relay by its origin only", i)
		}
	}
	for _, urls := range [][]string{g.RelayURLs, g.PkarrRelayURLs} {
		for i, raw := range urls {
			normalized, ok := g.normalizeURL(raw)
			if !ok {
				return fmt.Errorf("invalid global P2P relay URL at index %d", i)
			}
			urls[i] = normalized
		}
	}
	return nil
}

func (g GlobalP2P) normalizeURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	if u.Scheme != "https" {
		if u.Scheme != "http" || !g.allowLoopbackHTTP || !net.ParseIP(u.Hostname()).IsLoopback() {
			return "", false
		}
	}
	u.Host = strings.ToLower(u.Host)
	return strings.TrimSuffix(u.String(), "/"), true
}

// AllowsRelay validates home relays from discovery and cached tickets before dialing.
func (g GlobalP2P) AllowsRelay(raw string) bool {
	endpoint, ok := g.normalizeURL(raw)
	return g.Enabled && ok && slices.Contains(g.RelayURLs, endpoint)
}

func (c *Config) GlobalP2PConfig() GlobalP2P {
	g := c.globalP2P
	g.RelayURLs = slices.Clone(g.RelayURLs)
	g.PkarrRelayURLs = slices.Clone(g.PkarrRelayURLs)
	return g
}

func validateGlobalP2PPreference(p pb.RpcAccountGlobalP2PPreference) error {
	switch p {
	case pb.RpcAccount_GlobalP2PUseSaved, pb.RpcAccount_GlobalP2PEnabled, pb.RpcAccount_GlobalP2PDisabled:
		return nil
	default:
		return fmt.Errorf("%w: unknown global P2P preference %d", ErrNetworkFileFailedToRead, p)
	}
}

// globalP2POptOutFile marks a device that opted out of global P2P. It is a
// file of its own: config.json is rewritten from scratch when it is found
// corrupted, which would silently clear a flag kept there.
const globalP2POptOutFile = "globalp2p.off"

// globalP2PPublishedFile records where this device's entry may be in the
// account record: the relay sets it published itself on. A set is added
// before the device first publishes on it and removed once its entry was
// withdrawn there. A device that opted out and still has a set in the file
// owes that set a withdrawal, whenever it opted out: at runtime, with an
// AccountSelect that starts it opted out, or while it was offline. It is a
// file so that the debt survives a restart, and it is kept per relay set so
// that a withdrawal on one set never settles another.
const globalP2PPublishedFile = "globalp2p.published"

// globalP2PPublished is the file's content.
//
// Everywhere says that the device counts as published on every relay set
// except the ones in Settled. It is set when the file could not be read, or
// was written in the plain format this one replaces, which named no relay
// set: what cannot be told is owed. An entry withdrawn once too often costs
// one publication; one that is never withdrawn is dialed by the siblings for
// weeks.
//
// Nothing is ever dropped from RelaySets but by a withdrawal: every set in
// it is one the device still owes.
//
// PendingSince says since when a withdrawal is owed, per relay set in
// RelaySets, in Unix seconds; EverywhereSince says it for the sets that only
// Everywhere stands for. A stamp is set when an opt-out creates the debt, at
// runtime or at a start, and it goes with the debt: when the set is settled,
// or when the device opts in again. A file written before the stamps existed
// names debts of unknown age: they count from the first start that sees them.
type globalP2PPublished struct {
	Version         int              `json:"version"`
	RelaySets       []string         `json:"relaySets,omitempty"`
	Everywhere      bool             `json:"everywhere,omitempty"`
	Settled         []string         `json:"settled,omitempty"`
	PendingSince    map[string]int64 `json:"pendingSince,omitempty"`
	EverywhereSince int64            `json:"everywhereSince,omitempty"`
}

// globalP2PNow is the clock of the withdrawal stamps; a variable for tests.
var globalP2PNow = time.Now

// withDebtStamps returns p with the stamps the opt-out state asks for: a
// device that opted out has one for every set it owes, the ones it had
// already kept as they are; a device that did not has none.
func (p globalP2PPublished) withDebtStamps(optedOut bool, now time.Time) (next globalP2PPublished, changed bool) {
	next = p
	next.PendingSince = nil
	next.EverywhereSince = 0
	if optedOut {
		for _, scope := range p.RelaySets {
			since, ok := p.PendingSince[scope]
			if !ok || since <= 0 {
				since = now.Unix()
			}
			if next.PendingSince == nil {
				next.PendingSince = make(map[string]int64, len(p.RelaySets))
			}
			next.PendingSince[scope] = since
		}
		if p.Everywhere {
			next.EverywhereSince = p.EverywhereSince
			if next.EverywhereSince <= 0 {
				next.EverywhereSince = now.Unix()
			}
		}
	}
	changed = next.EverywhereSince != p.EverywhereSince || len(next.PendingSince) != len(p.PendingSince)
	for scope, since := range next.PendingSince {
		if p.PendingSince[scope] != since {
			changed = true
		}
	}
	return next, changed
}

// oldestDebt is when the oldest withdrawal still owed became owed.
func (p globalP2PPublished) oldestDebt() (since time.Time, owed bool) {
	var oldest int64
	for _, at := range p.PendingSince {
		if oldest == 0 || at < oldest {
			oldest = at
		}
	}
	if p.Everywhere && p.EverywhereSince > 0 && (oldest == 0 || p.EverywhereSince < oldest) {
		oldest = p.EverywhereSince
	}
	if oldest == 0 {
		return time.Time{}, false
	}
	return time.Unix(oldest, 0), true
}

// GlobalP2PWithdrawalPendingSince reports since when this device owes the
// oldest withdrawal of its entry from the account record; false when it owes
// none.
func (c *Config) GlobalP2PWithdrawalPendingSince() (since time.Time, owed bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.globalP2POptOut {
		return time.Time{}, false
	}
	return c.globalP2PPublished.oldestDebt()
}

// persistGlobalP2PPublishedLocked writes the publication file and makes next
// current.
func (c *Config) persistGlobalP2PPublishedLocked(next globalP2PPublished) error {
	if c.globalP2PPublishedPath != "" {
		if err := writePublished(c.globalP2PPublishedPath, next); err != nil {
			return fmt.Errorf("persist global p2p publication: %w", err)
		}
	}
	c.globalP2PPublished = next
	c.globalP2PPublishedDirty = false
	return nil
}

// stampWithdrawalDebtLocked brings the stamps in line with the opt-out. The
// debt itself does not depend on them, so a file that cannot be written
// costs only the age: it is logged, and the stamps are kept in memory.
func (c *Config) stampWithdrawalDebtLocked() {
	next, changed := c.globalP2PPublished.withDebtStamps(c.globalP2POptOut, globalP2PNow())
	if !changed {
		return
	}
	dirty := c.globalP2PPublishedDirty
	if err := c.persistGlobalP2PPublishedLocked(next); err != nil {
		log.Warnf("record since when the global p2p withdrawal is owed: %v", err)
		c.globalP2PPublished, c.globalP2PPublishedDirty = next, dirty
	}
}

func (p globalP2PPublished) on(scope string) bool {
	if slices.Contains(p.RelaySets, scope) {
		return true
	}
	return p.Everywhere && !slices.Contains(p.Settled, scope)
}

// GlobalP2PPublishedOn reports whether this device's entry may be in the
// account record on the relay set named by scope.
func (c *Config) GlobalP2PPublishedOn(scope string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.globalP2PPublished.on(scope)
}

// SetGlobalP2PPublishedOn persists whether this device's entry may be in the
// account record on the relay set named by scope, then makes it current.
func (c *Config) SetGlobalP2PPublishedOn(scope string, published bool) error {
	c.markerFileMu.Lock()
	defer c.markerFileMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.globalP2PPublished.on(scope) == published && !c.globalP2PPublishedDirty {
		return nil
	}
	without := func(list []string) []string {
		return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return s == scope })
	}
	next := c.globalP2PPublished
	next.Version = 1
	next.RelaySets, next.Settled = without(next.RelaySets), without(next.Settled)
	switch {
	case published:
		next.RelaySets = append(next.RelaySets, scope)
	case next.Everywhere:
		next.Settled = append(next.Settled, scope)
	}
	// a set that is settled takes its stamp with it; one that is added while
	// the device is opted out is owed from now
	next, _ = next.withDebtStamps(c.globalP2POptOut, globalP2PNow())
	return c.persistGlobalP2PPublishedLocked(next)
}

// readGlobalP2PPublished reads the file. Something at the path that is not
// the file in this format (the plain format before it, a file that cannot
// be read) is "published everywhere"; dirty then says that the file has to
// be written in this format at the next change.
func readGlobalP2PPublished(path string) (published globalP2PPublished, dirty bool) {
	everywhere := globalP2PPublished{Version: 1, Everywhere: true}
	exists, err := markerEntryExists(path)
	if err != nil {
		return everywhere, true
	}
	if !exists {
		return globalP2PPublished{Version: 1}, false
	}
	data, err := readMarkerFile(path)
	if err != nil {
		return everywhere, true
	}
	if err = json.Unmarshal(data, &published); err != nil || published.Version != 1 {
		return everywhere, true
	}
	return published, false
}

// GlobalP2PConfigError is why the network's p2p.global block was rejected,
// nil when it is usable or absent. A device that opted out starts with a
// rejected block; it cannot opt back in while the block stays rejected.
func (c *Config) GlobalP2PConfigError() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.globalP2PErr
}

// GlobalP2PPackaged reports whether the network, and with it the relay lists
// of global P2P, is the one packaged with the app rather than read from a
// file.
func (c *Config) GlobalP2PPackaged() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.globalP2PPackaged
}

// PackagedGlobalP2PRelays is the number of account-record relays in the
// network packaged with the app. The P2P statistics count each of them on
// its own, so the number follows the packaged file.
func PackagedGlobalP2PRelays() int {
	return packagedRelayCount(nodesConfYmlBytes, packagedNetworkIsCustom)
}

func packagedRelayCount(network []byte, custom bool) int {
	if custom {
		return 0
	}
	var block struct {
		P2P struct {
			Global GlobalP2P `yaml:"global"`
		} `yaml:"p2p"`
	}
	if err := yaml.Unmarshal(network, &block); err != nil {
		return 0
	}
	return len(block.P2P.Global.PkarrRelayURLs)
}

// GlobalP2POptedOut reports whether this device opted out of global P2P.
func (c *Config) GlobalP2POptedOut() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.globalP2POptOut
}

// SetGlobalP2POptOut persists the preference, then makes it current.
func (c *Config) SetGlobalP2POptOut(optOut bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.globalP2POptOut == optOut {
		return nil
	}
	if err := writeGlobalP2POptOut(c.globalP2POptOutPath, optOut); err != nil {
		return fmt.Errorf("persist global p2p preference: %w", err)
	}
	c.globalP2POptOut = optOut
	// The opt-out makes every set the device published on owed from now; the
	// opt-in clears what was owed. The stamps are current at once and written
	// in the background: the caller stops P2P next, and that must not wait
	// for one more durable write. A stamp that is lost with the process
	// counts from the next start that sees the debt.
	next, changed := c.globalP2PPublished.withDebtStamps(optOut, globalP2PNow())
	if changed {
		c.globalP2PPublished = next
		c.markerWrites.Add(1)
		go c.writePublishedMarker()
	}
	return nil
}

// writePublishedMarker writes the publication marker as it is now. Writes of
// the marker happen one at a time (markerFileMu, taken before mu), so the
// file never goes back to an older state.
func (c *Config) writePublishedMarker() {
	defer c.markerWrites.Done()
	c.markerFileMu.Lock()
	defer c.markerFileMu.Unlock()
	c.mu.RLock()
	current, path := c.globalP2PPublished, c.globalP2PPublishedPath
	c.mu.RUnlock()
	if path == "" {
		return
	}
	if err := writePublished(path, current); err != nil {
		log.Warnf("record since when the global p2p withdrawal is owed: %v", err)
	}
}

// publishedMarkerWrite writes a marker; a variable so tests can hold it.
var publishedMarkerWrite = writeMarkerFile

func writePublished(path string, p globalP2PPublished) error {
	if len(p.RelaySets) == 0 && !p.Everywhere {
		return removeMarkerFile(path)
	}
	data, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encode global p2p publication: %w", err)
	}
	return publishedMarkerWrite(path, data)
}

func readGlobalP2POptOut(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	// anything at the path is an opt-out, also a link that leads nowhere:
	// what cannot be read must not switch global P2P on
	exists, err := markerEntryExists(path)
	if err != nil {
		return true, fmt.Errorf("stat global p2p opt-out: %w", err)
	}
	return exists, nil
}

func writeGlobalP2POptOut(path string, optOut bool) error {
	if path == "" {
		return nil
	}
	if !optOut {
		return removeMarkerFile(path)
	}
	return writeMarkerFile(path, []byte("global p2p is switched off on this device\n"))
}

// initGlobalP2P settles the opt-out and the network's p2p.global block. An
// invalid block stops the start only for a device that would use it.
func (c *Config) initGlobalP2P(repoPath string, network networkConfig) error {
	if err := validateGlobalP2PPreference(c.RequestedGlobalP2P); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.DisableFileConfig {
		c.globalP2POptOutPath = filepath.Join(repoPath, globalP2POptOutFile)
	}
	optOut, err := readGlobalP2POptOut(c.globalP2POptOutPath)
	if err != nil {
		log.Errorf("global p2p stays off: %v", err)
	}
	if !c.DisableFileConfig {
		c.globalP2PPublishedPath = filepath.Join(repoPath, globalP2PPublishedFile)
		c.globalP2PPublished, c.globalP2PPublishedDirty = readGlobalP2PPublished(c.globalP2PPublishedPath)
	}
	requested := c.RequestedGlobalP2P != pb.RpcAccount_GlobalP2PUseSaved
	if requested {
		optOut = c.RequestedGlobalP2P == pb.RpcAccount_GlobalP2PDisabled
	}
	// checked before anything is written: a request to enable an unusable
	// block must not clear a saved opt-out on its way to failing
	if network.globalErr != nil && !optOut {
		return network.globalErr
	}
	if requested {
		if err = writeGlobalP2POptOut(c.globalP2POptOutPath, optOut); err != nil {
			return fmt.Errorf("persist global p2p preference: %w", err)
		}
	}
	c.globalP2POptOut = optOut
	// a start that opts out, and one that finds a debt of unknown age
	c.stampWithdrawalDebtLocked()
	c.globalP2P = network.P2P.Global
	c.globalP2PPackaged = network.packaged
	c.globalP2PErr = network.globalErr
	if network.globalErr != nil {
		log.Warnf("ignoring the network's p2p.global block, this device opted out: %v", network.globalErr)
	}
	return nil
}

func (c *Config) GetIroh() iroh.Config {
	return iroh.Config{RelayURLs: slices.Clone(c.globalP2P.RelayURLs), InsecureRelay: c.globalP2P.allowLoopbackHTTP}
}

// WithLoopbackTestRelays permits plaintext relay endpoints on loopback for
// isolated integration tests. Network files and RPC requests cannot set it.
func WithLoopbackTestRelays() func(*Config) {
	return func(c *Config) { c.loopbackTestRelays = true }
}
