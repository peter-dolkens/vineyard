package mesh

import (
	"crypto/tls"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// The link flap between falcon and frogmouth (0.3.38): frogmouth, on a phone hotspot, reaches falcon
// only through its SSH route "falcon.dolkens.net", i.e. straight to falcon. falcon's own dial to
// frogmouth, started before that link came up, landed later as a relay through cassowary (which
// frogmouth also reaches only through falcon), replaced the SSH link, and died with cassowary's link.
// Then a dial failing after frogmouth had reconnected marked it unreachable and tried to wake it.

func TestSSHRouteEndsAt(t *testing.T) {
	for _, c := range []struct {
		route string
		want  bool
	}{
		{"falcon.dolkens.net", true},
		{"FALCON.dolkens.net.", true},
		{"falcon", true},
		{"peter@falcon.dolkens.net", true},
		{"frogmouth.dolkens.net", true},
		{"home-bastion", false},
		{"falcon.example.com", false},
		{"", false},
		{"@", false},
	} {
		if got := sshRouteEndsAt(c.route, "falcon.dolkens.net", "frogmouth.dolkens.net"); got != c.want {
			t.Errorf("sshRouteEndsAt(%q) = %v, want %v", c.route, got, c.want)
		}
	}
}

// Both ends rank the same link alike: direct, SSH straight to either end, relayed, other SSH, public.
func TestViaRankAgreesAtBothEnds(t *testing.T) {
	falcon := newTestNode(t, "falcon.dolkens.net")
	frogmouth := newTestNode(t, "frogmouth.dolkens.net")
	rank := func(n *Node, peer, via string) int {
		return n.viaRank(&link{peerID: peer, via: via})
	}
	for _, via := range []string{"", "ssh:falcon.dolkens.net", "relay:cassowary.dolkens.net", "ssh:home-bastion", "public:falcon.example.com"} {
		if a, b := rank(falcon, "frogmouth.dolkens.net", via), rank(frogmouth, "falcon.dolkens.net", via); a != b {
			t.Errorf("%q ranks %d at falcon but %d at frogmouth", via, a, b)
		}
	}
	order := []string{"", "ssh:falcon.dolkens.net", "relay:cassowary.dolkens.net", "ssh:home-bastion", "public:falcon.example.com"}
	for i := 1; i < len(order); i++ {
		if rank(falcon, "frogmouth.dolkens.net", order[i-1]) >= rank(falcon, "frogmouth.dolkens.net", order[i]) {
			t.Errorf("%q should rank before %q", order[i-1], order[i])
		}
	}
}

// falcon holds frogmouth's inbound link over frogmouth's SSH route to falcon; an outbound relay that
// registers afterwards must be the one closed, and the other way round the SSH link must replace it.
func TestSSHRouteToUsBeatsRelayedDuplicate(t *testing.T) {
	hello := protocol.Hello{T: "hello", Role: "peer", MachineID: "frogmouth.dolkens.net", Listen: "frogmouth.dolkens.net:7734", Protocol: protocol.Version}
	for _, sshFirst := range []bool{true, false} {
		t.Run("sshFirst="+strconv.FormatBool(sshFirst), func(t *testing.T) {
			n := newTestNode(t, "falcon.dolkens.net")
			ours1, theirs1 := net.Pipe()
			sshLink := &link{conn: NewConn(ours1), outbound: false, peerID: "frogmouth.dolkens.net", role: "peer", via: "ssh:falcon.dolkens.net"}
			ours2, theirs2 := net.Pipe()
			relayLink := &link{conn: NewConn(ours2), outbound: true, peerID: "frogmouth.dolkens.net", role: "peer", via: "relay:cassowary.dolkens.net"}
			drain(theirs1)
			drain(theirs2)
			if sshFirst {
				n.register(sshLink, hello)
				n.register(relayLink, hello)
			} else {
				n.register(relayLink, hello)
				n.register(sshLink, hello)
			}
			select {
			case <-relayLink.conn.Done():
			case <-time.After(time.Second):
				t.Fatal("the relayed link was not closed")
			}
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.peers["frogmouth.dolkens.net"].link != sshLink {
				t.Fatal("the SSH-route link should have been kept")
			}
		})
	}
}

// drain reads and discards whatever register sends down a test link (subscribe, sync).
func drain(c net.Conn) {
	go func() {
		b := make([]byte, 4096)
		for {
			if _, err := c.Read(b); err != nil {
				return
			}
		}
	}()
}

// A dial that lands after the peer has linked to us, and is no better than that link, is dropped
// before its hello: it must not replace the working link.
func TestDialLandingAfterLinkIsDropped(t *testing.T) {
	n := newTestNode(t, "zebra")
	ln, err := tls.Listen("tcp", "127.0.0.1:0", memberServerTLS(t, n, "apple"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- err
			return
		}
		defer c.Close()
		_ = c.(*tls.Conn).Handshake()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		b := make([]byte, 1)
		_, err = c.Read(b)
		got <- err // nil would mean the dialler sent something (its hello)
	}()

	ours, theirs := net.Pipe()
	drain(theirs)
	existing := &link{conn: NewConn(ours), outbound: false, peerID: "apple", role: "peer"}
	p := &peerState{id: "apple", addr: ln.Addr().String(), addrs: []string{ln.Addr().String()}, dialing: true, link: existing}
	n.mu.Lock()
	n.peers["apple"] = p
	n.mu.Unlock()
	n.dial(p)

	select {
	case err := <-got:
		if err == nil {
			t.Fatal("the dialled connection was used (it sent a hello)")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the dialled connection was neither used nor closed")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if p.link != existing {
		t.Fatal("the existing link was replaced")
	}
	if p.dialing {
		t.Fatal("dialing left set after dropping the connection")
	}
	select {
	case <-existing.conn.Done():
		t.Fatal("the existing link was closed")
	default:
	}
}

// A dial that fails after the peer has linked to us must not mark it unreachable, back off, or try to
// wake it.
func TestFailedDialWhileLinkedIsNotUnreachable(t *testing.T) {
	n := newTestNode(t, "zebra")
	closed := "127.0.0.1:" + strconv.Itoa(freePort(t)) // nothing listens: refused at once
	ours, theirs := net.Pipe()
	drain(theirs)
	existing := &link{conn: NewConn(ours), outbound: false, peerID: "apple", role: "peer", via: "ssh:zebra"}
	p := &peerState{id: "apple", addr: closed, addrs: []string{closed}, dialing: true, link: existing,
		macs: []string{"02:00:00:00:00:01"}, lastErr: "direct: no answer within 1s"}
	n.mu.Lock()
	n.peers["apple"] = p
	n.mu.Unlock()
	n.dial(p)

	n.mu.Lock()
	defer n.mu.Unlock()
	if p.dialing {
		t.Error("dialing left set")
	}
	if p.backoff != 0 || !p.nextDial.IsZero() {
		t.Errorf("backed off (%v, next %v)", p.backoff, p.nextDial)
	}
	if !p.lastWake.IsZero() {
		t.Error("tried to wake a linked peer")
	}
	if p.lastErr != "direct: no answer within 1s" {
		t.Errorf("lastErr changed to %q", p.lastErr)
	}
}

// maybeWake leaves a linked peer alone, even when asked to force it.
func TestNoWakeWhileLinked(t *testing.T) {
	n := newTestNode(t, "zebra")
	ours, _ := net.Pipe()
	p := &peerState{id: "apple", addrs: []string{"127.0.0.1:1"}, macs: []string{"02:00:00:00:00:01"},
		link: &link{conn: NewConn(ours), peerID: "apple", role: "peer"}}
	n.mu.Lock()
	n.peers["apple"] = p
	n.mu.Unlock()
	n.maybeWake(p, false)
	n.maybeWake(p, true)
	n.mu.Lock()
	defer n.mu.Unlock()
	if !p.lastWake.IsZero() || p.lastErr != "" {
		t.Fatalf("woke a linked peer (lastErr %q)", p.lastErr)
	}
}

// A link coming up clears the wake notice a failed dial left behind; a direct one clears any error.
func TestLinkClearsStaleUnreachable(t *testing.T) {
	n := newTestNode(t, "zebra")
	for i, c := range []struct{ via, before, after string }{
		{"ssh:zebra", "unreachable; sent wake-on-LAN", ""},
		{"relay:forge", "direct: i/o timeout", "direct: i/o timeout"},
		{"", "direct: i/o timeout", ""},
	} {
		id := "peer" + strconv.Itoa(i)
		addr := id + ":7734"
		hello := protocol.Hello{T: "hello", Role: "peer", MachineID: id, Listen: addr, Protocol: protocol.Version}
		n.mu.Lock()
		// The address is known already, so an indirect link does not start a direct probe (which
		// would set lastErr behind the test's back).
		n.peers[id] = &peerState{id: id, addr: addr, addrs: []string{addr}, lastErr: c.before}
		n.mu.Unlock()
		ours, theirs := net.Pipe()
		drain(theirs)
		n.register(&link{conn: NewConn(ours), peerID: id, role: "peer", via: c.via}, hello)
		n.mu.Lock()
		got := n.peers[id].lastErr
		n.mu.Unlock()
		if got != c.after {
			t.Errorf("via %q: lastErr %q, want %q", c.via, got, c.after)
		}
	}
}

// The relayed link can drop while probeDirect is still dialling (this machine's Wi-Fi reconnecting,
// 0.3.39). The probe must carry on to the direct link, not crash the daemon and its sessions.
func TestProbeDirectSurvivesRelayDroppingMidDial(t *testing.T) {
	n := newTestNode(t, "zebra")
	ln, err := tls.Listen("tcp", "127.0.0.1:0", memberServerTLS(t, n, "apple"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- err
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, err = c.Read(make([]byte, 1))
		got <- err // nil: the probe went on to say hello
	}()

	ours, theirs := net.Pipe()
	drain(theirs)
	relayed := &link{conn: NewConn(ours), outbound: true, peerID: "apple", role: "peer", via: "relay:forge"}
	n.register(relayed, protocol.Hello{T: "hello", Role: "peer", MachineID: "apple", Protocol: protocol.Version})
	n.mu.Lock()
	p := n.peers["apple"]
	p.addrs = []string{ln.Addr().String()}
	n.mu.Unlock()
	n.dialFilter = func(addrs []string) []string { // runs once the probe has let go of the lock
		n.unregister(relayed)
		return addrs
	}
	n.probeDirect(p)
	if err := <-got; err != nil {
		t.Fatalf("no hello on the direct link: %v", err)
	}
}
