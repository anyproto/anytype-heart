package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/nodeconf"
	"gopkg.in/yaml.v3"

	"github.com/anyproto/anytype-heart/core/anytype/config/loadenv"
	"github.com/anyproto/anytype-heart/pb"
)

// GlobalP2P carries the active network's account discovery and transport endpoints.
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
	production bool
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
	n.production = path == "" && embeddedProduction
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
	if err := yaml.Unmarshal(data, &n); err != nil {
		return n, errors.Join(ErrNetworkFileFailedToRead, err)
	}
	if id := c.NetworkId(); !c.DisableNetworkIdCheck && id != "" && id != n.NetworkId {
		return n, fmt.Errorf("%w: %s != %s", ErrNetworkIdMismatch, id, n.NetworkId)
	}
	n.P2P.Global.allowLoopbackHTTP = c.loopbackTestRelays
	if err := n.P2P.Global.validate(); err != nil {
		return n, errors.Join(ErrNetworkFileFailedToRead, err)
	}
	return n, nil
}

func (n networkConfig) global(pref pb.RpcAccountGlobalP2PPreference) GlobalP2P {
	g := n.P2P.Global
	// Production rollout is opt-in until the process recovery tests pass.
	if !g.Enabled || pref == pb.RpcAccount_GlobalP2PDisabled || (n.production && pref != pb.RpcAccount_GlobalP2PEnabled) {
		return GlobalP2P{}
	}
	return g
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

func (c *Config) ChangesGlobalP2PPreference(p pb.RpcAccountGlobalP2PPreference) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return p != pb.RpcAccount_GlobalP2PUseSaved && p != c.persisted.GlobalP2P
}

// ActiveCustomNetworkChanged rereads the explicitly selected active file. All
// network fields used by nodes, admission and discovery must match the running app.
func (c *Config) ActiveCustomNetworkChanged() (bool, error) {
	n, err := c.readNetwork()
	if err != nil {
		return false, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !reflect.DeepEqual(c.nodeConf, n.Configuration) || !reflect.DeepEqual(c.globalP2P, n.global(c.persisted.GlobalP2P)), nil
}

// ValidateNetworkChange checks a restart request before its running account is stopped.
func (c *Config) ValidateNetworkChange(mode pb.RpcAccountNetworkMode, path string, p pb.RpcAccountGlobalP2PPreference) error {
	if err := validateGlobalP2PPreference(p); err != nil {
		return err
	}
	next := Config{NetworkMode: mode, NetworkCustomConfigFilePath: path, DisableNetworkIdCheck: c.DisableNetworkIdCheck}
	next.loopbackTestRelays = c.loopbackTestRelays
	next.persisted.NetworkId = c.NetworkId()
	_, err := next.readNetwork()
	return err
}

func (c *Config) GetIroh() iroh.Config {
	return iroh.Config{RelayURLs: slices.Clone(c.globalP2P.RelayURLs), InsecureRelay: c.globalP2P.allowLoopbackHTTP}
}

// WithLoopbackTestRelays permits plaintext relay endpoints on loopback for
// isolated integration tests. Network files and RPC requests cannot set it.
func WithLoopbackTestRelays() func(*Config) {
	return func(c *Config) { c.loopbackTestRelays = true }
}
