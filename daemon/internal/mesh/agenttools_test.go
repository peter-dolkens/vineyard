package mesh

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/managed"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

func TestAgentToolsOpKeepsTheLaterChoice(t *testing.T) {
	n := newTestNode(t, "m1")
	set := func(at int64, tools ...string) model.AgentToolsStatus {
		t.Helper()
		args, _ := json.Marshal(protocol.AgentToolsArgs{Tools: tools, At: at})
		raw, err := n.handleLocal(protocol.Request{Op: "agenttools", Args: args})
		if err != nil {
			t.Fatal(err)
		}
		var st model.AgentToolsStatus
		_ = json.Unmarshal(raw, &st)
		return st
	}
	st := set(10, model.AgentToolDrive, "bogus", model.AgentToolMachines, model.AgentToolDrive)
	if strings.Join(st.Tools, ",") != "drive,machines" || st.At != 10 {
		t.Fatalf("status = %+v", st)
	}
	if st := set(5); len(st.Tools) != 2 || st.At != 10 {
		t.Fatalf("an older choice applied: %+v", st)
	}
	if st := set(20); len(st.Tools) != 0 || st.At != 20 {
		t.Fatalf("turning everything off: %+v", st)
	}
}

func TestAgentOriginNeedsDriveAndBoundsHops(t *testing.T) {
	n := newTestNode(t, "m1")
	send := func(hops int) error {
		args, _ := json.Marshal(protocol.SendArgs{SessionID: "nope", Text: "hi", Origin: &protocol.AgentOrigin{Machine: "studio", Session: "s0", Hops: hops}})
		_, err := n.handleLocal(protocol.Request{Op: "send", Args: args})
		return err
	}
	if err := send(1); err == nil || !strings.Contains(err.Error(), "does not let agents drive") {
		t.Fatalf("drive off: got %v", err)
	}
	n.cfg.AgentTools = []string{model.AgentToolDrive}
	limit := 5
	n.cfg.AgentHopLimit = &limit
	if err := send(6); err == nil || !strings.Contains(err.Error(), "hop") {
		t.Fatalf("too many hops: got %v", err)
	}
	// Within bounds it gets as far as delivery (no such session here).
	if err := send(5); err == nil || strings.Contains(err.Error(), "hop") || strings.Contains(err.Error(), "drive") {
		t.Fatalf("allowed send: got %v", err)
	}
	n.cfg.AgentHopLimit = nil // the default: no limit
	if err := send(50); err == nil || strings.Contains(err.Error(), "refused") {
		t.Fatalf("no limit: got %v", err)
	}
	spawn, _ := json.Marshal(map[string]any{"cwd": t.TempDir(), "resume": "x", "origin": protocol.AgentOrigin{Machine: "studio", Hops: 1}})
	if _, err := n.handleLocal(protocol.Request{Op: "spawn", Args: spawn}); err == nil {
		t.Fatal("spawn without managed sessions should fail")
	}
}

func TestWrapAgentMessage(t *testing.T) {
	got := WrapAgentMessage(&protocol.AgentOrigin{Machine: `bad"<name>`, Session: "s1", Hops: 2}, "please run the tests")
	for _, want := range []string{`<vineyard-agent-message from-machine="bad'(name)" from-session="s1" hops="2">`, "please run the tests", "not from your user"} {
		if !strings.Contains(got, want) {
			t.Errorf("wrapped message lacks %q:\n%s", want, got)
		}
	}
}

func TestAgentHopsOp(t *testing.T) {
	n := newTestNode(t, "m1")
	n.noteAgentHops("s1", 2)
	raw, err := n.handleLocal(protocol.Request{Op: "agenthops", Args: json.RawMessage(`{"sessionId":"s1"}`)})
	if err != nil || string(raw) != `{"hops":2}` {
		t.Fatalf("agenthops = %s, %v", raw, err)
	}
}

func TestHasCapRefusesNonNames(t *testing.T) {
	n := newTestNode(t, "m1")
	if _, err := n.handleLocal(protocol.Request{Op: "hascap", Args: json.RawMessage(`{"names":["$(id)"]}`)}); err == nil {
		t.Fatal("a shell expression was accepted as a program name")
	}
	raw, err := n.handleLocal(protocol.Request{Op: "hascap", Args: json.RawMessage(`{"names":["definitely-not-a-program-xyz"]}`)})
	if err != nil || string(raw) != `{"found":{}}` {
		t.Fatalf("hascap = %s, %v", raw, err)
	}
}

func TestAgentHopLimitOp(t *testing.T) {
	n := newTestNode(t, "m1")
	set := func(at int64, limit *int) model.AgentToolsStatus {
		t.Helper()
		args, _ := json.Marshal(protocol.AgentToolsArgs{Tools: []string{model.AgentToolDrive}, At: at, HopLimit: limit})
		raw, err := n.handleLocal(protocol.Request{Op: "agenttools", Args: args})
		if err != nil {
			t.Fatal(err)
		}
		var st model.AgentToolsStatus
		_ = json.Unmarshal(raw, &st)
		return st
	}
	five, zero, huge := 5, 0, 1<<30
	if st := set(10, nil); st.HopLimit != nil {
		t.Fatalf("an older viewer chose a limit: %+v", st)
	}
	if st := set(10, &five); st.HopLimitOrZero() != 5 {
		t.Fatalf("the same choice did not bring its limit: %+v", st)
	}
	if st := set(10, &zero); st.HopLimitOrZero() != 5 {
		t.Fatalf("a choice already held was replaced: %+v", st)
	}
	if st := set(20, nil); st.HopLimitOrZero() != 5 {
		t.Fatalf("an older viewer dropped the limit: %+v", st)
	}
	if st := set(30, &zero); st.HopLimit == nil || *st.HopLimit != 0 {
		t.Fatalf("turning it off: %+v", st)
	}
	if st := set(40, &huge); st.HopLimitOrZero() != maxHopLimit {
		t.Fatalf("limit not capped: %+v", st)
	}
}

func TestRunawayRateIsPaused(t *testing.T) {
	n := newTestNode(t, "m1")
	now := time.Unix(1000, 0)
	a := &protocol.AgentOrigin{Machine: "studio", Session: "a", Hops: 1}
	for i := range agentBurst {
		if err := n.checkAgentRate(a, "s1", now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("message %d: %v", i+1, err)
		}
	}
	now = now.Add(agentBurst * time.Second)
	if err := n.checkAgentRate(a, "s1", now); err == nil || !strings.Contains(err.Error(), "runaway") {
		t.Fatalf("burst: got %v", err)
	}
	if err := n.checkAgentRate(a, "s2", now); err != nil {
		t.Fatalf("another pair was paused too: %v", err)
	}
	if err := n.checkAgentRate(a, "s1", now.Add(agentPause-time.Second)); err == nil {
		t.Fatal("the pause ended early")
	}
	if err := n.checkAgentRate(a, "s1", now.Add(agentPause)); err != nil {
		t.Fatalf("after the pause: %v", err)
	}
	// A long exchange at a working pace is never stopped.
	for i := range 500 {
		if err := n.checkAgentRate(a, "s3", now.Add(time.Duration(i)*3*time.Second)); err != nil {
			t.Fatalf("steady message %d: %v", i, err)
		}
	}
	// With a hop limit set, that does the job.
	limit := 5
	n.cfg.AgentHopLimit = &limit
	for range agentBurst + 5 {
		if err := n.checkAgentRate(a, "s4", now); err != nil {
			t.Fatalf("hop limit on: %v", err)
		}
	}
}

func TestPersonsPromptEndsTheChain(t *testing.T) {
	n := newTestNode(t, "m1")
	n.notePrompt("s1", "wrapped", &protocol.AgentOrigin{Machine: "studio", Hops: 4})
	n.notePrompt("s1", protocol.AgentReplyTag+` machine="studio" session="a" status="done">`, nil)
	if got := n.agentHopsOf("s1"); got != 4 {
		t.Fatalf("a delivered reply changed the hops to %d", got)
	}
	n.notePrompt("s1", "carry on", nil)
	if got := n.agentHopsOf("s1"); got != 0 {
		t.Fatalf("hops after a person's prompt = %d", got)
	}
}

// Through the ops themselves: a person's prompt or answer ends the chain an agent's message began.
func TestPeopleClearTheHopsOfARunningSession(t *testing.T) {
	n := newTestNode(t, "m1")
	n.cfg.AgentTools = []string{model.AgentToolDrive}
	logs := t.TempDir()
	mgr := managed.New(nil, nil)
	mgr.ClaudeBin = resumeClaude(t, logs)
	n.opts.Managed = mgr
	if _, err := mgr.Spawn(managed.SpawnOptions{Cwd: t.TempDir(), Resume: "asking", Recover: questionFor("asking")}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Stop("asking") })
	do := func(op string, args any) {
		t.Helper()
		b, _ := json.Marshal(args)
		if _, err := n.handleLocal(protocol.Request{Op: op, Args: b}); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
	}
	hops := func(want int, after string) {
		t.Helper()
		if got := n.agentHopsOf("asking"); got != want {
			t.Fatalf("hops after %s = %d, want %d", after, got, want)
		}
	}
	fromAgent := protocol.SendArgs{SessionID: "asking", Text: "hi", Origin: &protocol.AgentOrigin{Machine: "studio", Session: "a", Hops: 4}}
	n.noteAgentHops("asking", 4) // not sent: a message would dismiss the question
	pending := mgr.All()[0].Pending
	if pending == nil {
		t.Fatal("no question pending")
	}
	do("respond", protocol.RespondArgs{SessionID: "asking", RequestID: pending.RequestID, Response: json.RawMessage(`{"behavior":"deny","message":"no"}`)})
	hops(0, "a person's answer")
	do("send", fromAgent)
	hops(4, "an agent's message")
	do("send", protocol.SendArgs{SessionID: "asking", Text: "carry on"})
	hops(0, "a person's prompt")
}
