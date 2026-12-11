// Package p2p provides authenticated libp2p transport and durable BP channels.
package p2p

import (
	"fmt"
	"strings"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

type Config struct {
	Enabled    bool            `json:"enabled" yaml:"enabled"`
	Listen     []string        `json:"listen,omitempty" yaml:"listen,omitempty"`
	Advertise  []string        `json:"advertise,omitempty" yaml:"advertise,omitempty"`
	Rendezvous []string        `json:"rendezvous,omitempty" yaml:"rendezvous,omitempty"`
	Relay      bool            `json:"relay,omitempty" yaml:"relay,omitempty"`
	MDNS       bool            `json:"mdns,omitempty" yaml:"mdns,omitempty"`
	Peers      map[string]Peer `json:"peers,omitempty" yaml:"peers,omitempty"`
	// HopMaxBytes caps one incoming agent bundle (`bp hop`); 0 means the
	// built-in default. A bundle larger than this is refused before it is
	// staged, so a peer cannot fill the disk even when hop is allowed.
	HopMaxBytes int64 `json:"hopMaxBytes,omitempty" yaml:"hopMaxBytes,omitempty"`
}

type Peer struct {
	ID        string   `json:"id" yaml:"id"`
	Addresses []string `json:"addresses,omitempty" yaml:"addresses,omitempty"`
	// Empty exposes nothing. Discovery and connectivity never grant agent access.
	Expose []string `json:"expose,omitempty" yaml:"expose,omitempty"`
	// Rate is the most new inbound messages per minute; 0 means the default.
	Rate int `json:"rate,omitempty" yaml:"rate,omitempty"`
	// LoopCap is the most new inbound messages to one agent per LoopWindow
	// before the pair is paused for the owner; 0 means the default.
	LoopCap int `json:"loopCap,omitempty" yaml:"loopCap,omitempty"`
	// AllowHop opts this peer in to moving an agent onto this machine with
	// `bp hop`. It is off by default: connectivity and exposure never grant it,
	// and an incoming bundle is staged for owner review even when it is on.
	AllowHop bool `json:"allowHop,omitempty" yaml:"allowHop,omitempty"`
	// AllowTokens lets this peer read this machine's token-usage summary
	// (`bp tokens --fleet`): per-agent/model token counts, no prompt text. Off
	// by default — connectivity and expose never grant it — since it reveals
	// local agent names and activity volume.
	AllowTokens bool `json:"allowTokens,omitempty" yaml:"allowTokens,omitempty"`
}

func ValidName(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-", c) {
			return false
		}
	}
	return true
}

// TreeExpose starts an expose entry that names an agent together with every
// agent below it in the agentbook: "tree:cfv-main".
const TreeExpose = "tree:"

// ValidExposeEntry accepts the three forms of an expose entry: an agent name,
// "tree:<agent>" and "<prefix>*". A bare "*" is refused: exposing every agent
// to a peer must be spelled out (tree:<root agent>).
func ValidExposeEntry(entry string) bool {
	if root, ok := strings.CutPrefix(entry, TreeExpose); ok {
		return ValidName(root)
	}
	if prefix, ok := strings.CutSuffix(entry, "*"); ok {
		return ValidName(prefix)
	}
	return ValidName(entry)
}

func (c Config) Validate() error {
	ids := map[peer.ID]bool{}
	for name, p := range c.Peers {
		if !ValidName(name) {
			return fmt.Errorf("invalid p2p peer alias %q", name)
		}
		id, err := peer.Decode(p.ID)
		if err != nil {
			return fmt.Errorf("peer %s: invalid Peer ID", name)
		}
		if ids[id] {
			return fmt.Errorf("duplicate p2p peer identity: %s", name)
		}
		ids[id] = true
		if p.Rate < 0 || p.Rate > 600 || p.LoopCap < 0 || p.LoopCap > 1000 {
			return fmt.Errorf("peer %s: rate must be 0..600 and loopCap 0..1000", name)
		}
		for _, a := range p.Expose {
			if !ValidExposeEntry(a) {
				return fmt.Errorf("peer %s: invalid expose entry %q (an agent name, tree:<agent> or <prefix>*)", name, a)
			}
		}
		for _, a := range p.Addresses {
			if _, err := ma.NewMultiaddr(a); err != nil {
				return fmt.Errorf("peer %s: invalid multiaddress: %w", name, err)
			}
		}
	}
	for _, a := range append(append([]string{}, c.Listen...), c.Advertise...) {
		if _, err := ma.NewMultiaddr(a); err != nil {
			return fmt.Errorf("invalid p2p address: %w", err)
		}
	}
	for _, a := range c.Rendezvous {
		if _, err := peer.AddrInfoFromString(a); err != nil {
			return fmt.Errorf("rendezvous needs a full multiaddress including /p2p/PeerID: %w", err)
		}
	}
	return nil
}
