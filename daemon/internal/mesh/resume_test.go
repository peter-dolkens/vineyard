package mesh

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/managed"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
)

// resumeClaude is a stand-in claude that logs its arguments and keeps what it reads on stdin in a
// file per session id, staying up until stdin closes like the real one in stream-json mode.
func resumeClaude(t *testing.T, dir string) string {
	return fakeClaude(t, `echo "$*" >> "`+dir+`/args"
sid=; prev=
for a in "$@"; do
  [ "$prev" = --resume ] && sid=$a
  [ "$prev" = --session-id ] && sid=$a
  prev=$a
done
exec cat >> "`+dir+`/stdin-$sid"
`)
}

func waitFile(t *testing.T, path, want string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), want) {
			return string(b)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never contained %q; has %q", filepath.Base(path), want, b)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// An upgrade restart records the running managed sessions; the next daemon resumes each one, tells
// the one it cut off mid-turn to carry on, asks the blocked question again, and leaves the idle one
// waiting for its next prompt.
func TestManagedSessionsResumeAfterARestart(t *testing.T) {
	n := newTestNode(t, "m1")
	logs, cwd := t.TempDir(), t.TempDir()
	bin := resumeClaude(t, logs)
	mgr := managed.New(nil, nil)
	mgr.ClaudeBin = bin
	n.opts.Managed = mgr
	for _, sid := range []string{"busy", "idle", "asking"} {
		if _, err := mgr.Spawn(managed.SpawnOptions{Cwd: cwd, Resume: sid, AllowBypassPermissions: sid == "busy", Recover: questionFor(sid)}); err != nil {
			t.Fatal(err)
		}
		waitFile(t, filepath.Join(logs, "args"), "--resume "+sid)
	}
	n.mu.Lock()
	n.store["m1"] = model.FleetEntry{Snapshot: model.Snapshot{MachineID: "m1", Agents: []model.Agent{
		{SessionID: "busy", State: model.StateTool}, {SessionID: "idle", State: model.StateIdle}, {SessionID: "asking", State: model.StateQuestion},
	}}}
	n.mu.Unlock()

	n.SaveResume("to install vineyardd v9.9.9")
	if _, err := os.Stat(config.Path(resumeFile)); err != nil {
		t.Fatal(err)
	}
	for _, s := range mgr.Live() { // what the service manager does to the old daemon's children
		_ = mgr.Stop(s.SessionID)
	}
	_ = os.Remove(filepath.Join(logs, "args"))

	next := managed.New(nil, nil)
	next.ClaudeBin = bin
	n.opts.Managed = next
	n.resumeAfterRestart()

	args := waitFile(t, filepath.Join(logs, "args"), "--resume busy")
	for _, sid := range []string{"idle", "asking"} {
		args = waitFile(t, filepath.Join(logs, "args"), "--resume "+sid)
	}
	for _, line := range strings.Split(strings.TrimSpace(args), "\n") {
		if strings.Contains(line, "--resume busy") != strings.Contains(line, "--allow-dangerously-skip-permissions") {
			t.Fatalf("bypass flag not carried as launched: %s", line)
		}
	}
	waitFile(t, filepath.Join(logs, "stdin-busy"), "Vineyard restarted this session to install vineyardd v9.9.9")
	if !next.Has("idle") || !next.Has("asking") || !next.Has("busy") {
		t.Fatal("not all sessions are managed again")
	}
	var asking *model.PendingRequest
	for _, s := range next.All() {
		if s.SessionID == "asking" {
			asking = s.Pending
		}
	}
	if asking == nil || asking.Kind != model.PendingRecovered || asking.ToolUseID != "toolu_ask" {
		t.Fatalf("question not asked again: %+v", asking)
	}
	time.Sleep(300 * time.Millisecond)
	for _, sid := range []string{"idle", "asking"} {
		b, _ := os.ReadFile(filepath.Join(logs, "stdin-"+sid))
		if strings.Contains(string(b), "Vineyard restarted") {
			t.Fatalf("%s was told to carry on: %s", sid, b)
		}
	}
	if _, err := os.Stat(config.Path(resumeFile)); !os.IsNotExist(err) {
		t.Fatalf("record kept after resuming: %v", err)
	}
	for _, s := range next.Live() {
		_ = next.Stop(s.SessionID)
	}
}

func questionFor(sid string) *managed.RecoveredQuestion {
	if sid != "asking" {
		return nil
	}
	return &managed.RecoveredQuestion{ToolUseID: "toolu_ask", Input: json.RawMessage(`{"questions":[{"question":"Which?"}]}`)}
}

// A record nobody acted on soon after it was written (an installer that failed, say) is dropped, not
// used to revive sessions that may have ended since.
func TestStaleResumeRecordIsIgnored(t *testing.T) {
	n := newTestNode(t, "m1")
	logs, cwd := t.TempDir(), t.TempDir()
	mgr := managed.New(nil, nil)
	mgr.ClaudeBin = resumeClaude(t, logs)
	n.opts.Managed = mgr
	rec := resumeRecord{At: time.Now().Add(-time.Hour).UnixMilli(), Reason: "to install vineyardd v9", Sessions: []resumeSession{{LiveSession: managed.LiveSession{SessionID: "old", Cwd: cwd}}}}
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(config.Path(resumeFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	n.resumeAfterRestart()
	if mgr.Has("old") {
		t.Fatal("resumed from a stale record")
	}
	if _, err := os.Stat(config.Path(resumeFile)); !os.IsNotExist(err) {
		t.Fatalf("stale record kept: %v", err)
	}
}

// With nothing running, a restart leaves no record behind.
func TestNoManagedSessionsNoRecord(t *testing.T) {
	n := newTestNode(t, "m1")
	n.opts.Managed = managed.New(nil, nil)
	_ = os.WriteFile(config.Path(resumeFile), []byte("{}"), 0o600)
	n.SaveResume("from the web app")
	if _, err := os.Stat(config.Path(resumeFile)); !os.IsNotExist(err) {
		t.Fatalf("record written with no sessions: %v", err)
	}
}

// The snapshot is not refreshed while nobody watches, so it can show a working session as idle.
// The session manager's own view decides: a session with a prompt in and no result back is
// recorded as cut off mid-turn even when the snapshot says nothing about it.
func TestResumeRecordsMidTurnWithoutASnapshot(t *testing.T) {
	n := newTestNode(t, "m1")
	logs, cwd := t.TempDir(), t.TempDir()
	mgr := managed.New(nil, nil)
	mgr.ClaudeBin = resumeClaude(t, logs)
	n.opts.Managed = mgr
	if _, err := mgr.Spawn(managed.SpawnOptions{Cwd: cwd, Resume: "working", Prompt: "do the thing"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Spawn(managed.SpawnOptions{Cwd: cwd, Resume: "quiet"}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, s := range mgr.Live() {
			_ = mgr.Stop(s.SessionID)
		}
	}()
	n.SaveResume("to install vineyardd v9")
	b, err := os.ReadFile(config.Path(resumeFile))
	if err != nil {
		t.Fatal(err)
	}
	var rec resumeRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, s := range rec.Sessions {
		got[s.SessionID] = s.Interrupted
	}
	if !got["working"] || got["quiet"] || len(got) != 2 {
		t.Fatalf("interrupted = %v, want working only", got)
	}
}
