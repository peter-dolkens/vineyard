package mesh

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

func TestLongExchangeIsReportedUntilAPersonJoins(t *testing.T) {
	n := newTestNode(t, "m1")
	now := time.Now()
	live := []model.Agent{{SessionID: "b", Alive: true}}
	talk := func(count int) {
		for i := range count {
			if i%2 == 0 {
				n.noteExchange("a", "b", now)
			} else {
				n.noteExchange("b", "a", now)
			}
		}
	}
	want := func(messages int, what string) {
		t.Helper()
		r := n.exchangesReport(live, now)
		got := 0
		if len(r) > 0 {
			got = r[0].Messages
		}
		if got != messages {
			t.Fatalf("%s: reported %d, want %d (%+v)", what, got, messages, r)
		}
	}
	talk(29)
	want(0, "a short exchange")
	talk(1)
	want(30, "both directions count as one")
	talk(29)
	want(30, "between doublings nothing changes")
	talk(1)
	want(60, "doubled")
	if r := n.exchangesReport(nil, now); len(r) != 0 {
		t.Fatalf("reported with neither session running: %+v", r)
	}
	n.notePrompt("a", protocol.AgentReplyTag+` machine="x">`, nil)
	want(60, "a delivered reply is no person")
	n.notePrompt("a", "how is it going?", nil)
	want(0, "a person wrote to one of them")
	talk(30)
	now = now.Add(exchangeQuiet + time.Minute)
	n.noteExchange("a", "b", now)
	want(0, "a day's silence")
}

func TestStopMuteAndAllowAPair(t *testing.T) {
	n := newTestNode(t, "m1")
	n.cfg.AgentTools = []string{model.AgentToolDrive, model.AgentToolFiles}
	now := time.Now()
	answer := func(action string) {
		t.Helper()
		b, _ := json.Marshal(protocol.AgentPairArgs{A: "s2", B: "s1", Action: action})
		if _, err := n.handleLocal(protocol.Request{Op: "agentpair", Args: b}); err != nil {
			t.Fatal(err)
		}
	}
	send := func(from, to string) error {
		_, err := n.acceptAgentOrigin(&protocol.AgentOrigin{Machine: "studio", Session: from, Hops: 1}, to, "hi")
		return err
	}
	state := func() string {
		if r := n.exchangesReport([]model.Agent{{SessionID: "s1", Alive: true}}, now); len(r) == 1 {
			return r[0].State
		}
		return "none"
	}
	answer("stop")
	for _, p := range [][2]string{{"s1", "s2"}, {"s2", "s1"}} {
		if err := send(p[0], p[1]); err == nil || !strings.Contains(err.Error(), "stopped") {
			t.Fatalf("%v while stopped: %v", p, err)
		}
	}
	if err := send("s3", "s1"); err != nil {
		t.Fatalf("another pair was stopped too: %v", err)
	}
	o := &protocol.AgentOrigin{Machine: "studio", Session: "s2", Hops: 1}
	n.cfg.AgentPairs = append(n.cfg.AgentPairs, config.AgentPair{A: testSession, B: "s2", State: model.ExchangeStopped})
	if _, err := sendFile(t, n, "transfer-0009", "a.txt", []byte("hi"), 10, o); err == nil {
		t.Fatal("a file got past the stop")
	}
	n.cfg.AgentPairs = n.cfg.AgentPairs[:1]
	if state() != model.ExchangeStopped {
		t.Fatalf("state = %s", state())
	}
	saved, err := config.Load()
	if err != nil || len(saved.AgentPairs) != 1 || saved.AgentPairs[0].A != "s1" {
		t.Fatalf("not kept for the next daemon: %+v, %v", saved, err)
	}
	answer("mute")
	if err := send("s1", "s2"); err != nil || state() != model.ExchangeMuted {
		t.Fatalf("muted: %v, %s", err, state())
	}
	now = now.Add(exchangeMute + time.Hour)
	if state() != "none" {
		t.Fatalf("still muted after 30 days: %s", state())
	}
	now = time.Now()
	answer("allow")
	for range agentBurst + 1 {
		_ = send("s1", "s2")
	}
	if state() != model.ExchangePaused {
		t.Fatalf("a runaway is not shown: %s", state())
	}
	answer("allow")
	if err := send("s1", "s2"); err != nil || state() != "none" {
		t.Fatalf("allowed again: %v, %s", err, state())
	}
	if _, err := n.handleLocal(protocol.Request{Op: "agentpair", Args: json.RawMessage(`{"a":"s1","b":"s2","action":"explode"}`)}); err == nil {
		t.Fatal("an unknown action was accepted")
	}
}
