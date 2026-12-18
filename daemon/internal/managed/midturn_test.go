package managed

import (
	"strings"
	"testing"
)

// A turn is under way from its first output (or our prompt) until its result, including a turn the
// session starts by itself.
func TestMidTurnFollowsTheOutputStream(t *testing.T) {
	m := New(nil, nil)
	p := &proc{done: make(chan struct{}), ctl: map[string]chan ctlReply{}}
	p.info.SessionID = "s1"
	m.procs["s1"] = p
	midTurn := func() bool { return m.Live()[0].MidTurn }

	m.readStdout(p, strings.NewReader(`{"type":"system","subtype":"init","session_id":"s1"}`+"\n"))
	if midTurn() {
		t.Fatal("mid-turn after init alone")
	}
	m.readStdout(p, strings.NewReader(`{"type":"assistant","message":{"content":[]}}`+"\n"))
	if !midTurn() {
		t.Fatal("not mid-turn once the session is producing output")
	}
	m.readStdout(p, strings.NewReader(`{"type":"result","subtype":"success","total_cost_usd":0}`+"\n"))
	if midTurn() {
		t.Fatal("still mid-turn after the result")
	}
}
