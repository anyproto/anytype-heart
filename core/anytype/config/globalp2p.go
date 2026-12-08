package config

import (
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
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		// unreadable: keep the device out rather than clear an opt-out
		return true, fmt.Errorf("stat global p2p opt-out: %w", err)
	}
	return true, nil
}

func writeGlobalP2POptOut(path string, optOut bool) error {
	if path == "" {
		return nil
	}
	if !optOut {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove opt-out file: %w", err)
		}
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("create opt-out file: %w", err)
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync opt-out file: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close opt-out file: %w", err)
	}
	return nil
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
