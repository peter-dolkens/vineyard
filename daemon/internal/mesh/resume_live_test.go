package mesh

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/managed"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
)

// Against the real Claude Code (VINEYARD_CLAUDE_LIVE=1; spends a few Haiku tokens): a session cut
// off by a restart in the middle of a Bash command, and one blocked on AskUserQuestion, are resumed
// by the next daemon. The first carries on to the end of its task; the second gets its question asked
// again and acts on the answer.
func TestLiveResumeAfterRestart(t *testing.T) {
	if os.Getenv("VINEYARD_CLAUDE_LIVE") == "" {
		t.Skip("set VINEYARD_CLAUDE_LIVE=1 to drive a real Claude Code")
	}
	if _, err := managed.FindClaude(""); err != nil {
		t.Skip("claude not installed")
	}
	n := newTestNode(t, "m1")
	mgr := managed.New(nil, nil)
	n.opts.Managed = mgr
	busyDir, askDir := t.TempDir(), t.TempDir()
	const haiku = "claude-haiku-4-5-20251001"

	busy, err := mgr.Spawn(managed.SpawnOptions{Cwd: busyDir, Model: haiku, PermissionMode: "acceptEdits", AllowedTools: []string{"Bash"},
		Prompt: "Do these two steps in order, each with one Bash call. Step 1: run exactly `sleep 25 && echo one > one.txt`. " +
			"Step 2: run exactly `echo two > two.txt`. Then reply DONE."})
	if err != nil {
		t.Fatal(err)
	}
	ask, err := mgr.Spawn(managed.SpawnOptions{Cwd: askDir, Model: haiku, AllowedTools: []string{"Bash"},
		Prompt: "Use the AskUserQuestion tool to ask me \"Which colour?\" with the options Red and Blue. " +
			"Then run exactly `echo <answer> > colour.txt` with Bash, with my answer in place of <answer>. Then reply DONE."})
	if err != nil {
		t.Fatal(err)
	}

	// Wait for the sleep to be running and the question to be asked.
	waitLive(t, 2*time.Minute, "the busy session to be inside its sleep", func() bool {
		return exec.Command("pgrep", "-f", "sleep 25").Run() == nil
	})
	waitLive(t, 2*time.Minute, "the question", func() bool {
		for _, s := range mgr.Live() {
			if s.SessionID == ask && s.Question != nil {
				return true
			}
		}
		return false
	})
	n.mu.Lock()
	n.store["m1"] = model.FleetEntry{Snapshot: model.Snapshot{MachineID: "m1", Agents: []model.Agent{
		{SessionID: busy, State: model.StateTool}, {SessionID: ask, State: model.StateQuestion},
	}}}
	n.mu.Unlock()
	n.SaveResume("to install vineyardd v9.9.9")

	// What launchd does to the old daemon's children: kill them, commands included.
	for _, s := range mgr.Live() {
		_ = syscall.Kill(s.PID, syscall.SIGKILL)
	}
	_ = exec.Command("pkill", "-f", "sleep 25").Run()
	time.Sleep(time.Second)
	if _, err := os.Stat(filepath.Join(busyDir, "one.txt")); err == nil {
		t.Fatal("step 1 finished before the restart; the test did not interrupt it")
	}

	next := managed.New(nil, nil)
	n.opts.Managed = next
	n.resumeAfterRestart()
	if !next.Has(busy) || !next.Has(ask) {
		t.Fatal("sessions not resumed")
	}
	defer func() {
		for _, s := range next.Live() {
			_ = next.Stop(s.SessionID)
		}
	}()

	// The asked session: its question is back, and the answer reaches the model.
	var q *model.PendingRequest
	waitLive(t, 30*time.Second, "the recovered question", func() bool {
		for _, s := range next.All() {
			if s.SessionID == ask && s.Pending != nil {
				q = s.Pending
				return true
			}
		}
		return false
	})
	var in struct {
		Questions []struct {
			Question string `json:"question"`
		} `json:"questions"`
	}
	_ = json.Unmarshal(q.Input, &in)
	if q.Kind != model.PendingRecovered || len(in.Questions) == 0 {
		t.Fatalf("pending after resume: %+v", q)
	}
	answer, _ := json.Marshal(map[string]any{"behavior": "allow", "updatedInput": map[string]any{"answers": map[string]string{in.Questions[0].Question: "Blue"}}})
	if err := next.Respond(ask, q.RequestID, answer); err != nil {
		t.Fatal(err)
	}

	waitLive(t, 3*time.Minute, "the busy session to finish its task", func() bool {
		_, err := os.Stat(filepath.Join(busyDir, "two.txt"))
		return err == nil
	})
	waitLive(t, 2*time.Minute, "the answer to be acted on", func() bool {
		b, _ := os.ReadFile(filepath.Join(askDir, "colour.txt"))
		return strings.Contains(strings.ToLower(string(b)), "blue")
	})
	for _, s := range next.All() {
		t.Logf("%s after resume: model=%q mode=%q turns=%d", s.SessionID, s.Model, s.PermissionMode, s.Turns)
		if s.SessionID == busy && s.PermissionMode != "acceptEdits" {
			t.Errorf("busy session's mode after resume = %q, want acceptEdits", s.PermissionMode)
		}
	}
}

func waitLive(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
