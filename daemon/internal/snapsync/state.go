package snapsync

import (
	"encoding/json"
	"fmt"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// Cap is the capability a hello advertises to receive snapshots as snapf/snapd messages, and to
// answer resync requests. Anyone without it gets full model.Snapshot messages exactly as before.
const Cap = "snapd1"

// State is one machine's snapshot as both ends of a stream agree on it.
type State struct {
	Epoch  string
	Seq    uint64
	Digest string
	Tree   any            // wire shape (shape.go); never modified
	Snap   model.Snapshot // the same state in the shape the rest of the daemon uses
}

// Error is why a snapshot message could not be used; Reason goes in the resync request and the log.
type Error struct{ Reason string }

func (e *Error) Error() string { return e.Reason }

func fail(format string, args ...any) *Error { return &Error{Reason: fmt.Sprintf(format, args...)} }

// FromSnapshot builds the state for a snapshot this daemon holds in full: its own, or one from a
// daemon that sends whole snapshots. The digest is computed here.
func FromSnapshot(s model.Snapshot) (*State, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	tree, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	w, err := toWire(tree)
	if err != nil {
		return nil, err
	}
	return &State{Epoch: s.Epoch, Seq: s.Seq, Digest: Digest(w), Tree: w, Snap: s}, nil
}

// FromFull checks a received full snapshot against its header and the source's digest.
func FromFull(m protocol.SnapFull) (*State, error) {
	tree, err := Decode(m.State)
	if err != nil {
		return nil, fail("undecodable snapshot: %v", err)
	}
	return fromTree(tree, m.Epoch, m.Seq, m.Dig)
}

func fromTree(tree any, epoch string, seq uint64, dig string) (*State, error) {
	if got := Digest(tree); got != dig {
		return nil, fail("digest mismatch (state %s, sender said %s)", got, dig)
	}
	legacy, err := fromWire(tree)
	if err != nil {
		return nil, fail("cannot expand snapshot: %v", err)
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		return nil, fail("cannot expand snapshot: %v", err)
	}
	var snap model.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fail("snapshot does not fit the model: %v", err)
	}
	if snap.Epoch != epoch || snap.Seq != seq {
		return nil, fail("header says %s/%d but the state is %s/%d", epoch, seq, snap.Epoch, snap.Seq)
	}
	return &State{Epoch: epoch, Seq: seq, Digest: dig, Tree: tree, Snap: snap}, nil
}

// Apply checks that d applies to s, applies it and checks the result against the source's digest.
// s may be nil (nothing held). A delta without a patch changes nothing but the entry's metadata;
// it returns s itself.
func (s *State) Apply(d protocol.SnapDelta) (*State, error) {
	if s == nil {
		return nil, fail("delta from %d without a base", d.Base)
	}
	if d.Epoch != s.Epoch {
		return nil, fail("epoch changed (have %q, delta for %q): the source restarted", s.Epoch, d.Epoch)
	}
	switch {
	case d.Base > s.Seq:
		return nil, fail("sequence gap: have %d, delta from %d", s.Seq, d.Base)
	case d.Base < s.Seq:
		return nil, fail("stale or reordered delta: have %d, delta from %d", s.Seq, d.Base)
	}
	if d.BaseDig != s.Digest {
		return nil, fail("base digest mismatch at %d (have %s, delta from %s)", s.Seq, s.Digest, d.BaseDig)
	}
	if len(d.Patch) == 0 || string(d.Patch) == "null" {
		if d.Seq != d.Base || d.Dig != s.Digest {
			return nil, fail("empty delta that claims a change (%d->%d)", d.Base, d.Seq)
		}
		return s, nil
	}
	if d.Seq <= d.Base {
		return nil, fail("delta does not move forward (%d->%d)", d.Base, d.Seq)
	}
	patch, err := Decode(d.Patch)
	if err != nil {
		return nil, fail("undecodable delta: %v", err)
	}
	tree, err := Apply(s.Tree, patch)
	if err != nil {
		return nil, fail("delta does not apply: %v", err)
	}
	return fromTree(tree, d.Epoch, d.Seq, d.Dig)
}

// Delta builds the message that takes a receiver from base to s (patch may be nil when only the
// metadata changed and s == base). The patch is computed if not given.
func Delta(src string, base, s *State, patch any) protocol.SnapDelta {
	d := protocol.SnapDelta{T: "snapd", Src: src, Epoch: s.Epoch, Base: base.Seq, BaseDig: base.Digest, Seq: s.Seq, Dig: s.Digest}
	if s == base || (base.Digest == s.Digest && base.Seq == s.Seq) {
		d.Seq, d.Dig = base.Seq, base.Digest
		return d
	}
	if patch == nil {
		patch, _ = Diff(base.Tree, s.Tree)
	}
	d.Patch = EncodePatch(patch)
	return d
}

// Full builds the full snapshot message for s.
func Full(src string, s *State) protocol.SnapFull {
	return protocol.SnapFull{T: "snapf", Src: src, Epoch: s.Epoch, Seq: s.Seq, Dig: s.Digest, State: EncodePatch(s.Tree)}
}

// Same reports whether two states are the same agreed state.
func Same(a, b *State) bool {
	return a != nil && b != nil && a.Epoch == b.Epoch && a.Seq == b.Seq && a.Digest == b.Digest
}
