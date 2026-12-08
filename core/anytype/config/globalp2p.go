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

// ValidateGlobalP2PBlock checks the p2p.global block of a network
// configuration the way a start with it would, for a device that would use
// the block. It lets a caller refuse a configuration before it stops a
// running account for it.
func (c *Config) ValidateGlobalP2PBlock(networkYAML []byte) error {
	var block struct {
		P2P struct {
			Global GlobalP2P `yaml:"global"`
		} `yaml:"p2p"`
	}
	if err := yaml.Unmarshal(networkYAML, &block); err != nil {
		return errors.Join(ErrNetworkFileFailedToRead, fmt.Errorf("p2p.global: %w", err))
	}
	block.P2P.Global.allowLoopbackHTTP = c.loopbackTestRelays
	if err := block.P2P.Global.validate(); err != nil {
		return errors.Join(ErrNetworkFileFailedToRead, fmt.Errorf("p2p.global: %w", err))
	}
	return nil
}

func (g *GlobalP2P) validate() error {
	if !g.Enabled {
		return nil
	}
	if len(g.RelayURLs) == 0 || len(g.PkarrRelayURLs) == 0 {
		return errors.New("p2p.global.enabled requires relayUrls and pkarrRelayUrls")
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

// maxPublishedRelaySets bounds the relay sets the file keeps.
const maxPublishedRelaySets = 16

type globalP2PPublished struct {
	Version   int      `json:"version"`
	RelaySets []string `json:"relaySets"`
}

// GlobalP2PPublishedOn reports whether this device's entry may be in the
// account record on the relay set named by scope.
func (c *Config) GlobalP2PPublishedOn(scope string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.globalP2PPublishedUnknown || slices.Contains(c.globalP2PPublishedSets, scope)
}

// SetGlobalP2PPublishedOn persists whether this device's entry may be in the
// account record on the relay set named by scope, then makes it current.
func (c *Config) SetGlobalP2PPublishedOn(scope string, published bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	has := slices.Contains(c.globalP2PPublishedSets, scope)
	if has == published && !c.globalP2PPublishedUnknown {
		return nil
	}
	sets := slices.DeleteFunc(slices.Clone(c.globalP2PPublishedSets), func(s string) bool { return s == scope })
	if published {
		sets = append(sets, scope)
		if len(sets) > maxPublishedRelaySets {
			sets = sets[len(sets)-maxPublishedRelaySets:]
		}
	}
	if c.globalP2PPublishedPath != "" {
		var err error
		if len(sets) == 0 {
			err = removeMarkerFile(c.globalP2PPublishedPath)
		} else {
			var data []byte
			if data, err = json.Marshal(globalP2PPublished{Version: 1, RelaySets: sets}); err == nil {
				err = writeMarkerFile(c.globalP2PPublishedPath, data)
			}
		}
		if err != nil {
			return fmt.Errorf("persist global p2p publication: %w", err)
		}
	}
	c.globalP2PPublishedSets = sets
	// a file that could not be read is replaced by what is known now
	c.globalP2PPublishedUnknown = false
	return nil
}

// readGlobalP2PPublished reads the relay sets from the file. unknown is true
// when something is at the path that cannot be read as the file: the device
// then counts as published wherever it is asked about, since an entry
// withdrawn once too often costs one publication and one that is never
// withdrawn is dialed by the siblings for weeks.
func readGlobalP2PPublished(path string) (sets []string, unknown bool) {
	exists, err := markerEntryExists(path)
	if err != nil {
		return nil, true
	}
	if !exists {
		return nil, false
	}
	data, err := readMarkerFile(path)
	if err != nil {
		return nil, true
	}
	var file globalP2PPublished
	if err = json.Unmarshal(data, &file); err != nil || file.Version != 1 {
		return nil, true
	}
	return file.RelaySets, false
}

// GlobalP2PConfigError is why the network's p2p.global block was rejected,
// nil when it is usable or absent. A device that opted out starts with a
// rejected block; it cannot opt back in while the block stays rejected.
func (c *Config) GlobalP2PConfigError() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.globalP2PErr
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
	return nil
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
		c.globalP2PPublishedSets, c.globalP2PPublishedUnknown = readGlobalP2PPublished(c.globalP2PPublishedPath)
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
	c.globalP2P = network.P2P.Global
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
