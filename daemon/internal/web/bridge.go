package web

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/mesh"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync"
)

// linger keeps the viewer link this long after the last browser leaves, so a reload or a hop between
// pages does not detach and re-attach (the daemon adds its own 30 s grace on top). A var for tests.
var linger = 15 * time.Second

const (
	// viewerPing keeps the link inside the daemon's 95 s idle limit; it goes over loopback only.
	viewerPing = 30 * time.Second
	// upstreamIdle is how long a silent daemon link is trusted: it answers our pings within this.
	upstreamIdle = 95 * time.Second
	maxBackoff   = 30 * time.Second
)

// Bridge is the web server's one viewer link to the local daemon, shared by every browser. It is
// open only while at least one browser holds the event stream (plus linger), so a phone that is put
// away leaves the fleet as quiet as a closed VS Code window.
type Bridge struct {
	dial func() (*mesh.Conn, error)
	logf func(string, ...any)

	mu      sync.Mutex
	conn    *mesh.Conn
	state   string // idle | connecting | connected | disconnected
	lastErr string
	self    string
	order   []string         // machine ids in first-seen order, for a stable fleet message
	entries map[string]*held // machine id → what the daemon last said of it
	peers   json.RawMessage
	clients map[*client]struct{}
	pending map[string]chan protocol.Response
	linger  *time.Timer
	running bool // the dial loop is alive; there is never more than one
	// streams checks and applies the daemon's snapshot streams; one per daemon connection, used only
	// by the pump.
	streams *snapsync.Viewer
}

// held is one machine as the daemon last described it. st is the state browsers that take deltas hold
// of it: all of them get every message from the moment they subscribe (or are dropped), so what the
// bridge last sent is what each of them has. raw is the entry in the legacy shape, for browsers that do
// not; it is nil until one of those needs it.
type held struct {
	entry model.FleetEntry
	st    *snapsync.State
	raw   json.RawMessage
}

func (h *held) legacy() json.RawMessage {
	if h.raw == nil {
		h.raw, _ = json.Marshal(h.entry)
	}
	return h.raw
}

type client struct {
	ch chan []byte
	// deltas: the page understands snapf/snapd (src/core/snapsync.ts). A page loaded from an older
	// version does not ask for them and gets whole entries.
	deltas bool
}

func NewBridge(dial func() (*mesh.Conn, error), logf func(string, ...any)) *Bridge {
	return &Bridge{
		dial:    dial,
		logf:    logf,
		state:   "idle",
		entries: map[string]*held{},
		clients: map[*client]struct{}{},
		pending: map[string]chan protocol.Response{},
	}
}

// subscribe registers a browser. The returned channel starts with the current state and, when the
// daemon link is up, the whole fleet; it is closed if the browser falls too far behind.
func (b *Bridge) subscribe(deltas bool) *client {
	c := &client{ch: make(chan []byte, 512), deltas: deltas}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clients[c] = struct{}{}
	if b.linger != nil {
		b.linger.Stop()
		b.linger = nil
	}
	if !b.running {
		b.running = true
		b.state = "connecting"
		b.broadcastLocked(same(b.stateMsgLocked()))
		go b.run()
	} else {
		c.ch <- b.stateMsgLocked()
	}
	if b.state == "connected" && len(b.entries) > 0 {
		c.ch <- b.fleetMsgLocked(deltas)
	}
	return c
}

func (b *Bridge) unsubscribe(c *client) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.clients[c]; !ok {
		return
	}
	delete(b.clients, c)
	if len(b.clients) == 0 && b.linger == nil {
		b.linger = time.AfterFunc(linger, b.detachIfUnwatched)
	}
}

func (b *Bridge) detachIfUnwatched() {
	b.mu.Lock()
	b.linger = nil
	if len(b.clients) > 0 {
		b.mu.Unlock()
		return
	}
	conn := b.conn
	b.conn = nil
	b.state = "idle"
	b.entries = map[string]*held{}
	b.order = nil
	b.peers = nil
	b.mu.Unlock()
	if conn != nil {
		b.logf("no browsers left; detached from the daemon")
		conn.Close()
	}
}

// stillWatched reports whether a browser is attached; when none is, the dial loop ends.
func (b *Bridge) stillWatched() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.clients) == 0 {
		b.running = false
		return false
	}
	return true
}

// run dials the daemon and pumps its messages until the link drops, then retries with backoff for
// as long as someone is watching.
func (b *Bridge) run() {
	backoff := time.Second
	for b.stillWatched() {
		conn, err := b.dial()
		if err != nil {
			b.setState("disconnected", err.Error())
			time.Sleep(backoff)
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		backoff = time.Second
		b.mu.Lock()
		if len(b.clients) == 0 {
			b.running = false
			b.mu.Unlock()
			conn.Close()
			return
		}
		b.conn = conn
		b.state = "connected"
		b.lastErr = ""
		b.broadcastLocked(same(b.stateMsgLocked()))
		b.mu.Unlock()
		b.logf("attached to the local daemon as a viewer")

		b.pump(conn)

		b.mu.Lock()
		if b.conn == conn {
			b.conn = nil
		}
		for id, ch := range b.pending {
			close(ch)
			delete(b.pending, id)
		}
		b.mu.Unlock()
		msg := "daemon connection closed"
		if err := conn.Err(); err != nil {
			msg = err.Error()
		}
		b.setState("disconnected", msg)
		time.Sleep(backoff)
	}
}

func (b *Bridge) setState(state, errText string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.clients) == 0 {
		return // detached on purpose; the state stays idle
	}
	b.state = state
	b.lastErr = errText
	b.broadcastLocked(same(b.stateMsgLocked()))
}

func (b *Bridge) pump(conn *mesh.Conn) {
	b.streams = &snapsync.Viewer{Logf: b.logf}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(viewerPing)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-conn.Done():
				return
			case <-t.C:
				_ = conn.Send(protocol.Ping{T: "ping"})
			}
		}
	}()
	for {
		line, err := conn.Recv(upstreamIdle)
		if err != nil {
			return
		}
		b.handle(conn, line)
	}
}

func (b *Bridge) handle(conn *mesh.Conn, line []byte) {
	var env protocol.Envelope
	if json.Unmarshal(line, &env) != nil {
		return
	}
	switch env.T {
	case "ping":
		_ = conn.Send(protocol.Ping{T: "pong"})
	case "snapf", "snapd":
		e, resync := b.streams.Handle(env.T, line)
		if resync != nil {
			_ = conn.Send(resync)
		}
		if e == nil {
			return
		}
		var d *protocol.SnapDelta
		if env.T == "snapd" {
			d = &protocol.SnapDelta{}
			if json.Unmarshal(line, d) != nil {
				d = nil
			}
		}
		b.mu.Lock()
		b.updateLocked(*e, nil, b.streams.State(e.Snapshot.MachineID), d, line)
		b.mu.Unlock()
	case "fleet":
		var f struct {
			Self    string            `json:"self"`
			Entries []json.RawMessage `json:"entries"`
			Peers   json.RawMessage   `json:"peers"`
		}
		if json.Unmarshal(line, &f) != nil {
			return
		}
		b.mu.Lock()
		b.self = f.Self
		b.entries = map[string]*held{}
		b.order = nil
		for _, raw := range f.Entries {
			var e model.FleetEntry
			if json.Unmarshal(raw, &e) == nil && e.Snapshot.MachineID != "" {
				b.putLocked(&held{entry: e, st: b.stateOf(e), raw: raw})
			}
		}
		b.peers = f.Peers
		b.broadcastLocked(func(deltas bool) []byte { return b.fleetMsgLocked(deltas) })
		b.mu.Unlock()
	case "update": // a daemon that does not send streams
		var u struct {
			Entry json.RawMessage `json:"entry"`
		}
		var e model.FleetEntry
		if json.Unmarshal(line, &u) != nil || len(u.Entry) == 0 || json.Unmarshal(u.Entry, &e) != nil || e.Snapshot.MachineID == "" {
			return
		}
		b.mu.Lock()
		b.updateLocked(e, u.Entry, b.stateOf(e), nil, nil)
		b.mu.Unlock()
	case "peerstatus":
		var p struct {
			Peers json.RawMessage `json:"peers"`
		}
		if json.Unmarshal(line, &p) != nil {
			return
		}
		b.mu.Lock()
		b.peers = p.Peers
		b.broadcastLocked(same(line))
		b.mu.Unlock()
	case "res":
		var r protocol.Response
		if json.Unmarshal(line, &r) != nil {
			return
		}
		b.mu.Lock()
		ch := b.pending[r.ID]
		delete(b.pending, r.ID)
		b.mu.Unlock()
		if ch != nil {
			ch <- r
		}
	}
}

// stateOf builds the stream state of an entry that came whole; nil if it cannot, and then the machine
// goes to every browser in the legacy shape.
func (b *Bridge) stateOf(e model.FleetEntry) *snapsync.State {
	st, err := snapsync.FromSnapshot(e.Snapshot)
	if err != nil {
		b.logf("web: snapshot of %s: %v", e.Snapshot.MachineID, err)
		return nil
	}
	return st
}

func (b *Bridge) putLocked(h *held) {
	id := h.entry.Snapshot.MachineID
	if _, ok := b.entries[id]; !ok {
		b.order = append(b.order, id)
	}
	b.entries[id] = h
}

// updateLocked stores a machine's new entry and tells every browser: those that take deltas get what
// changed since the state they hold, or the machine whole when there is no such state. d, when the
// daemon sent a delta, is that message and line its bytes, passed on as they are if they apply.
func (b *Bridge) updateLocked(e model.FleetEntry, raw json.RawMessage, st *snapsync.State, d *protocol.SnapDelta, line []byte) {
	id := e.Snapshot.MachineID
	var prev *snapsync.State
	if h := b.entries[id]; h != nil {
		prev = h.st
	}
	h := &held{entry: e, st: st, raw: raw}
	b.putLocked(h)
	b.broadcastLocked(func(deltas bool) []byte {
		if !deltas || st == nil {
			out, _ := json.Marshal(protocol.Update{T: "update", Entry: e})
			return out
		}
		meta := &protocol.EntryMeta{Online: e.Online, Via: e.Via, LastSeen: e.LastSeen, ReceivedAt: e.ReceivedAt}
		var out []byte
		switch {
		case prev != nil && d != nil && d.Epoch == prev.Epoch && d.Base == prev.Seq && d.BaseDig == prev.Digest:
			return line
		case prev != nil && prev.Epoch == st.Epoch && (snapsync.Same(prev, st) || st.Seq > prev.Seq):
			m := snapsync.Delta(id, prev, st, nil)
			m.Meta = meta
			out, _ = json.Marshal(m)
		default:
			m := snapsync.Full(id, st)
			m.Meta = meta
			out, _ = json.Marshal(m)
		}
		return out
	})
}

func (b *Bridge) stateMsgLocked() []byte {
	out, _ := json.Marshal(map[string]string{"t": "state", "state": b.state, "error": b.lastErr})
	return out
}

// fleetMsgLocked is the whole fleet. For a browser that takes deltas, "streams" holds each machine as
// the snapf message its deltas then build on, and "entries" only machines without a stream state.
func (b *Bridge) fleetMsgLocked(deltas bool) []byte {
	entries := make([]json.RawMessage, 0, len(b.order))
	streams := []protocol.SnapFull{}
	for _, id := range b.order {
		h := b.entries[id]
		if !deltas || h.st == nil {
			entries = append(entries, h.legacy())
			continue
		}
		f := snapsync.Full(id, h.st)
		f.Meta = &protocol.EntryMeta{Online: h.entry.Online, Via: h.entry.Via, LastSeen: h.entry.LastSeen, ReceivedAt: h.entry.ReceivedAt}
		streams = append(streams, f)
	}
	peers := b.peers
	if len(peers) == 0 {
		peers = json.RawMessage("[]")
	}
	m := map[string]any{"t": "fleet", "self": b.self, "entries": entries, "peers": peers}
	if deltas {
		m["streams"] = streams
	}
	out, _ := json.Marshal(m)
	return out
}

func same(msg []byte) func(bool) []byte { return func(bool) []byte { return msg } }

// broadcastLocked hands a message to every browser, built at most once for those that take deltas and
// once for those that do not; one that cannot keep up is dropped (its stream ends and the page
// reconnects) rather than holding up the rest.
func (b *Bridge) broadcastLocked(build func(deltas bool) []byte) {
	msgs := map[bool][]byte{}
	dropped := false
	for c := range b.clients {
		msg, ok := msgs[c.deltas]
		if !ok {
			msg = build(c.deltas)
			msgs[c.deltas] = msg
		}
		select {
		case c.ch <- msg:
		default:
			delete(b.clients, c)
			close(c.ch)
			dropped = true
		}
	}
	if dropped && len(b.clients) == 0 && b.linger == nil {
		b.linger = time.AfterFunc(linger, b.detachIfUnwatched)
	}
}

var errNotConnected = errors.New("not connected to the local daemon")

// Request relays one operation to the daemon (and through it to any machine) and waits for the answer.
func (b *Bridge) Request(target, op string, args json.RawMessage, timeout time.Duration) (json.RawMessage, error) {
	b.mu.Lock()
	conn := b.conn
	if conn == nil {
		b.mu.Unlock()
		return nil, errNotConnected
	}
	id := newID()
	ch := make(chan protocol.Response, 1)
	b.pending[id] = ch
	b.mu.Unlock()

	if err := conn.Send(protocol.Request{T: "req", ID: id, Target: target, Op: op, Args: args}); err != nil {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return nil, err
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r, ok := <-ch:
		if !ok {
			return nil, errors.New("daemon disconnected")
		}
		if !r.OK {
			if r.Error == "" {
				r.Error = "request failed"
			}
			return nil, errors.New(r.Error)
		}
		return r.Data, nil
	case <-t.C:
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return nil, errors.New("request timed out")
	}
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
