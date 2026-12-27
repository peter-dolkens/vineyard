package mesh

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync"
)

// Snapshot streams (package snapsync). Every machine's snapshot reaches the links that want it as a
// stream: one full snapshot, then deltas, each naming the exact state it applies to. This file is
// the daemon's side of it, for every path a snapshot travels:
//
//	our own snapshot  -> peers that subscribed to us                 (collectSelf, subscribe)
//	a peer's snapshot -> us, as legacy "snapshot" or snapf/snapd     (handleSnapFull, handleSnapDelta)
//	any snapshot      -> viewers, as legacy "update" or snapf/snapd  (publish)
//
// A link gets deltas only if its hello listed snapsync.Cap; everyone else gets exactly the messages
// older daemons send. For each delta link and source we remember the state we last sent it (sent),
// and a delta goes out only when it was made from that very state; anything else, and every
// fullEvery, gets a full snapshot. A relayed delta is checked against what we hold before it is
// applied and passed on, and the digest it carries is the source's own, so every hop and viewer
// verifies the same thing.

// fullEvery is the safety net: even when every delta has applied cleanly, a link gets a full
// snapshot of each source at least this often. A variable for tests.
var fullEvery = 5 * time.Minute

const (
	// resyncRetry is how long we wait for the full snapshot a resync asked for before asking again;
	// deltas arriving meanwhile are dropped, since there is no state they could apply to.
	resyncRetry = 10 * time.Second
)

// sentMark is what a delta link holds of one source: the state we last sent it, and when we last
// sent it a full snapshot.
type sentMark struct {
	st   *snapsync.State
	full time.Time
}

// lockSource serialises everything that changes or sends one machine's snapshot, so the states a
// link receives for it go out in the order they were made. Returns the unlock.
func (n *Node) lockSource(id string) func() {
	v, _ := n.sourceLocks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// builder makes states from id's whole snapshots, reusing the work for what did not change.
func (n *Node) builder(id string) *snapsync.Builder {
	v, _ := n.builders.LoadOrStore(id, &snapsync.Builder{})
	return v.(*snapsync.Builder)
}

// streamFor returns the state behind the stored entry for id, building it from the snapshot if the
// entry came from somewhere without one (the cache, a sync). Callers hold lockSource(id).
func (n *Node) streamFor(id string) *snapsync.State {
	n.mu.Lock()
	st := n.streams[id]
	e, ok := n.store[id]
	n.mu.Unlock()
	if !ok {
		return nil
	}
	if st != nil && st.Snap.Epoch == e.Snapshot.Epoch && st.Snap.Seq == e.Snapshot.Seq && st.Snap.At == e.Snapshot.At {
		return st
	}
	st, err := snapsync.FromSnapshot(e.Snapshot)
	if err != nil {
		n.logf("snapshot of %s: %v", id, err)
		return nil
	}
	n.mu.Lock()
	if cur, ok := n.store[id]; ok && cur.Snapshot.Seq == e.Snapshot.Seq && cur.Snapshot.At == e.Snapshot.At {
		n.streams[id] = st
	}
	n.mu.Unlock()
	return st
}

// commitLocked stores a new entry and the state behind it. Callers hold n.mu and lockSource(id).
func (n *Node) commitLocked(id string, e model.FleetEntry, st *snapsync.State) {
	n.store[id] = e
	if st != nil {
		n.streams[id] = st
	} else {
		delete(n.streams, id)
	}
}

func metaOf(e model.FleetEntry) *protocol.EntryMeta {
	return &protocol.EntryMeta{Online: e.Online, Via: e.Via, LastSeen: e.LastSeen, ReceivedAt: e.ReceivedAt}
}

const (
	sendLegacy = iota
	sendFull
	sendDelta
	sendMeta // a delta link already holds the state; only the entry's metadata changed
)

// publish sends a changed entry for machine id to every link that wants it: all viewers, and, for
// our own snapshot, the peers that subscribed. st is the state behind e.Snapshot and base the state
// it replaced (nil if none); patch, when the caller has one (a relayed delta), is the patch from
// base to st, passed on unchanged. Callers hold lockSource(id).
func (n *Node) publish(id string, e model.FleetEntry, st, base *snapsync.State, patch json.RawMessage) {
	type target struct {
		l      *link
		viewer bool
		kind   int
	}
	now := time.Now()
	n.mu.Lock()
	var ts []target
	decide := func(l *link, viewer bool) {
		if !l.deltas || st == nil {
			ts = append(ts, target{l, viewer, sendLegacy})
			return
		}
		m, ok := l.sent[id]
		fresh := ok && now.Sub(m.full) < fullEvery
		switch {
		case fresh && snapsync.Same(m.st, st):
			if viewer {
				ts = append(ts, target{l, viewer, sendMeta})
			}
			return // a peer needs no metadata
		case fresh && base != nil && snapsync.Same(m.st, base) && base.Epoch == st.Epoch:
			ts = append(ts, target{l, viewer, sendDelta})
		default:
			ts = append(ts, target{l, viewer, sendFull})
			m.full = now
		}
		m.st = st
		l.sent[id] = m
	}
	for v := range n.viewers {
		decide(v, true)
	}
	if id == n.cfg.MachineID {
		for l := range n.links {
			if l.role == "peer" && l.theySubscribed {
				decide(l, false)
			}
		}
	}
	n.mu.Unlock()
	if len(ts) == 0 {
		return
	}

	// Each message is built and marshalled once, however many links get it.
	cache := map[[2]int][]byte{}
	build := func(kind int, viewer bool) []byte {
		k := [2]int{kind, 0}
		if viewer {
			k[1] = 1
		}
		if b, ok := cache[k]; ok {
			return b
		}
		var v any
		var meta *protocol.EntryMeta
		if viewer {
			meta = metaOf(e)
		}
		switch kind {
		case sendLegacy:
			if viewer {
				v = protocol.Update{T: "update", Entry: e}
			} else {
				v = protocol.SnapshotMsg{T: "snapshot", Snapshot: e.Snapshot}
			}
		case sendFull:
			f := snapsync.Full(id, st)
			f.Meta = meta
			v = f
		case sendDelta:
			var d protocol.SnapDelta
			if patch != nil {
				d = protocol.SnapDelta{T: "snapd", Src: id, Epoch: st.Epoch, Base: base.Seq, BaseDig: base.Digest, Seq: st.Seq, Dig: st.Digest, Patch: patch}
			} else {
				d = snapsync.Delta(id, base, st, nil)
				patch = d.Patch // the viewer variant reuses it
			}
			d.Meta = meta
			v = d
		case sendMeta:
			d := snapsync.Delta(id, st, st, nil)
			d.Meta = meta
			v = d
		}
		b, err := json.Marshal(v)
		if err != nil {
			n.logf("snapshot of %s: %v", id, err)
			return nil
		}
		cache[k] = b
		return b
	}
	for _, t := range ts {
		if b := build(t.kind, t.viewer); b != nil {
			_ = t.l.conn.SendRaw(b, true)
		}
	}
}

// sendFullTo sends link l a full snapshot of id (in whatever form it takes) and records it.
// Callers hold lockSource(id).
func (n *Node) sendFullTo(l *link, id string) {
	n.mu.Lock()
	e, ok := n.store[id]
	viewer := l.role == "viewer"
	n.mu.Unlock()
	if !ok {
		return
	}
	if !l.deltas {
		if viewer {
			_ = l.conn.Send(protocol.Update{T: "update", Entry: e})
		} else {
			_ = l.conn.Send(protocol.SnapshotMsg{T: "snapshot", Snapshot: e.Snapshot})
		}
		return
	}
	st := n.streamFor(id)
	if st == nil {
		return
	}
	f := snapsync.Full(id, st)
	if viewer {
		f.Meta = metaOf(e)
	}
	n.mu.Lock()
	l.sent[id] = sentMark{st: st, full: time.Now()}
	n.mu.Unlock()
	_ = l.conn.Send(f)
}

// requestResync throws away what we hold of src's stream and asks the link it came on for a full
// snapshot, logging why. Until that arrives, deltas for src are dropped.
func (n *Node) requestResync(l *link, src, reason string) {
	n.mu.Lock()
	if at, ok := n.awaiting[src]; ok && time.Since(at) < resyncRetry {
		n.mu.Unlock()
		return
	}
	n.awaiting[src] = time.Now()
	delete(n.streams, src)
	n.resyncs++
	n.mu.Unlock()
	n.logf("snapshot resync: asking %s for a full snapshot of %s: %s", l.peerID, src, reason)
	_ = l.conn.Send(protocol.Resync{T: "resync", Src: src, Reason: reason})
}

// acceptPeerState stores a verified state of peer l.peerID and passes it on.
func (n *Node) acceptPeerState(l *link, st, base *snapsync.State, patch json.RawMessage) {
	now := time.Now().UnixMilli()
	via := "direct"
	if l.via != "" {
		via = l.via
	}
	entry := model.FleetEntry{Snapshot: st.Snap, Online: true, Via: via, LastSeen: now, ReceivedAt: now}
	n.mu.Lock()
	delete(n.awaiting, l.peerID)
	n.commitLocked(l.peerID, entry, st)
	if p := n.peers[l.peerID]; p != nil {
		p.lastSeen = time.Now()
		if macs := normaliseMACs(st.Snap.Host.MACs); len(macs) > 0 {
			p.macs = macs
		}
	}
	n.markCacheDirty()
	n.mu.Unlock()
	n.publish(l.peerID, entry, st, base, patch)
}

// handleLegacySnapshot takes a whole model.Snapshot from a peer that does not send streams (or a
// stream-capable peer before it saw our hello). Its digest is ours to compute.
func (n *Node) handleLegacySnapshot(l *link, s model.Snapshot) {
	defer n.lockSource(l.peerID)()
	st, err := n.builder(l.peerID).FromSnapshot(s)
	if err != nil {
		n.logf("snapshot from %s: %v", l.peerID, err)
		return
	}
	n.mu.Lock()
	base := n.streams[l.peerID]
	n.mu.Unlock()
	n.acceptPeerState(l, st, base, nil)
}

func (n *Node) handleSnapFull(l *link, m protocol.SnapFull) {
	if m.Src != l.peerID {
		n.logf("peer %s sent a snapshot of %s; ignored", l.peerID, m.Src)
		return
	}
	defer n.lockSource(m.Src)()
	st, err := snapsync.FromFull(m)
	if err != nil {
		n.requestResync(l, m.Src, "bad full snapshot: "+err.Error())
		return
	}
	n.mu.Lock()
	base := n.streams[m.Src]
	n.mu.Unlock()
	n.acceptPeerState(l, st, base, nil)
}

func (n *Node) handleSnapDelta(l *link, d protocol.SnapDelta) {
	if d.Src != l.peerID {
		n.logf("peer %s sent a delta for %s; ignored", l.peerID, d.Src)
		return
	}
	defer n.lockSource(d.Src)()
	n.mu.Lock()
	held := n.streams[d.Src]
	at, waiting := n.awaiting[d.Src]
	n.mu.Unlock()
	if waiting {
		if time.Since(at) >= resyncRetry {
			n.requestResync(l, d.Src, "still waiting for the full snapshot asked for")
		}
		return
	}
	next, err := held.Apply(d)
	if err != nil {
		n.requestResync(l, d.Src, err.Error())
		return
	}
	if next == held {
		return // nothing changed; peers send no metadata
	}
	n.acceptPeerState(l, next, held, d.Patch)
}

// handleResync answers a link that lost track of src: a viewer may ask about any machine, a peer
// only about us (the only snapshot we send peers).
func (n *Node) handleResync(l *link, r protocol.Resync) {
	if l.role != "viewer" && r.Src != n.cfg.MachineID {
		return
	}
	n.logf("snapshot resync: %s asked for a full snapshot of %s: %s", l.peerID, r.Src, r.Reason)
	defer n.lockSource(r.Src)()
	n.mu.Lock()
	delete(l.sent, r.Src)
	n.mu.Unlock()
	n.sendFullTo(l, r.Src)
}

// Resyncs is how many times this daemon has asked for a full snapshot because a stream went wrong.
func (n *Node) Resyncs() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.resyncs
}
