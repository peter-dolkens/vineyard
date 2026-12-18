package mesh

import (
	"encoding/json"
	"os"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/claude"
	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/managed"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
)

// Managed sessions are children of the daemon, so restarting it (to install an upgrade, or from the
// web app's Restart) ends them. Just before such a restart the daemon writes the ones running to
// resume.json; the daemon that starts next resumes each one as a managed child again, the way a
// takeover does. Only these deliberate restarts write the file: after a crash, a reboot or a
// `launchctl bootout`, sessions stay ended as before.

const resumeFile = "resume.json"

// resumeMaxAge is how old a resume.json may be and still be acted on. A restart takes seconds; a
// file left behind by an installer that failed is stale long before anyone starts the daemon again.
const resumeMaxAge = 10 * time.Minute

// resumeOldExit is how long the new daemon waits for a session's old process to be gone before
// resuming it (two writers on one transcript interleave). launchd and systemd end them with the
// daemon; on Windows they end when their stdin closes.
const resumeOldExit = 8 * time.Second

type resumeRecord struct {
	At       int64           `json:"at"`
	Reason   string          `json:"reason"`
	Sessions []resumeSession `json:"sessions"`
}

type resumeSession struct {
	managed.LiveSession
	// Interrupted: the session was mid-turn (working, or waiting on a permission prompt). After the
	// resume it is told so and carries on; an idle session just waits for its next prompt.
	Interrupted bool `json:"interrupted,omitempty"`
}

// interruptedStates are the agent states in which a restart cuts a turn short. They come from this
// machine's last snapshot, which is not refreshed while nobody watches, so the session manager's own
// view (LiveSession.MidTurn: a prompt or output without its result yet) decides first; a session
// recorded idle in both was idle.
var interruptedStates = map[model.AgentState]bool{
	model.StateWorking: true, model.StateThinking: true, model.StateTool: true, model.StatePermission: true,
}

// SaveResume records the running managed sessions so the next daemon resumes them. reason says why
// the daemon is restarting ("to install vineyardd v1.2.3"); it is part of what an interrupted
// session is told.
func (n *Node) SaveResume(reason string) {
	if n.opts.Managed == nil {
		return
	}
	live := n.opts.Managed.Live()
	path := config.Path(resumeFile)
	if len(live) == 0 {
		_ = os.Remove(path)
		return
	}
	states := map[string]model.AgentState{}
	n.mu.Lock()
	if e, ok := n.store[n.cfg.MachineID]; ok {
		for _, a := range e.Snapshot.Agents {
			states[a.SessionID] = a.State
		}
	}
	n.mu.Unlock()
	rec := resumeRecord{At: time.Now().UnixMilli(), Reason: reason}
	for _, s := range live {
		rec.Sessions = append(rec.Sessions, resumeSession{LiveSession: s, Interrupted: s.Question == nil && (s.MidTurn || interruptedStates[states[s.SessionID]])})
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err == nil {
		err = os.WriteFile(path, b, 0o600)
	}
	if err != nil {
		n.logf("resume: cannot record sessions to resume: %v", err)
		return
	}
	n.logf("resume: recorded %d managed sessions to resume after restarting %s", len(rec.Sessions), reason)
}

// DropResume forgets a record SaveResume wrote, for a restart that did not happen.
func (n *Node) DropResume() { _ = os.Remove(config.Path(resumeFile)) }

// resumeAfterRestart resumes the sessions the previous daemon recorded, once, and removes the record.
func (n *Node) resumeAfterRestart() {
	if n.opts.Managed == nil {
		return
	}
	path := config.Path(resumeFile)
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	_ = os.Remove(path) // whatever happens next, never twice
	var rec resumeRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		n.logf("resume: ignoring unreadable %s: %v", resumeFile, err)
		return
	}
	if age := time.Since(time.UnixMilli(rec.At)); age > resumeMaxAge || age < -time.Minute {
		n.logf("resume: ignoring %d sessions recorded %s ago", len(rec.Sessions), age.Round(time.Second))
		return
	}
	for _, s := range rec.Sessions {
		n.resumeOne(rec.Reason, s)
	}
	n.kickCollector()
}

func (n *Node) resumeOne(reason string, s resumeSession) {
	if s.SessionID == "" || s.Cwd == "" || n.opts.Managed.Has(s.SessionID) {
		return
	}
	if s.PID > 0 && !claude.WaitExit(s.PID, resumeOldExit) {
		n.logf("resume: session %s still runs (pid %d); leaving it alone", s.SessionID, s.PID)
		return
	}
	o := managed.SpawnOptions{Cwd: s.Cwd, Resume: s.SessionID, AllowBypassPermissions: s.AllowBypassPermissions,
		PermissionMode: s.PermissionMode, AllowedTools: s.AllowedTools, Recover: s.Question}
	if s.Interrupted {
		o.Prompt = interruptedPrompt(reason)
	}
	if _, err := n.opts.Managed.Spawn(o); err != nil {
		n.logf("resume: session %s: %v", s.SessionID, err)
		return
	}
	n.logf("resume: resumed session %s after restarting %s (interrupted: %v, question carried: %v)", s.SessionID, reason, s.Interrupted, s.Question != nil)
}

func interruptedPrompt(reason string) string {
	return "Vineyard restarted this session " + reason + " while you were working, which cut your last step short. " +
		"Commands, subagents and background tasks that were running then have stopped. " +
		"Check where things stand and carry on from where you left off."
}
