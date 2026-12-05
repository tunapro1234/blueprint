package p2p

import (
	"fmt"
	"slices"
	"strings"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
)

// Reload makes next the node's running p2p config without a restart. Only
// what the node reads at each request may change: the peers (identities,
// addresses, exposure, limits, hop opt-in) and hopMaxBytes. Listening and
// advertised addresses, rendezvous points, relay, mDNS and enabled are fixed
// when the node starts; a change there is refused and names the fields, and
// the node keeps running its old config. On success the running-config
// record follows, so bp config check stops calling the node stale.
func (n *Node) Reload(next Config) error {
	if err := next.Validate(); err != nil {
		return err
	}
	n.cfgMu.Lock()
	if fixed := restartOnlyChanges(n.Config, next); len(fixed) > 0 {
		n.cfgMu.Unlock()
		return fmt.Errorf("p2p.%s changed; that takes a node restart (reload applies p2p.peers and p2p.hopMaxBytes only)", strings.Join(fixed, ", p2p."))
	}
	n.Config = next
	n.cfgMu.Unlock()
	for _, p := range next.Peers {
		if id, err := peer.Decode(p.ID); err == nil {
			n.addAddresses(id, p.Addresses, peerstore.PermanentAddrTTL)
		}
	}
	return WriteRunningConfig(n.Root, next)
}

// restartOnlyChanges lists the config fields that differ and that only a new
// node can apply.
func restartOnlyChanges(current, next Config) []string {
	var fixed []string
	if current.Enabled != next.Enabled {
		fixed = append(fixed, "enabled")
	}
	if !slices.Equal(current.Listen, next.Listen) {
		fixed = append(fixed, "listen")
	}
	if !slices.Equal(current.Advertise, next.Advertise) {
		fixed = append(fixed, "advertise")
	}
	if !slices.Equal(current.Rendezvous, next.Rendezvous) {
		fixed = append(fixed, "rendezvous")
	}
	if current.Relay != next.Relay {
		fixed = append(fixed, "relay")
	}
	if current.MDNS != next.MDNS {
		fixed = append(fixed, "mdns")
	}
	return fixed
}
