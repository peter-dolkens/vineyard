package snapsync

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// Viewer is the receiving end of snapshot streams for a viewer that keeps fleet entries in the
// legacy shape (the web app's bridge, the agent tools' client): it turns snapf and snapd messages
// into whole FleetEntries and says when to ask for a resync. One per connection.
type Viewer struct {
	Logf func(string, ...any)

	mu       sync.Mutex
	streams  map[string]*State
	awaiting map[string]time.Time
	resyncs  int
}

// RetryAfter is how long a viewer waits for a full snapshot it asked for before asking again.
const RetryAfter = 10 * time.Second

func (v *Viewer) logf(format string, args ...any) {
	if v.Logf != nil {
		v.Logf(format, args...)
	}
}

// Handle takes one snapf or snapd line. It returns the entry to store when the message applied, and
// a resync request to send when it did not; never both.
func (v *Viewer) Handle(t string, line []byte) (*model.FleetEntry, *protocol.Resync) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.streams == nil {
		v.streams = map[string]*State{}
		v.awaiting = map[string]time.Time{}
	}
	switch t {
	case "snapf":
		var m protocol.SnapFull
		if err := json.Unmarshal(line, &m); err != nil || m.Src == "" {
			return nil, nil
		}
		st, err := FromFull(m)
		if err != nil {
			return nil, v.resyncLocked(m.Src, "bad full snapshot: "+err.Error())
		}
		delete(v.awaiting, m.Src)
		v.streams[m.Src] = st
		return entry(st, m.Meta), nil
	case "snapd":
		var d protocol.SnapDelta
		if err := json.Unmarshal(line, &d); err != nil || d.Src == "" {
			return nil, nil
		}
		if at, ok := v.awaiting[d.Src]; ok {
			if time.Since(at) >= RetryAfter {
				return nil, v.resyncLocked(d.Src, "still waiting for the full snapshot asked for")
			}
			return nil, nil
		}
		st, err := v.streams[d.Src].Apply(d)
		if err != nil {
			return nil, v.resyncLocked(d.Src, err.Error())
		}
		v.streams[d.Src] = st
		return entry(st, d.Meta), nil
	}
	return nil, nil
}

// State is the state held of a machine, nil if none. States are never modified.
func (v *Viewer) State(src string) *State {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.streams[src]
}

func (v *Viewer) resyncLocked(src, reason string) *protocol.Resync {
	if at, ok := v.awaiting[src]; ok && time.Since(at) < RetryAfter {
		return nil
	}
	delete(v.streams, src)
	v.awaiting[src] = time.Now()
	v.resyncs++
	v.logf("snapshot resync: asking for a full snapshot of %s: %s", src, reason)
	return &protocol.Resync{T: "resync", Src: src, Reason: reason}
}

// Resyncs counts the resyncs this viewer has asked for.
func (v *Viewer) Resyncs() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.resyncs
}

func entry(st *State, meta *protocol.EntryMeta) *model.FleetEntry {
	e := &model.FleetEntry{Snapshot: st.Snap}
	if meta != nil {
		e.Online, e.Via, e.LastSeen, e.ReceivedAt = meta.Online, meta.Via, meta.LastSeen, meta.ReceivedAt
	}
	return e
}
