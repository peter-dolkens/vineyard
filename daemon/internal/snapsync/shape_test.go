package snapsync

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync/fixture"
)

// roundTrip sends s through the wire shape and back, as a full snapshot.
func roundTrip(t *testing.T, s model.Snapshot) model.Snapshot {
	t.Helper()
	st, err := FromSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := FromFull(Full("m", st))
	if err != nil {
		t.Fatal(err)
	}
	return got.Snap
}

func sameJSON(t *testing.T, a, b model.Snapshot) {
	t.Helper()
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	if string(x) != string(y) {
		t.Fatalf("snapshot changed on the way\nwant %.400s\n got %.400s", x, y)
	}
}

func TestWireShapeRoundTrips(t *testing.T) {
	s := fixture.Snapshot(25)
	sameJSON(t, s, roundTrip(t, s))

	// Things the collector never produces must survive too, sent as they are.
	odd := fixture.Snapshot(4)
	odd.Agents[0].ID = "elsewhere::x"                          // id not derivable
	odd.Agents[1].MachineID = "other"                          // machineId not ours
	odd.Agents[2].Subagents[0].TranscriptPath = "/tmp/x.jsonl" // not beside its session
	odd.Agents[2].Subagents[1].TranscriptPath = ""             // missing where one would be derived
	odd.Agents[3].Managed.Commands = append(odd.Agents[3].Managed.Commands[:3:3], model.CommandInfo{Name: "only-here"})
	odd.Agents[3].Managed.Models = nil
	odd.Workspaces[0].ID = "custom"
	for i := range odd.Workspaces {
		if len(odd.Workspaces[i].Agents) > 0 {
			odd.Workspaces[i].Agents[0].StateDetail = "a copy that differs" // workspace keeps its copy
			break
		}
	}
	sameJSON(t, odd, roundTrip(t, odd))

	empty := model.Snapshot{MachineID: "m"}
	sameJSON(t, empty, roundTrip(t, empty))
}

func TestWireShapeIsSmaller(t *testing.T) {
	s := fixture.Snapshot(25)
	st, err := FromSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	legacy, _ := json.Marshal(s)
	wire := EncodePatch(st.Tree)
	root := st.Tree.(map[string]any)
	if n := len(root[catKey].(map[string]any)); n != 2 {
		t.Fatalf("%d catalogue entries, want 2 (one command list, one model list)", n)
	}
	size := func(v any) int { return len(EncodePatch(v)) }
	var subs, agents int
	for _, a := range root["agents"].([]any) {
		am := a.(map[string]any)
		agents += size(am)
		subs += size(am["subagents"])
	}
	t.Logf("legacy %d bytes, wire shape %d bytes: agents %d (of which subagents %d), catalogue %d, workspaces %d",
		len(legacy), len(wire), agents, subs, size(root[catKey]), size(root["workspaces"]))
	if len(wire)*5 > len(legacy) {
		t.Fatalf("wire shape is %d bytes of %d", len(wire), len(legacy))
	}
}

func TestCatalogueIsContentAddressed(t *testing.T) {
	st, err := FromSnapshot(fixture.Snapshot(3))
	if err != nil {
		t.Fatal(err)
	}
	full := Full("m", st)
	var tree map[string]any
	_ = json.Unmarshal(full.State, &tree)
	var h string
	for k := range tree[catKey].(map[string]any) {
		h = k
		break
	}

	// An entry whose content does not match its hash is refused, whatever the state digest says.
	tampered := strings.Replace(string(full.State), `"argumentHint":"[`, `"argumentHint":"[x`, 1) // only in the command list
	tt, _ := Decode([]byte(tampered))
	m := protocol.SnapFull{Epoch: full.Epoch, Seq: full.Seq, Dig: Digest(tt), State: []byte(tampered)}
	if _, err := FromFull(m); err == nil || !strings.Contains(err.Error(), "does not match its hash") {
		t.Fatalf("tampered catalogue: %v", err)
	}

	// A session referring to an entry that is not there fails the state; nothing is guessed.
	delete(tree[catKey].(map[string]any), h)
	b, _ := json.Marshal(tree)
	bt, _ := Decode(b)
	m = protocol.SnapFull{Epoch: full.Epoch, Seq: full.Seq, Dig: Digest(bt), State: b}
	if _, err := FromFull(m); err == nil || !strings.Contains(err.Error(), "not in the snapshot") {
		t.Fatalf("missing catalogue entry: %v", err)
	}
}

// A change to one session's command list adds one catalogue entry to the delta, not 25 copies.
func TestCommandListChangeCostsOneEntry(t *testing.T) {
	s := fixture.Snapshot(25)
	a, _ := FromSnapshot(s)
	s2 := s
	s2.Agents = append([]model.Agent(nil), s.Agents...)
	ag := s2.Agents[3]
	m := *ag.Managed
	m.Commands = append(append([]model.CommandInfo(nil), m.Commands...), model.CommandInfo{Name: "new-skill", Description: "Added by a plugin install."})
	ag.Managed = &m
	s2.Agents[3] = ag
	s2 = fixture.Tick(s2, 0) // the workspace copy follows, as from the collector
	s2.Agents[3] = ag
	for i := range s2.Workspaces {
		for k := range s2.Workspaces[i].Agents {
			if s2.Workspaces[i].Agents[k].ID == ag.ID {
				s2.Workspaces[i].Agents[k] = ag
			}
		}
	}
	b, _ := FromSnapshot(s2)
	d := Delta("m", a, b, nil)
	if got, err := a.Apply(d); err != nil || got.Digest != b.Digest {
		t.Fatalf("apply: %v", err)
	}
	t.Logf("command list change: %d byte delta", len(d.Patch))
	if len(d.Patch) > 40<<10 {
		t.Fatalf("delta is %d bytes", len(d.Patch))
	}
}
