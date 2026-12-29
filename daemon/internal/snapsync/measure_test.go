package snapsync

import (
	"encoding/json"
	"testing"

	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync/fixture"
)

// sizes of the frogmouth-sized fixture, printed with -v.
func TestFixtureSize(t *testing.T) {
	s := fixture.Snapshot(25)
	b, _ := json.Marshal(s)
	var agents, ws, cmds, models, subs int
	for _, a := range s.Agents {
		x, _ := json.Marshal(a)
		agents += len(x)
		c, _ := json.Marshal(a.Managed.Commands)
		cmds += len(c)
		m, _ := json.Marshal(a.Managed.Models)
		models += len(m)
		sb, _ := json.Marshal(a.Subagents)
		subs += len(sb)
	}
	for _, w := range s.Workspaces {
		x, _ := json.Marshal(w.Agents)
		ws += len(x)
	}
	t.Logf("full %d bytes: agents %d (commands %d, models %d, subagents %d), workspaces[].agents %d", len(b), agents, cmds, models, subs, ws)
}

// TestDeltaSize: bytes on the wire for one typical change (one agent's state line), full against
// delta, for the frogmouth-sized fixture.
func TestDeltaSize(t *testing.T) {
	s0 := fixture.Snapshot(25)
	a, err := FromSnapshot(s0)
	if err != nil {
		t.Fatal(err)
	}
	legacy, _ := json.Marshal(s0)
	full, _ := json.Marshal(Full(fixture.Machine, a))
	total := 0
	cur := a
	for i := 1; i <= 10; i++ {
		next, err := FromSnapshot(fixture.Tick(cur.Snap, i))
		if err != nil {
			t.Fatal(err)
		}
		d := Delta(fixture.Machine, cur, next, nil)
		b, _ := json.Marshal(d)
		total += len(b)
		got, err := cur.Apply(d)
		if err != nil {
			t.Fatal(err)
		}
		if got.Digest != next.Digest {
			t.Fatal("digest differs after apply")
		}
		cur = next
	}
	t.Logf("legacy full %d bytes, snapf %d bytes, average delta %d bytes", len(legacy), len(full), total/10)
	if total/10 > 4096 {
		t.Fatalf("a one-line change costs %d bytes", total/10)
	}
}
