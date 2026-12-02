package tailscale

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/coredns/coredns/core/dnsserver"
	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

type fakeIPNBusWatcher struct {
	notifications []ipn.Notify
	err           error
	closed        bool
}

func (w *fakeIPNBusWatcher) Next() (ipn.Notify, error) {
	if len(w.notifications) == 0 {
		return ipn.Notify{}, w.err
	}
	n := w.notifications[0]
	w.notifications = w.notifications[1:]
	return n, nil
}

func (w *fakeIPNBusWatcher) Close() error {
	w.closed = true
	return nil
}

func TestNextBusBackoff(t *testing.T) {
	// Starting from the minimum, the backoff doubles each step and then
	// saturates at the cap — it must never exceed busBackoffMax, otherwise a
	// reconnect storm would not be throttled.
	cur := busBackoffMin
	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		busBackoffMax, // 64s would exceed the 60s cap
		busBackoffMax,
	}
	for i, w := range want {
		cur = nextBusBackoff(cur)
		if cur != w {
			t.Fatalf("step %d: nextBusBackoff = %s, want %s", i, cur, w)
		}
	}
	if got := nextBusBackoff(busBackoffMax); got != busBackoffMax {
		t.Errorf("nextBusBackoff(max) = %s, want %s (must stay capped)", got, busBackoffMax)
	}
}

func TestDirectiveOrder(t *testing.T) {
	positions := make(map[string]int, len(dnsserver.Directives))
	for i, directive := range dnsserver.Directives {
		positions[directive] = i
	}

	for _, downstream := range []string{"cache", "rewrite"} {
		if positions["tsnames"] >= positions[downstream] {
			t.Errorf("tsnames must execute before %s: positions are %d and %d", downstream, positions["tsnames"], positions[downstream])
		}
	}
}

func lookupFrom(nodes ...*tailcfg.Node) peerLookup {
	return func(_ context.Context, id tailcfg.NodeID) (*tailcfg.Node, error) {
		for _, n := range nodes {
			if n.ID == id {
				return n, nil
			}
		}
		return nil, fmt.Errorf("no peer %d", id)
	}
}

func TestWaitForInitialStatus(t *testing.T) {
	selfTags := views.SliceOf([]string{"tag:cname-app"})
	peer := &tailcfg.Node{
		ID:           2,
		ComputedName: "peer",
		Addresses:    []netip.Prefix{netip.MustParsePrefix("100.0.0.2/32")},
	}
	status := &ipnstate.Status{
		Self: &ipnstate.PeerStatus{
			NodeID:       1,
			DNSName:      "self.tail1234.ts.net.",
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.0.0.1"), netip.MustParseAddr("fd7a:115c:a1e0::1")},
			Tags:         &selfTags,
		},
		CurrentTailnet: &ipnstate.TailnetStatus{MagicDNSSuffix: "tail1234.ts.net"},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): {NodeID: 2, DNSName: "peer.tail1234.ts.net."},
			// Removed between the status snapshot and the lookup; must be skipped.
			key.NewNode().Public(): {NodeID: 3, DNSName: "gone.tail1234.ts.net."},
		},
	}
	watcher := &fakeIPNBusWatcher{
		// Notifications without the initial status must not make startup
		// report ready prematurely.
		notifications: []ipn.Notify{{}, {InitialStatus: status}},
		err:           errors.New("unexpected extra read"),
	}
	ts := &Tailscale{zone: "initial.example"}

	view, err := ts.waitForInitialStatus(context.Background(), watcher, lookupFrom(peer))
	if err != nil {
		t.Fatalf("waitForInitialStatus() error = %v", err)
	}
	if len(watcher.notifications) != 0 {
		t.Fatalf("waitForInitialStatus returned before consuming initial status")
	}
	if len(view.peers) != 1 {
		t.Fatalf("view peers = %v, want only node 2", view.peers)
	}

	want := map[string]map[string][]string{
		"self": {
			"A":    {"100.0.0.1"},
			"AAAA": {"fd7a:115c:a1e0::1"},
		},
		"peer": {
			"A": {"100.0.0.2"},
		},
		"app": {
			"CNAME": {"self.initial.example."},
		},
	}
	if !cmp.Equal(ts.entries, want) {
		t.Errorf("ts.entries = %v, want %v", ts.entries, want)
	}
}

func TestWaitForInitialStatusError(t *testing.T) {
	want := errors.New("bus closed")
	watcher := &fakeIPNBusWatcher{err: want}
	ts := &Tailscale{zone: "initial-error.example"}

	_, err := ts.waitForInitialStatus(context.Background(), watcher, lookupFrom())
	if !errors.Is(err, want) {
		t.Fatalf("waitForInitialStatus() error = %v, want wrapping %v", err, want)
	}
	if ts.entries != nil {
		t.Fatalf("entries initialized without a status: %v", ts.entries)
	}
}

func TestViewApply(t *testing.T) {
	self := &tailcfg.Node{ID: 1, ComputedName: "self"}
	view := &tailnetView{
		self:  self,
		peers: map[tailcfg.NodeID]*tailcfg.Node{2: {ID: 2, ComputedName: "old"}},
	}

	if view.apply(ipn.Notify{}) {
		t.Errorf("apply(empty) reported a change")
	}

	changed := view.apply(ipn.Notify{
		SelfChange:   &tailcfg.Node{ID: 1, ComputedName: "renamed"},
		PeersChanged: []*tailcfg.Node{{ID: 3, ComputedName: "added"}},
		PeersRemoved: []tailcfg.NodeID{2},
	})
	if !changed {
		t.Fatalf("apply() reported no change")
	}

	var names []string
	for _, n := range view.nodes() {
		names = append(names, n.ComputedName())
	}
	if want := []string{"renamed", "added"}; !cmp.Equal(names, want) {
		t.Errorf("nodes = %v, want %v", names, want)
	}
}

func TestProcessNodes(t *testing.T) {
	ts := &Tailscale{zone: "example.com"}

	self := (&tailcfg.Node{
		ComputedName: "self",
		Addresses: []netip.Prefix{
			netip.MustParsePrefix("100.0.0.1/24"),
			netip.MustParsePrefix("fd7a:115c:a1e0::1/128"),
		},
		Tags: []string{"tag:cname-app"},
	}).View()

	nodes := []tailcfg.NodeView{
		self,
		(&tailcfg.Node{
			ComputedName: "peer",
			Addresses: []netip.Prefix{
				netip.MustParsePrefix("100.0.0.2/24"),
				netip.MustParsePrefix("fd7a:115c:a1e0::2/128"),
			},
			Tags: []string{"tag:cname-app"},
		}).View(),
		(&tailcfg.Node{
			// shared node should be excluded
			ComputedName: "shared",
			Sharer:       1,
			Addresses: []netip.Prefix{
				netip.MustParsePrefix("100.0.0.3/24"),
				netip.MustParsePrefix("fd7a:115c:a1e0::3/128"),
			},
			Tags: []string{"tag:cname-app"},
		}).View(),
		(&tailcfg.Node{
			// mullvad exit node should be excluded
			ComputedName:    "mullvad",
			IsWireGuardOnly: true,
			Addresses: []netip.Prefix{
				netip.MustParsePrefix("100.0.0.4/24"),
				netip.MustParsePrefix("fd7a:115c:a1e0::4/128"),
			},
			Tags: []string{"tag:cname-app"},
		}).View(),
	}

	want := map[string]map[string][]string{
		"self": {
			"A":    {"100.0.0.1"},
			"AAAA": {"fd7a:115c:a1e0::1"},
		},
		"peer": {
			"A":    {"100.0.0.2"},
			"AAAA": {"fd7a:115c:a1e0::2"},
		},
		"app": {
			"CNAME": {"self.example.com.", "peer.example.com."},
		},
	}

	ts.processNodes(nodes)
	if !cmp.Equal(ts.entries, want) {
		t.Errorf("ts.entries = %v, want %v", ts.entries, want)
	}
	if got := testutil.ToFloat64(entriesGauge.WithLabelValues("example.com")); got != 3 {
		t.Errorf("entries = %v, want 3", got)
	}
	if got := testutil.ToFloat64(netmapUpdatesTotal.WithLabelValues("example.com")); got != 1 {
		t.Errorf("netmapUpdatesTotal = %v, want 1", got)
	}

	// now process another node set with only self, and make sure peer is removed
	ts.processNodes([]tailcfg.NodeView{self})
	want = map[string]map[string][]string{
		"self": {
			"A":    {"100.0.0.1"},
			"AAAA": {"fd7a:115c:a1e0::1"},
		},
		"app": {
			"CNAME": {"self.example.com."},
		},
	}
	if !cmp.Equal(ts.entries, want) {
		t.Errorf("ts.entries = %v, want %v", ts.entries, want)
	}
	if got := testutil.ToFloat64(entriesGauge.WithLabelValues("example.com")); got != 2 {
		t.Errorf("entries = %v, want 2", got)
	}
	if got := testutil.ToFloat64(netmapUpdatesTotal.WithLabelValues("example.com")); got != 2 {
		t.Errorf("netmapUpdatesTotal = %v, want 2", got)
	}
}
