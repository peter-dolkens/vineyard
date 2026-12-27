package snapsync

import (
	"strings"
	"testing"

	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync/fixture"
)

// chain returns four successive states of a small fixture.
func chain(t *testing.T) []*State {
	t.Helper()
	s := fixture.Snapshot(5)
	s.Epoch = "ep1"
	var states []*State
	for i := 0; i < 4; i++ {
		if i > 0 {
			s = fixture.Tick(s, i)
		}
		st, err := FromSnapshot(s)
		if err != nil {
			t.Fatal(err)
		}
		states = append(states, st)
	}
	return states
}

func TestStreamRejectsWhatDoesNotFit(t *testing.T) {
	st := chain(t)
	d01 := Delta("m", st[0], st[1], nil)
	d12 := Delta("m", st[1], st[2], nil)
	d23 := Delta("m", st[2], st[3], nil)

	// In order, every delta applies and lands on the source's digest.
	cur := st[0]
	for _, d := range []deltaT{d01, d12, d23} {
		next, err := cur.Apply(d)
		if err != nil {
			t.Fatal(err)
		}
		cur = next
	}
	if cur.Digest != st[3].Digest {
		t.Fatal("chain did not reach the last state")
	}

	cases := []struct {
		name string
		held *State
		d    deltaT
		want string
	}{
		{"dropped delta", st[0], d12, "sequence gap"},
		{"reordered delta", st[2], d12, "stale or reordered"},
		{"no base after a restart", nil, d01, "without a base"},
		{"source restarted", st[0], func() deltaT { d := d01; d.Epoch = "ep2"; return d }(), "epoch changed"},
		{"different state at the same seq", st[0], func() deltaT { d := d01; d.BaseDig = st[1].Digest; return d }(), "base digest mismatch"},
		{"corrupted patch value", st[0], func() deltaT {
			d := d01
			d.Patch = []byte(strings.Replace(string(d.Patch), "step 1", "step 9", 1))
			return d
		}(), "digest mismatch"},
		{"corrupted patch structure", st[0], func() deltaT { d := d01; d.Patch = []byte(`{"o":{"nope":{"o":{}}}}`); return d }(), "does not apply"},
		{"truncated patch", st[0], func() deltaT { d := d01; d.Patch = d.Patch[:len(d.Patch)/2]; return d }(), "undecodable"},
		{"tampered digest", st[0], func() deltaT { d := d01; d.Dig = st[2].Digest; return d }(), "digest mismatch"},
		{"empty delta claiming a change", st[0], func() deltaT { d := d01; d.Patch = nil; return d }(), "claims a change"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.held.Apply(c.d)
			if err == nil {
				t.Fatalf("applied (got %v)", got != nil)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q, want %q", err, c.want)
			}
		})
	}
}

func TestFullIsCheckedAgainstItsDigest(t *testing.T) {
	st := chain(t)
	f := Full("m", st[1])
	if got, err := FromFull(f); err != nil || got.Digest != st[1].Digest {
		t.Fatalf("good full snapshot refused: %v", err)
	}
	bad := f
	bad.State = []byte(strings.Replace(string(f.State), "step 1", "step 7", 1))
	if _, err := FromFull(bad); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("corrupted full snapshot: %v", err)
	}
	hdr := f
	hdr.Seq = 99
	if _, err := FromFull(hdr); err == nil {
		t.Fatal("full snapshot with the wrong header accepted")
	}
}

type deltaT = protocol.SnapDelta
