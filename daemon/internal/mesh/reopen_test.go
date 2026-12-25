package mesh

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/claude"
	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/managed"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

func writeTranscript(t *testing.T, claudeDir, cwd, sid, mode string) {
	t.Helper()
	dir := filepath.Join(claudeDir, "projects", claude.EncodeProjectDir(cwd))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"type":"user","cwd":"` + cwd + `","message":{"role":"user","content":"prompt of ` + sid + `"},"permissionMode":"` + mode + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, sid+".jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func offerIDs(o *model.ReopenOffer) string {
	if o == nil {
		return ""
	}
	var ids []string
	for _, s := range o.Sessions {
		ids = append(ids, s.SessionID)
	}
	return strings.Join(ids, " ")
}

// A daemon that dies without a planned restart leaves its open sessions listed. The next one resumes
// none of them by itself, offers them, and on the user's answer resumes the chosen ones in the mode
// they were in, telling the one cut off mid-turn to carry on.
func TestSessionsAreOfferedAfterTheDaemonDies(t *testing.T) {
	old := openSettle
	openSettle = 200 * time.Millisecond
	defer func() { openSettle = old }()
	n := newTestNode(t, "m1")
	n.opts.ClaudeDir = t.TempDir()
	logs, cwd := t.TempDir(), t.TempDir()
	bin := resumeClaude(t, logs)
	mgr := managed.New(nil, n.Kick)
	mgr.ClaudeBin = bin
	n.opts.Managed = mgr
	ctx, die := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { n.runSessions(ctx); close(stopped) }()

	for _, sid := range []string{"busy", "idle", "unwanted", "ended", "blank"} {
		if sid != "blank" {
			writeTranscript(t, n.opts.ClaudeDir, cwd, sid, "auto")
		}
		o := managed.SpawnOptions{Cwd: cwd, Resume: sid}
		if sid == "busy" {
			o.Prompt = "do the thing"
		}
		if _, err := mgr.Spawn(o); err != nil {
			t.Fatal(err)
		}
	}
	waitFile(t, config.Path(openFile), `"unwanted"`)
	_ = mgr.Stop("ended") // the user ended this one: not to be offered
	waitFor(t, "the ended session to leave the list", func() bool {
		b, _ := os.ReadFile(config.Path(openFile))
		return !strings.Contains(string(b), `"ended"`) && strings.Contains(string(b), `"busy"`)
	})
	// The machine shuts down: the sessions go first, the daemon a moment later.
	for _, s := range mgr.Live() {
		_ = mgr.Stop(s.SessionID)
	}
	die()
	<-stopped
	_ = os.Remove(filepath.Join(logs, "args"))
	_ = os.Remove(filepath.Join(logs, "stdin-busy"))

	next := managed.New(nil, n.Kick)
	next.ClaudeBin = bin
	n.opts.Managed = next
	b, _ := os.ReadFile(config.Path(openFile))
	n.offerReopen(b)
	offer := n.reopenOffer(nil)
	if got := offerIDs(offer); got != "busy idle unwanted" {
		t.Fatalf("offered %q", got)
	}
	if s := offer.Sessions; !s[0].Interrupted || s[1].Interrupted || s[1].Title != "prompt of idle" {
		t.Fatalf("offer = %+v", s)
	}
	if len(next.Live()) != 0 {
		t.Fatal("sessions were resumed without asking")
	}

	raw, err := n.handleReopen(reopenArgs{SessionIDs: []string{"busy", "idle", "not-offered"}})
	if err != nil {
		t.Fatal(err)
	}
	var res reopenResult
	if json.Unmarshal(raw, &res) != nil || strings.Join(res.Resumed, " ") != "busy idle" || len(res.Failed) != 0 {
		t.Fatalf("result = %s", raw)
	}
	waitFile(t, filepath.Join(logs, "stdin-busy"), "Vineyard's daemon stopped while you were working")
	waitFile(t, filepath.Join(logs, "args"), "--resume busy")
	args := waitFile(t, filepath.Join(logs, "args"), "--resume idle")
	if strings.Count(args, "--permission-mode auto") != 2 {
		t.Fatalf("mode not restored: %s", args)
	}
	if got := n.reopenOffer(nil); got != nil {
		t.Fatalf("offer still stands after the answer: %+v", got)
	}
	for _, s := range next.Live() {
		_ = next.Stop(s.SessionID)
	}
}

// An unanswered offer outlives further restarts, and a session running again drops out of it.
func TestReopenOfferLastsUntilAnswered(t *testing.T) {
	n := newTestNode(t, "m1")
	n.opts.ClaudeDir = t.TempDir()
	n.opts.Managed = managed.New(nil, nil)
	for _, sid := range []string{"a", "b", "stale"} {
		writeTranscript(t, n.opts.ClaudeDir, "/w", sid, "auto")
	}
	at := func(sid string, closed time.Time) openSession {
		return openSession{resumeSession: resumeSession{LiveSession: managed.LiveSession{SessionID: sid, Cwd: "/w"}}, ClosedAt: closed.UnixMilli()}
	}
	b, _ := json.Marshal(openRecord{Offered: []openSession{at("a", time.Now().Add(-time.Hour)), at("b", time.Now()), at("stale", time.Now().Add(-30*24*time.Hour))}})
	n.offerReopen(b)
	n.saveOpen()
	b, _ = os.ReadFile(config.Path(openFile))
	n.offered = nil
	n.offerReopen(b)
	if got := offerIDs(n.reopenOffer(nil)); got != "a b" {
		t.Fatalf("after another restart: %q", got)
	}
	if got := offerIDs(n.reopenOffer([]model.Agent{{SessionID: "a", Alive: true}, {SessionID: "b"}})); got != "b" {
		t.Fatalf("with a running again: %q", got)
	}
}

func TestChoicesAreSharedAndFallBackToTheMachine(t *testing.T) {
	n := newTestNode(t, "m1")
	n.opts.ClaudeDir = t.TempDir()
	settings := func(s string) {
		if err := os.WriteFile(filepath.Join(n.opts.ClaudeDir, "settings.json"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	settings(`{"effortLevel":"high"}`)
	str := func(s string) *string { return &s }
	spawn := func(o managed.SpawnOptions, setting string) string {
		n.choices = choiceStore{} // as after a restart: from the file
		n.choices.apply(&o, setting, claude.SettingsDefaults(n.opts.ClaudeDir, o.Cwd), claude.SettingsDefaults(n.opts.ClaudeDir, ""))
		return o.Model + "/" + o.Effort + "/" + o.PermissionMode
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	check("nothing chosen: the setting", spawn(managed.SpawnOptions{Cwd: "/a"}, "auto"), "//auto")
	n.rememberChoice("/a", nil, str("medium"), str("auto"))
	n.rememberChoice("/a", nil, nil, str("plan"))              // one task's mode
	n.rememberChoice("/a", nil, nil, str("bypassPermissions")) // one session's
	check("same workspace", spawn(managed.SpawnOptions{Cwd: "/a/"}, ""), "/medium/auto")
	check("new workspace: the machine's last", spawn(managed.SpawnOptions{Cwd: "/b"}, "default"), "/medium/auto")
	check("what an older viewer remembered for it", spawn(managed.SpawnOptions{Cwd: "/b", PermissionMode: "acceptEdits"}, ""), "/medium/acceptEdits")
	n.rememberChoice("/c", nil, str(""), str("default"))
	check("choosing the default is a choice", spawn(managed.SpawnOptions{Cwd: "/c"}, "auto"), "//default")
	check("the other workspace keeps its own", spawn(managed.SpawnOptions{Cwd: "/a"}, ""), "/medium/auto")
	settings(`{"effortLevel":"low","permissions":{"defaultMode":"acceptEdits"}}`)
	check("changed settings win over old choices", spawn(managed.SpawnOptions{Cwd: "/a"}, "auto"), "//")
}

// Resuming through the spawn request puts the session back in its own mode; a named mode still wins.
func TestSpawnResumeRestoresTheMode(t *testing.T) {
	n := newTestNode(t, "m1")
	n.opts.ClaudeDir = t.TempDir()
	logs, cwd := t.TempDir(), t.TempDir()
	mgr := managed.New(nil, nil)
	mgr.ClaudeBin = resumeClaude(t, logs)
	n.opts.Managed = mgr
	writeTranscript(t, n.opts.ClaudeDir, cwd, "s1", "auto")
	writeTranscript(t, n.opts.ClaudeDir, cwd, "s2", "auto")
	for sid, extra := range map[string]string{"s1": "", "s2": `,"permissionMode":"plan"`} {
		args := `{"cwd":"` + cwd + `","resume":"` + sid + `"` + extra + `}`
		if _, err := n.handleLocal(protocol.Request{Op: "spawn", Args: json.RawMessage(args)}); err != nil {
			t.Fatal(err)
		}
	}
	args := waitFile(t, filepath.Join(logs, "args"), "--resume s1") + waitFile(t, filepath.Join(logs, "args"), "--resume s2")
	for _, line := range strings.Split(args, "\n") {
		if strings.Contains(line, "--resume s1") && !strings.Contains(line, "--permission-mode auto") || strings.Contains(line, "--resume s2") && !strings.Contains(line, "--permission-mode plan") {
			t.Errorf("wrong mode: %s", line)
		}
	}
	for _, s := range mgr.Live() {
		_ = mgr.Stop(s.SessionID)
	}
}
