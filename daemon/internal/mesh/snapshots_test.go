package mesh

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync/fixture"
)

// farEnd is the far side of a test link: everything it receives, in order, on a channel, so a test
// can wait for a message or for silence without closing the connection on a timeout.
type farEnd struct {
	*Conn
	msgs chan []byte
}

func newFarEnd(c *Conn) *farEnd {
	f := &farEnd{Conn: c, msgs: make(chan []byte, 1024)}
	go func() {
		defer close(f.msgs)
		for {
			b, err := c.Recv(time.Minute)
			if err != nil {
				return
			}
			f.msgs <- b
		}
	}()
	return f
}

// streamLink connects a fake far end to n as a peer (or viewer) link that takes snapshot streams.
func streamLink(t *testing.T, n *Node, id, role string, deltas bool) (*link, *farEnd) {
	t.Helper()
	l, far := connectFakePeer(t, n, id)
	n.mu.Lock()
	l.role = role
	l.deltas = deltas
	l.sent = map[string]sentMark{}
	if role == "viewer" {
		n.viewers[l] = struct{}{}
		delete(n.peers, id)
	}
	n.mu.Unlock()
	return l, newFarEnd(far)
}

func msgType(b []byte) string {
	var env protocol.Envelope
	_ = json.Unmarshal(b, &env)
	return env.T
}

// next waits for the next message of one of the given types, skipping others.
func next(t *testing.T, f *farEnd, types ...string) (string, []byte) {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case b, ok := <-f.msgs:
			if !ok {
				t.Fatalf("waiting for %v: connection closed (%v)", types, f.Err())
			}
			ty := msgType(b)
			for _, want := range types {
				if ty == want {
					return ty, b
				}
			}
		case <-timeout:
			t.Fatalf("no %v", types)
		}
	}
}

// flush discards whatever has arrived by now.
func flush(f *farEnd) {
	time.Sleep(150 * time.Millisecond)
	for {
		select {
		case <-f.msgs:
		default:
			return
		}
	}
}

// quiet checks that none of the given message types arrives for a while. "snapd" means a delta
// with a patch; one that only carries metadata is "snapd-meta".
func quiet(t *testing.T, f *farEnd, d time.Duration, types ...string) {
	t.Helper()
	timeout := time.After(d)
	for {
		select {
		case b, ok := <-f.msgs:
			if !ok {
				return
			}
			ty := msgType(b)
			if ty == "snapd" && !strings.Contains(string(b), `"patch"`) {
				ty = "snapd-meta" // only the entry's metadata
			}
			for _, bad := range types {
				if ty == bad {
					t.Fatalf("unexpected %s: %.200s", ty, b)
				}
			}
		case <-timeout:
			return
		}
	}
}

func states(t *testing.T, epoch string, n int) []*snapsync.State {
	t.Helper()
	s := fixture.Snapshot(6)
	s.MachineID = "frog"
	s.Epoch = epoch
	var out []*snapsync.State
	for i := 0; i < n; i++ {
		if i > 0 {
			s = fixture.Tick(s, i)
		}
		st, err := snapsync.FromSnapshot(s)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, st)
	}
	return out
}

func storedDigest(t *testing.T, n *Node, id string) string {
	t.Helper()
	e, ok := n.entry(id)
	if !ok {
		return ""
	}
	st, err := snapsync.FromSnapshot(e.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return st.Digest
}

// streamDigest is the digest of the verified state n holds for id.
func streamDigest(n *Node, id string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if st := n.streams[id]; st != nil {
		return st.Digest
	}
	return ""
}

func waitDigest(t *testing.T, n *Node, id, want string) {
	t.Helper()
	waitFor(t, "stored state of "+id, func() bool { return storedDigest(t, n, id) == want })
}

func expectResync(t *testing.T, far *farEnd, src, reason string) {
	t.Helper()
	_, b := next(t, far, "resync")
	var r protocol.Resync
	_ = json.Unmarshal(b, &r)
	if r.Src != src || !strings.Contains(r.Reason, reason) {
		t.Fatalf("resync %+v, want %s for %q", r, src, reason)
	}
}

// Every way a stream can go wrong ends in a resync request and a full snapshot; the receiver never
// stores a state it cannot verify, and the viewer behind it (a relay hop) gets only verified states,
// with the source's own patch and digest.
func TestResyncOnEveryKindOfLostSync(t *testing.T) {
	n := newTestNode(t, "falcon")
	st := states(t, "e1", 6)
	peer, far := streamLink(t, n, "frog", "peer", true)
	_, viewer := streamLink(t, n, "falcon#viewer", "viewer", true)
	send := func(v any) {
		t.Helper()
		if err := far.Send(v); err != nil {
			t.Fatal(err)
		}
	}
	full := func(i int) { send(snapsync.Full("frog", st[i])) }
	delta := func(a, b int) protocol.SnapDelta { return snapsync.Delta("frog", st[a], st[b], nil) }

	full(0)
	waitDigest(t, n, "frog", st[0].Digest)
	if _, b := next(t, viewer, "snapf"); !strings.Contains(string(b), st[0].Digest) {
		t.Fatal("viewer's full snapshot does not carry the source digest")
	}

	// A delta that applies is passed on to the viewer byte for byte: same patch, same digest.
	d01 := delta(0, 1)
	send(d01)
	waitDigest(t, n, "frog", st[1].Digest)
	_, b := next(t, viewer, "snapd")
	var fwd protocol.SnapDelta
	_ = json.Unmarshal(b, &fwd)
	if fwd.Dig != st[1].Digest || string(fwd.Patch) != string(d01.Patch) || fwd.BaseDig != st[0].Digest {
		t.Fatalf("relayed delta changed on the way: %+v", fwd)
	}

	// Dropped delta: 1->2 never arrives, 2->3 does.
	flush(viewer)
	send(delta(2, 3))
	expectResync(t, far, "frog", "sequence gap")
	quiet(t, viewer, 200*time.Millisecond, "snapd", "snapf")
	if storedDigest(t, n, "frog") != st[1].Digest {
		t.Fatal("a delta that did not fit was stored")
	}
	send(delta(3, 4)) // still waiting for the full: dropped, not applied
	full(3)
	waitDigest(t, n, "frog", st[3].Digest)
	next(t, viewer, "snapf") // the viewer's base is gone too: it gets the full state

	// Reordered delta: an old one arrives after the state moved on.
	send(delta(3, 4))
	waitDigest(t, n, "frog", st[4].Digest)
	send(delta(2, 3))
	expectResync(t, far, "frog", "stale or reordered")
	full(4)
	waitDigest(t, n, "frog", st[4].Digest)

	// Corrupted delta, tampered on the way to the relay: the digest gives it away.
	flush(viewer)
	bad := delta(4, 5)
	bad.Patch = []byte(strings.Replace(string(bad.Patch), "step 5", "step X", 1))
	send(bad)
	expectResync(t, far, "frog", "digest mismatch")
	quiet(t, viewer, 200*time.Millisecond, "snapd")
	full(5)
	waitDigest(t, n, "frog", st[5].Digest)

	// The source restarted: a new epoch, and a delta from a base we never had.
	st2 := states(t, "e2", 2)
	send(snapsync.Delta("frog", st2[0], st2[1], nil))
	expectResync(t, far, "frog", "epoch changed")
	send(snapsync.Full("frog", st2[0]))
	waitDigest(t, n, "frog", st2[0].Digest)

	// Reconnect: a new link from the same peer starts with whatever we hold. A delta that fits it is
	// fine; a corrupted full snapshot is refused.
	peer.conn.Close()
	_, far = streamLink(t, n, "frog", "peer", true)
	send(snapsync.Delta("frog", st2[0], st2[1], nil))
	waitDigest(t, n, "frog", st2[1].Digest)
	f := snapsync.Full("frog", st2[1])
	f.Dig = st[0].Digest
	send(f)
	expectResync(t, far, "frog", "bad full snapshot")

	// The receiver restarted: it holds nothing, so any delta is refused.
	m := newTestNode(t, "falcon2")
	_, far2 := streamLink(t, m, "frog", "peer", true)
	if err := far2.Send(snapsync.Delta("frog", st2[0], st2[1], nil)); err != nil {
		t.Fatal(err)
	}
	expectResync(t, far2, "frog", "without a base")
	if n.Resyncs() != 5 || m.Resyncs() != 1 {
		t.Fatalf("resyncs counted: %d and %d, want 5 and 1", n.Resyncs(), m.Resyncs())
	}
}

// A viewer that lost track asks for a full snapshot and gets one; a viewer link without the
// capability gets legacy updates only.
func TestViewerResyncAndLegacyViewer(t *testing.T) {
	n := newTestNode(t, "falcon")
	st := states(t, "e1", 3)
	_, far := streamLink(t, n, "frog", "peer", true)
	_, v := streamLink(t, n, "falcon#new", "viewer", true)
	_, old := streamLink(t, n, "falcon#old", "viewer", false)
	_ = far.Send(snapsync.Full("frog", st[0]))
	next(t, v, "snapf")
	if ty, _ := next(t, old, "update", "snapf", "snapd"); ty != "update" {
		t.Fatalf("legacy viewer got %s", ty)
	}
	_ = far.Send(snapsync.Delta("frog", st[0], st[1], nil))
	next(t, v, "snapd")
	if ty, _ := next(t, old, "update", "snapf", "snapd"); ty != "update" {
		t.Fatalf("legacy viewer got %s", ty)
	}
	_ = v.Send(protocol.Resync{T: "resync", Src: "frog", Reason: "test"})
	_, b := next(t, v, "snapf")
	var m protocol.SnapFull
	_ = json.Unmarshal(b, &m)
	if m.Dig != st[1].Digest || m.Meta == nil || !m.Meta.Online {
		t.Fatalf("resync answer %+v", m)
	}
}

// Our own snapshot: a full one on subscribe, deltas after, a full one again on request and once the
// safety interval has passed; a peer without the capability gets legacy snapshots only.
func TestSourceStreamsItsOwnSnapshot(t *testing.T) {
	n := newTestNode(t, "frog")
	var tick atomic.Int64
	base := fixture.Snapshot(6)
	n.opts.Collect = func() model.Snapshot {
		s := base
		for i := 1; i <= int(tick.Load()); i++ {
			s = fixture.Tick(s, i)
		}
		return s
	}
	_, newPeer := streamLink(t, n, "falcon", "peer", true)
	_, oldPeer := streamLink(t, n, "hawk", "peer", false)
	_ = newPeer.Send(protocol.Ping{T: "subscribe"})
	_ = oldPeer.Send(protocol.Ping{T: "subscribe"})
	n.collectSelf(true)

	recv := &snapsync.Viewer{}
	apply := func(ty string, b []byte) *model.FleetEntry {
		t.Helper()
		e, rs := recv.Handle(ty, b)
		if rs != nil {
			t.Fatalf("receiver asked for a resync: %s", rs.Reason)
		}
		return e
	}
	ty, b := next(t, newPeer, "snapf", "snapd", "snapshot")
	if ty != "snapf" {
		t.Fatalf("first message on a stream link is %s", ty)
	}
	apply(ty, b)
	for i := 1; i <= 3; i++ {
		tick.Store(int64(i))
		n.collectSelf(false)
		ty, b := next(t, newPeer, "snapf", "snapd", "snapshot")
		if ty != "snapd" {
			t.Fatalf("change %d went out as %s", i, ty)
		}
		e := apply(ty, b)
		if want := "Bash: go test ./... (step " + strconv.Itoa(i) + ")"; e == nil || !hasDetail(e.Snapshot, want) {
			t.Fatalf("change %d not in the received state", i)
		}
	}
	for i := 0; i < 4; i++ {
		if ty, _ := next(t, oldPeer, "snapf", "snapd", "snapshot"); ty != "snapshot" {
			t.Fatalf("old peer got %s", ty)
		}
	}

	_ = newPeer.Send(protocol.Resync{T: "resync", Src: "frog", Reason: "test"})
	if ty, _ := next(t, newPeer, "snapf", "snapd"); ty != "snapf" {
		t.Fatalf("resync answered with %s", ty)
	}

	saved := fullEvery
	fullEvery = 0
	defer func() { fullEvery = saved }()
	tick.Store(4)
	n.collectSelf(false)
	if ty, _ := next(t, newPeer, "snapf", "snapd"); ty != "snapf" {
		t.Fatalf("safety-net change went out as %s", ty)
	}
}

func hasDetail(s model.Snapshot, detail string) bool {
	for _, a := range s.Agents {
		if a.StateDetail == detail {
			return true
		}
	}
	return false
}

// Three real daemons over loopback and a viewer: frog changes, falcon (new) relays it to a viewer
// that takes streams, hawk (an old daemon) watches frog too. falcon and the viewer get deltas that
// land on frog's own digest over a compressed link; hawk gets whole, uncompressed snapshots only.
func TestRelayChainAndMixedVersions(t *testing.T) {
	t.Setenv("VINEYARD_DIR", nodeDir(t))
	if err := config.GenerateFleetCert(); err != nil {
		t.Fatal(err)
	}
	var tick atomic.Int64
	base := fixture.Snapshot(8)
	frogCollect := func() model.Snapshot {
		s := base
		s = fixture.Tick(s, int(tick.Load()))
		return s
	}
	node := func(id string, collect func() model.Snapshot, peers ...protocol.PeerAddr) (*Node, string) {
		t.Helper()
		addr := "127.0.0.1:" + strconv.Itoa(freePort(t))
		cfg := config.New(id, id, 0, addr)
		cfg.Listen = addr
		cfg.Peers = peers
		cfg.Uplink = "off"
		awake := false
		cfg.KeepAwakeWhileWatched = &awake
		dir := nodeDir(t)
		for _, f := range []string{config.CertFile, config.KeyFile} {
			b, _ := os.ReadFile(config.Path(f))
			_ = os.WriteFile(dir+"/"+f, b, 0o600)
		}
		n, err := New(Options{Config: cfg, Version: "test", Dir: dir, Log: log.New(os.Stderr, id+" ", 0), Collect: collect})
		if err != nil {
			t.Fatal(err)
		}
		return n, addr
	}
	empty := func() model.Snapshot { return model.Snapshot{} }
	frog, frogAddr := node("frog", frogCollect)
	falcon, falconAddr := node("falcon", empty, protocol.PeerAddr{MachineID: "frog", Addr: frogAddr})
	hawk, _ := node("hawk", empty, protocol.PeerAddr{MachineID: "frog", Addr: frogAddr})
	hawk.legacyWire = true

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, n := range []*Node{frog, falcon, hawk} {
		go func() { _ = n.Run(ctx) }()
	}
	time.Sleep(100 * time.Millisecond)
	hawk.setWantFleet(true)

	// The viewer: VS Code's place, on falcon, taking streams.
	_, cli, err := FleetTLS()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tls.Dial("tcp", falconAddr, cli)
	if err != nil {
		t.Fatal(err)
	}
	vc := NewConn(raw)
	defer vc.Close()
	_ = vc.Send(protocol.Hello{T: "hello", Role: "viewer", MachineID: "falcon#test", Protocol: protocol.Version, Caps: []string{snapsync.Cap}})
	var mu sync.Mutex
	var viewerFrog *model.FleetEntry
	kinds := map[string]int{}
	recv := &snapsync.Viewer{Logf: t.Logf}
	go func() {
		for {
			b, err := vc.Recv(10 * time.Second)
			if err != nil {
				return
			}
			var env protocol.Envelope
			_ = json.Unmarshal(b, &env)
			mu.Lock()
			kinds[env.T]++
			mu.Unlock()
			if env.T == "snapf" || env.T == "snapd" {
				e, rs := recv.Handle(env.T, b)
				if rs != nil {
					_ = vc.Send(rs)
				}
				if e != nil && e.Snapshot.MachineID == "frog" {
					mu.Lock()
					viewerFrog = e
					mu.Unlock()
				}
			}
		}
	}()

	frogDigest := func() string {
		defer frog.lockSource("frog")()
		if st := frog.streamFor("frog"); st != nil {
			return st.Digest
		}
		return ""
	}
	viewerDigest := func() string {
		mu.Lock()
		defer mu.Unlock()
		if viewerFrog == nil {
			return ""
		}
		st, _ := snapsync.FromSnapshot(viewerFrog.Snapshot)
		return st.Digest
	}
	for i := 1; i <= 6; i++ {
		tick.Store(int64(i))
		frog.Kick()
		waitFor(t, "frog's change "+strconv.Itoa(i)+" to reach everyone", func() bool {
			want := frogDigest()
			return want != "" && streamDigest(falcon, "frog") == want && streamDigest(hawk, "frog") == want && viewerDigest() == want
		})
	}

	// Compression: on between the new daemons, never towards the old one, in either direction.
	compressed := func(n *Node, peer string) bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		p := n.peers[peer]
		if p == nil || p.link == nil {
			t.Fatalf("%s has no link to %s", n.cfg.MachineID, peer)
		}
		return p.link.conn.zStarted.Load()
	}
	if !compressed(falcon, "frog") || !compressed(frog, "falcon") {
		t.Fatal("falcon and frog should compress their link")
	}
	if compressed(hawk, "frog") || compressed(frog, "hawk") {
		t.Fatal("the old daemon's link must stay uncompressed")
	}

	falcon.mu.Lock()
	frx := falcon.rx
	falcon.mu.Unlock()
	hawk.mu.Lock()
	hrx := hawk.rx
	hawk.mu.Unlock()
	mu.Lock()
	vk := kinds["snapd"]
	mu.Unlock()
	t.Logf("falcon received %v; hawk received %v; viewer got %d deltas", frx, hrx, vk)
	// (falcon's one legacy snapshot is hawk's own: hawk is an old daemon.)
	if frx["snapd"][0] < 5 || frx["snapf"][0] != 1 || frx["snapshot"][0] > 1 {
		t.Fatalf("falcon should get deltas from frog: %v", frx)
	}
	if hrx["snapf"][0]+hrx["snapd"][0] != 0 || hrx["snapshot"][0] < 6 {
		t.Fatalf("hawk (old) should get whole snapshots only: %v", hrx)
	}
	if vk < 5 {
		t.Fatalf("the viewer got %d deltas", vk)
	}
	if falcon.Resyncs()+recv.Resyncs() != 0 {
		t.Fatalf("resyncs on a clean run: falcon %d, viewer %d", falcon.Resyncs(), recv.Resyncs())
	}
	// Average delta size against the legacy snapshot, for the record.
	if frx["snapd"][0] > 0 && hrx["snapshot"][0] > 0 {
		t.Logf("average delta %d bytes, average legacy snapshot %d bytes", frx["snapd"][1]/frx["snapd"][0], hrx["snapshot"][1]/hrx["snapshot"][0])
	}
}
