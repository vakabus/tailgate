package tailscale

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coredns/coredns/plugin"
	"github.com/coredns/coredns/plugin/pkg/fall"
	ts "github.com/coredns/coredns/plugin/tailscale"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
)

type Tailscale struct {
	next plugin.Handler
	zone string
	fall fall.F

	mu      sync.RWMutex
	entries map[string]map[string][]string
}

type ipnBusWatcher interface {
	Next() (ipn.Notify, error)
	Close() error
}

// peerLookup fetches a peer's full node from tailscaled by node ID.
type peerLookup func(ctx context.Context, id tailcfg.NodeID) (*tailcfg.Node, error)

// tailnetView is the set of nodes stitched together from the initial status
// and subsequent peer/self change notifications on one IPN bus session.
type tailnetView struct {
	self  *tailcfg.Node
	peers map[tailcfg.NodeID]*tailcfg.Node
}

// Name implements the Handler interface.
func (t *Tailscale) Name() string { return "tailscale" }

// start connects the Tailscale plugin to a tailscale daemon and populates DNS entries for nodes in the tailnet.
// DNS entries are automatically kept up to date with any node changes.
func (t *Tailscale) start() error {
	if ts.GetGlobalTailscale() == nil {
		return fmt.Errorf("tailscale not initialized, can't use 'tsnames' plugin")
	}

	ctx := context.Background()
	watcher, err := t.openIPNBus(ctx)
	if err != nil {
		return fmt.Errorf("connect to Tailscale event bus: %w", err)
	}

	// Do not let CoreDNS begin serving (and potentially cache public DNS
	// answers for tailnet names) until the initial node set is installed.
	view, err := t.waitForInitialStatus(ctx, watcher, ts.GetGlobalTailscale().Client.PeerByID)
	if err != nil {
		watcher.Close()
		return err
	}

	go t.watchIPNBus(watcher, view)
	return nil
}

func (t *Tailscale) openIPNBus(ctx context.Context) (ipnBusWatcher, error) {
	return ts.GetGlobalTailscale().Client.WatchIPNBus(ctx, ipn.NotifyInitialStatus|ipn.NotifyPeerChanges)
}

// waitForInitialStatus reads the IPN bus until the initial status arrives,
// seeds the node view from it and installs the resulting DNS entries.
func (t *Tailscale) waitForInitialStatus(ctx context.Context, watcher ipnBusWatcher, lookup peerLookup) (*tailnetView, error) {
	for {
		n, err := watcher.Next()
		if err != nil {
			return nil, fmt.Errorf("read initial Tailscale status: %w", err)
		}
		if n.InitialStatus == nil {
			continue
		}

		view := seedView(ctx, n.InitialStatus, lookup)
		// Changes carried alongside the initial status are newer than it.
		view.apply(n)
		t.processNodes(view.nodes())
		return view, nil
	}
}

// seedView builds a node view from an initial status. The status only carries
// a summary of each peer, so the full nodes (needed e.g. to detect Mullvad exit
// nodes) are fetched individually.
func seedView(ctx context.Context, st *ipnstate.Status, lookup peerLookup) *tailnetView {
	view := &tailnetView{
		self:  selfNodeFromStatus(st),
		peers: make(map[tailcfg.NodeID]*tailcfg.Node, len(st.Peer)),
	}
	for _, ps := range st.Peer {
		node, err := lookup(ctx, ps.NodeID)
		if err != nil {
			// The peer may have been removed since the status was taken; a
			// later notification re-adds it if it still exists.
			log.Warningf("unable to fetch Tailscale peer %s (%d): %v", ps.DNSName, ps.NodeID, err)
			continue
		}
		view.peers[node.ID] = node
	}
	return view
}

// selfNodeFromStatus converts the status' self entry into a node carrying the
// fields used to build DNS entries.
func selfNodeFromStatus(st *ipnstate.Status) *tailcfg.Node {
	if st.Self == nil {
		return nil
	}

	self := &tailcfg.Node{
		ID:   st.Self.NodeID,
		Key:  st.Self.PublicKey,
		Name: st.Self.DNSName,
	}
	for _, addr := range st.Self.TailscaleIPs {
		self.Addresses = append(self.Addresses, netip.PrefixFrom(addr, addr.BitLen()))
	}
	if st.Self.Tags != nil {
		self.Tags = st.Self.Tags.AsSlice()
	}

	var magicDNSSuffix string
	if st.CurrentTailnet != nil {
		magicDNSSuffix = st.CurrentTailnet.MagicDNSSuffix
	}
	self.InitDisplayNames(magicDNSSuffix)
	return self
}

// apply folds the self and peer changes of n into v and reports whether
// anything changed.
func (v *tailnetView) apply(n ipn.Notify) bool {
	changed := false
	if n.SelfChange != nil {
		v.self = n.SelfChange
		changed = true
	}
	for _, node := range n.PeersChanged {
		v.peers[node.ID] = node
		changed = true
	}
	for _, id := range n.PeersRemoved {
		delete(v.peers, id)
		changed = true
	}
	return changed
}

// nodes returns self followed by the peers in node ID order, keeping CNAME
// target order stable across updates.
func (v *tailnetView) nodes() []tailcfg.NodeView {
	nodes := make([]tailcfg.NodeView, 0, 1+len(v.peers))
	if v.self != nil {
		nodes = append(nodes, v.self.View())
	}
	for _, id := range slices.Sorted(maps.Keys(v.peers)) {
		nodes = append(nodes, v.peers[id].View())
	}
	return nodes
}

// busBackoffMin/busBackoffMax bound the reconnect backoff for the IPN bus
// watcher. tailscaled can accept a watch connection and then immediately drop
// the stream (e.g. while it recomputes the netmap around a node change). An
// unthrottled reconnect loop in that window spins a CPU core and allocates
// connection/decode garbage faster than the GC can reclaim it; under a tight
// cgroup memory limit the runtime then gets OOM-killed even though the live
// heap stays small.
const (
	busBackoffMin = 1 * time.Second
	busBackoffMax = 1 * time.Minute
)

// nextBusBackoff doubles the current backoff, saturating at busBackoffMax.
func nextBusBackoff(cur time.Duration) time.Duration {
	next := cur * 2
	if next > busBackoffMax {
		return busBackoffMax
	}
	return next
}

// watchIPNBus watches the Tailscale IPN Bus and updates DNS entries for any node change.
// This function does not return. If it is unable to read from the IPN Bus, it will continue to retry.
func (t *Tailscale) watchIPNBus(watcher ipnBusWatcher, view *tailnetView) {
	ctx := context.Background()
	backoff := busBackoffMin
	for {
		if watcher == nil {
			var err error
			watcher, err = t.openIPNBus(ctx)
			if err == nil {
				// Each session starts from a fresh status, so changes missed
				// while disconnected are picked up here.
				view, err = t.waitForInitialStatus(ctx, watcher, ts.GetGlobalTailscale().Client.PeerByID)
				if err != nil {
					watcher.Close()
				}
			}
			if err != nil {
				log.Warningf("unable to connect to Tailscale event bus: %v; retrying in %s", err, backoff)
				busReconnectsTotal.WithLabelValues(t.zone).Inc()
				time.Sleep(backoff)
				backoff = nextBusBackoff(backoff)
				watcher = nil
				continue
			}
		}

		connectedAt := time.Now()
		for {
			n, err := watcher.Next()
			if err != nil {
				// Stream errored mid-flight. Close and reconnect — but the
				// reconnect MUST back off (see busBackoffMin/Max): tailscaled
				// can drop the stream the instant after accepting it, and an
				// unthrottled retry here spins the CPU and exhausts memory.
				// Don't `defer` the Close — the outer loop never exits, so
				// deferred closes would pile up forever.
				watcher.Close()
				break
			}
			if view.apply(n) {
				t.processNodes(view.nodes())
			}
		}

		// A watcher that stayed up comfortably longer than the cap is healthy,
		// so reset the backoff; rapid flapping keeps escalating it toward the cap.
		if time.Since(connectedAt) > busBackoffMax {
			backoff = busBackoffMin
		}
		log.Warningf("Tailscale event bus disconnected after %s; reconnecting in %s", time.Since(connectedAt).Round(time.Millisecond), backoff)
		busReconnectsTotal.WithLabelValues(t.zone).Inc()
		time.Sleep(backoff)
		backoff = nextBusBackoff(backoff)
		watcher = nil
	}
}

func (t *Tailscale) processNodes(nodes []tailcfg.NodeView) {
	entries := map[string]map[string][]string{}
	for _, node := range nodes {
		if node.IsWireGuardOnly() {
			// IsWireGuardOnly identifies a node as a Mullvad exit node.
			continue
		}
		if !node.Sharer().IsZero() {
			// Skip shared nodes, since they don't necessarily have unique hostnames within this tailnet.
			// TODO: possibly make it configurable to include shared nodes and figure out what hostname to use.
			continue
		}

		hostname := node.ComputedName()
		entry, ok := entries[hostname]
		if !ok {
			entry = map[string][]string{}
		}

		// Currently entry["A"/"AAAA"] will have max one element
		for _, pfx := range node.Addresses().AsSlice() {
			addr := pfx.Addr()
			if addr.Is4() {
				entry["A"] = append(entry["A"], addr.String())
			} else if addr.Is6() {
				entry["AAAA"] = append(entry["AAAA"], addr.String())
			}
		}

		// Process Tags looking for cname- prefixed ones
		if node.Tags().Len() > 0 {
			for _, raw := range node.Tags().AsSlice() {
				if tag, ok := strings.CutPrefix(raw, "tag:cname-"); ok {
					if _, ok := entries[tag]; !ok {
						entries[tag] = map[string][]string{}
					}
					entries[tag]["CNAME"] = append(entries[tag]["CNAME"], fmt.Sprintf("%s.%s.", hostname, t.zone))
				}
			}
		}

		entries[hostname] = entry
	}

	t.mu.Lock()
	t.entries = entries
	t.mu.Unlock()

	entriesGauge.WithLabelValues(t.zone).Set(float64(len(entries)))
	netmapUpdatesTotal.WithLabelValues(t.zone).Inc()
	log.Debugf("updated %d Tailscale entries", len(entries))
}
