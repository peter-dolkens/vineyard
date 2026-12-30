package snapsync

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"testing"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync/fixture"
)

var update = flag.Bool("update", false, "rewrite test/fixtures/snapsync.json")

const vectorFile = "../../../test/fixtures/snapsync.json"

// TestVectorsForTypeScript keeps a recorded stream for src/core/snapsync.ts to replay
// (test/snapsync.test.ts): messages this package sends, and the snapshot each one must lead to. A
// change of format shows up here first; after an intended one, run it with -update.
func TestVectorsForTypeScript(t *testing.T) {
	s := fixture.Snapshot(3)
	s.Epoch = "ep1"
	for i := range s.Agents { // the full lists only make the file big
		m := *s.Agents[i].Managed
		m.Commands, m.Models = m.Commands[:3], m.Models[:2]
		s.Agents[i].Managed = &m
		s.Agents[i].Subagents = s.Agents[i].Subagents[:2]
	}
	regroup := func(s *model.Snapshot) {
		s.Workspaces = append([]model.Workspace(nil), s.Workspaces...)
		for w := range s.Workspaces {
			s.Workspaces[w].Agents = []model.Agent{}
			for _, a := range s.Agents {
				if a.WorkspacePath == s.Workspaces[w].Path {
					s.Workspaces[w].Agents = append(s.Workspaces[w].Agents, a)
				}
			}
		}
	}
	regroup(&s)
	next := func(s model.Snapshot, change func(*model.Snapshot)) model.Snapshot {
		s.Seq++
		s.At += 1000
		s.Agents = append([]model.Agent(nil), s.Agents...)
		change(&s)
		regroup(&s)
		return s
	}
	snaps := []model.Snapshot{s, fixture.Tick(s, 1)}
	add := func(change func(*model.Snapshot)) { snaps = append(snaps, next(snaps[len(snaps)-1], change)) }
	add(func(s *model.Snapshot) { // text that escapes differently in the two languages, and odd numbers
		s.Agents[0].Title = "caf\u00e9 \U0001F347 <b>&\u2028 \"q\" \\ \x01\x7f\t"
		m := *s.Agents[0].Managed
		m.CostUSD = 1e-7
		m.Commands = append([]model.CommandInfo{{Name: "constructor", Description: "a name objects already have"}, {Name: "__proto__", Description: "so has this"}}, m.Commands...)
		s.Agents[0].Managed = &m
	})
	add(func(s *model.Snapshot) { s.Agents = s.Agents[1:] }) // a session ends
	add(func(s *model.Snapshot) {                            // one starts, first in the list, and the rest change places
		a := s.Agents[0]
		a.SessionID, a.ID = "new", s.MachineID+"::new"
		a.TranscriptPath, a.Managed, a.Tasks = "", nil, nil
		s.Agents = []model.Agent{a, s.Agents[1], s.Agents[0]}
	})
	add(func(s *model.Snapshot) { s.Warnings = []string{"linger is off"}; s.WebApp = nil })

	type step struct {
		Msg  any             `json:"msg"`
		Dig  string          `json:"dig"`
		Want json.RawMessage `json:"want"`
	}
	meta := &protocol.EntryMeta{Online: true, Via: "direct", LastSeen: 5, ReceivedAt: 6}
	var steps []step
	var prev *State
	for _, s := range snaps {
		st, err := FromSnapshot(s)
		if err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if prev == nil {
			f := Full(s.MachineID, st)
			f.Meta = meta
			steps = append(steps, step{f, st.Digest, want})
		} else {
			d := Delta(s.MachineID, prev, st, nil)
			d.Meta = meta
			if _, err := prev.Apply(d); err != nil {
				t.Fatal(err)
			}
			steps = append(steps, step{d, st.Digest, want})
		}
		prev = st
	}
	got, err := json.MarshalIndent(steps, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *update {
		if err := os.WriteFile(vectorFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	have, err := os.ReadFile(vectorFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.ReplaceAll(have, []byte("\r\n"), []byte("\n")), got) {
		t.Fatal("the stream format changed: run `go test ./internal/snapsync -run Vectors -update`, then the TypeScript tests")
	}
}
