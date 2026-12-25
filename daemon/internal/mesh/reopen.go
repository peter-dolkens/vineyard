package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/claude"
	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/managed"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
)

// Managed sessions end with the daemon. A planned restart resumes them by itself (resume.go); after
// anything else - a crash, a reboot, the service being stopped - the next daemon offers them to the
// user instead. For that the daemon keeps the list of its open sessions in open.json, up to date as
// they come and go, and offers whatever it finds there when it starts. The offer travels in the
// snapshot, so every viewer shows it, and lasts until someone answers it.

const openFile = "open.json"

// openSettle is how long a change to the open sessions waits before it is written. When the machine
// shuts down the sessions may die moments before the daemon does; that must not empty the list.
var openSettle = 2 * time.Second

// offerMaxAge is how long an unanswered offer lasts.
const offerMaxAge = 7 * 24 * time.Hour

type openSession struct {
	resumeSession
	// ClosedAt is when it was found ended with the daemon; 0 while it is open.
	ClosedAt int64  `json:"closedAt,omitempty"`
	Title    string `json:"title,omitempty"`
}

type openRecord struct {
	Open    []openSession `json:"open"`
	Offered []openSession `json:"offered,omitempty"`
}

// recordable lists the running managed sessions as a later resume needs them.
func (n *Node) recordable() []resumeSession {
	states := map[string]model.AgentState{}
	n.mu.Lock()
	if e, ok := n.store[n.cfg.MachineID]; ok {
		for _, a := range e.Snapshot.Agents {
			states[a.SessionID] = a.State
		}
	}
	n.mu.Unlock()
	var out []resumeSession
	for _, s := range n.opts.Managed.Live() {
		out = append(out, resumeSession{LiveSession: s, Interrupted: s.Question == nil && (s.MidTurn || interruptedStates[states[s.SessionID]])})
	}
	return out
}

// runSessions brings back or offers what the previous daemon had open, then keeps the list current.
func (n *Node) runSessions(ctx context.Context) {
	if n.opts.Managed == nil {
		return
	}
	b, _ := os.ReadFile(config.Path(openFile)) // before anything below can write it
	n.resumeAfterRestart()
	n.offerReopen(b)
	for {
		n.saveOpen()
		select {
		case <-ctx.Done():
			return
		case <-n.openWake:
		}
		select {
		case <-ctx.Done():
			return // stopping: the sessions end with us, and the list must still name them
		case <-time.After(openSettle):
		}
	}
}

func (n *Node) noteOpenChanged() {
	select {
	case n.openWake <- struct{}{}:
	default:
	}
}

func (n *Node) saveOpen() {
	var rec openRecord
	for _, s := range n.recordable() {
		rec.Open = append(rec.Open, openSession{resumeSession: s})
	}
	slices.SortFunc(rec.Open, func(a, b openSession) int { return bytes.Compare([]byte(a.SessionID), []byte(b.SessionID)) })
	n.mu.Lock()
	rec.Offered = slices.Clone(n.offered)
	n.mu.Unlock()
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil || bytes.Equal(b, n.openSaved) {
		return
	}
	if err := writeFileAtomic(config.Path(openFile), b); err != nil {
		n.logf("cannot record the open sessions: %v", err)
		return
	}
	n.openSaved = b
}

// offerReopen turns the previous daemon's open.json into this one's offer.
func (n *Node) offerReopen(b []byte) {
	var rec openRecord
	if len(b) == 0 || json.Unmarshal(b, &rec) != nil {
		return
	}
	now := time.Now()
	var offer []openSession
	seen := map[string]bool{}
	for _, s := range append(rec.Open, rec.Offered...) {
		if s.SessionID == "" || seen[s.SessionID] || n.opts.Managed.Has(s.SessionID) {
			continue
		}
		seen[s.SessionID] = true
		if s.ClosedAt == 0 {
			s.ClosedAt = now.UnixMilli()
		}
		if now.Sub(time.UnixMilli(s.ClosedAt)) > offerMaxAge {
			continue
		}
		sum, ok := claude.Summary(n.opts.ClaudeDir, s.Cwd, s.SessionID)
		if !ok {
			continue // never got as far as a transcript, or it is gone: nothing to resume
		}
		if s.Title = sum.Title; s.Title == "" {
			s.Title = sum.FirstPrompt
		}
		s.PID = 0 // of a process that ended with the old daemon; the number may be someone else's now
		offer = append(offer, s)
	}
	n.mu.Lock()
	n.offered = offer
	n.mu.Unlock()
	if len(offer) > 0 {
		n.logf("%d sessions were open when the daemon last stopped; offering to reopen them", len(offer))
		n.kickCollector()
	}
}

// reopenOffer is the offer as the snapshot shows it, less any session that is running again.
func (n *Node) reopenOffer(agents []model.Agent) *model.ReopenOffer {
	running := map[string]bool{}
	for _, a := range agents {
		if a.Alive {
			running[a.SessionID] = true
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	before := len(n.offered)
	n.offered = slices.DeleteFunc(n.offered, func(s openSession) bool { return running[s.SessionID] })
	if len(n.offered) != before {
		n.noteOpenChanged()
	}
	if len(n.offered) == 0 {
		return nil
	}
	o := &model.ReopenOffer{}
	for _, s := range n.offered {
		o.At = max(o.At, s.ClosedAt)
		o.Sessions = append(o.Sessions, model.ReopenSession{SessionID: s.SessionID, Cwd: s.Cwd, Title: s.Title, Interrupted: s.Interrupted})
	}
	return o
}

type reopenArgs struct {
	// SessionIDs are the offered sessions to resume. The rest of the offer is dropped: the user has
	// answered it, and past sessions can still be resumed from the history.
	SessionIDs []string `json:"sessionIds"`
}

type reopenResult struct {
	Resumed []string          `json:"resumed"`
	Failed  map[string]string `json:"failed,omitempty"`
}

func (n *Node) handleReopen(a reopenArgs) (json.RawMessage, error) {
	if n.opts.Managed == nil {
		return nil, errors.New("managed sessions are disabled on this daemon")
	}
	n.mu.Lock()
	offered := n.offered
	n.offered = nil
	n.mu.Unlock()
	res := reopenResult{Resumed: []string{}, Failed: map[string]string{}}
	var retry []openSession
	for _, s := range offered {
		if !slices.Contains(a.SessionIDs, s.SessionID) || n.opts.Managed.Has(s.SessionID) {
			continue
		}
		if s.PermissionMode == "bypassPermissions" {
			s.PermissionMode = "" // confirmed per session, each time
		}
		prompt := ""
		if s.Interrupted {
			prompt = reopenPrompt
		}
		if err := n.resumeOne(s.resumeSession, prompt); err != nil {
			n.logf("reopen: session %s: %v", s.SessionID, err)
			res.Failed[s.SessionID] = err.Error()
			retry = append(retry, s)
			continue
		}
		res.Resumed = append(res.Resumed, s.SessionID)
	}
	n.mu.Lock()
	n.offered = append(n.offered, retry...)
	n.mu.Unlock()
	n.logf("reopen: resumed %d of %d offered sessions", len(res.Resumed), len(offered))
	n.noteOpenChanged()
	n.kickCollector()
	return json.Marshal(res)
}

// resumeOne resumes one recorded session as a managed child, sending it prompt if there is one.
func (n *Node) resumeOne(s resumeSession, prompt string) error {
	o := managed.SpawnOptions{Cwd: s.Cwd, Resume: s.SessionID, AllowBypassPermissions: s.AllowBypassPermissions,
		PermissionMode: s.PermissionMode, AllowedTools: s.AllowedTools, Recover: s.Question, Prompt: prompt}
	n.restoreMode(&o)
	_, err := n.opts.Managed.Spawn(o)
	return err
}

const reopenPrompt = "Vineyard's daemon stopped while you were working, which ended this session and cut your last step short. The user has reopened it. " +
	"Commands, subagents and background tasks that were running then have stopped. " +
	"Check where things stand and carry on from where you left off."
