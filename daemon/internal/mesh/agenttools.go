package mesh

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/caps"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/retention"
)

// maxHopLimit is the highest hop limit a setting may ask for.
const maxHopLimit = 1000

// knownAgentTools are the values the agenttools op accepts; anything else is dropped.
var knownAgentTools = []string{model.AgentToolMachines, model.AgentToolWorkspaces, model.AgentToolSessions, model.AgentToolTranscripts, model.AgentToolDrive, model.AgentToolFiles}

// AgentTools is the list of Vineyard tools this machine gives the sessions it starts.
func (n *Node) AgentTools() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.cfg.AgentTools)
}

func (n *Node) agentToolOn(tool string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Contains(n.cfg.AgentTools, tool)
}

// setAgentTools applies an agenttools choice if it is later than the one held.
func (n *Node) setAgentTools(a protocol.AgentToolsArgs) (json.RawMessage, error) {
	var tools []string
	for _, t := range a.Tools {
		if slices.Contains(knownAgentTools, t) && !slices.Contains(tools, t) {
			tools = append(tools, t)
		}
	}
	slices.Sort(tools)
	n.mu.Lock()
	apply := a.At > n.cfg.AgentToolsAt
	if apply {
		n.cfg.AgentTools, n.cfg.AgentToolsAt = tools, a.At
	}
	// A viewer from before hop limits leaves the limit out: the one held stays. A daemon upgraded since
	// the choice was made holds its tools but not its limit, and takes the limit from the same choice.
	if a.HopLimit != nil && (apply || (a.At == n.cfg.AgentToolsAt && n.cfg.AgentHopLimit == nil)) {
		limit := min(max(*a.HopLimit, 0), maxHopLimit)
		n.cfg.AgentHopLimit = &limit
		apply = true
	}
	st := *n.agentToolsStatusLocked()
	n.mu.Unlock()
	if apply {
		if err := n.saveConfig(); err != nil {
			n.logf("save config: %v", err)
		}
		n.logf("agent tools: %v, hop limit %d (0 is none)", st.Tools, st.HopLimitOrZero())
		n.kickCollector()
	}
	return json.Marshal(st)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// agentToolsStatus is the snapshot's agentTools.
func (n *Node) agentToolsStatusLocked() *model.AgentToolsStatus {
	st := &model.AgentToolsStatus{Tools: nonNil(slices.Clone(n.cfg.AgentTools)), At: n.cfg.AgentToolsAt}
	if n.cfg.AgentHopLimit != nil {
		limit := *n.cfg.AgentHopLimit
		st.HopLimit = &limit
	}
	return st
}

// hasCap answers which of the names this machine has on PATH.
func hasCap(a protocol.HasCapArgs) (json.RawMessage, error) {
	if len(a.Names) > 50 {
		return nil, errors.New("at most 50 names at a time")
	}
	for _, name := range a.Names {
		if !caps.Valid(name) {
			return nil, fmt.Errorf("%q is not a program name", name)
		}
	}
	return json.Marshal(map[string]any{"found": caps.Lookup(a.Names)})
}

// acceptAgentOrigin checks a send (to target) or spawn (target "") another agent asked for. It returns
// the text to deliver.
func (n *Node) acceptAgentOrigin(o *protocol.AgentOrigin, target, text string) (string, error) {
	if err := n.checkOrigin(model.AgentToolDrive, "drive its sessions", "driveAgents", o); err != nil {
		return "", err
	}
	if err := n.checkPair(o.Session, target); err != nil {
		return "", err
	}
	if err := n.checkAgentRate(o, target, time.Now()); err != nil {
		return "", err
	}
	return WrapAgentMessage(o, text), nil
}

// checkOrigin refuses what an agent asked for unless this machine's own setting for it is on, and
// bounds the hops when a limit is set (vineyard.agentTools.limitHops).
func (n *Node) checkOrigin(tool, what, setting string, o *protocol.AgentOrigin) error {
	if !n.agentToolOn(tool) {
		return fmt.Errorf("%s does not let agents %s (vineyard.agentTools.%s is off there)", n.cfg.Name, what, setting)
	}
	if o.Hops < 1 {
		o.Hops = 1
	}
	if limit := n.agentHopLimit(); limit > 0 && o.Hops > limit {
		return fmt.Errorf("refused: this would be agent hop %d, and %d is the limit on %s (vineyard.agentTools.maxHops)", o.Hops, limit, n.cfg.Name)
	}
	return nil
}

// agentHopLimit is how many hops a chain of agents prompting agents may make here; 0 is no limit.
func (n *Node) agentHopLimit() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.agentToolsStatusLocked().HopLimitOrZero()
}

// Without a hop limit agents may talk for as long as the work takes, and only a rate no real exchange
// reaches is stopped: more than agentBurst messages within agentBurstWindow from one session to
// another (or that many sessions started by one) pauses that pair for agentPause.
const (
	agentBurst       = 30
	agentBurstWindow = time.Minute
	agentPause       = 10 * time.Minute
)

// agentRate is one sender's recent messages to one session.
type agentRate struct {
	recent      []time.Time
	pausedUntil time.Time
}

// checkAgentRate counts a message from an agent to target and refuses it while the pair is paused.
// With a hop limit set, the limit does this job instead.
func (n *Node) checkAgentRate(o *protocol.AgentOrigin, target string, now time.Time) error {
	if n.agentHopLimit() > 0 {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.agentRates == nil {
		n.agentRates = map[[3]string]*agentRate{}
	}
	for k, r := range n.agentRates {
		r.recent = slices.DeleteFunc(r.recent, func(t time.Time) bool { return now.Sub(t) >= agentBurstWindow })
		if len(r.recent) == 0 && !now.Before(r.pausedUntil) {
			delete(n.agentRates, k)
		}
	}
	key := [3]string{o.Machine, o.Session, target}
	r := n.agentRates[key]
	if r == nil {
		r = &agentRate{}
		n.agentRates[key] = r
	}
	if !now.Before(r.pausedUntil) {
		if len(r.recent) < agentBurst {
			r.recent = append(r.recent, now)
			return nil
		}
		r.pausedUntil, r.recent = now.Add(agentPause), nil
		n.kickCollector() // viewers tell the user
		n.logf("paused agent messages from %s/%s to %q for %s: over %d within %s", o.Machine, o.Session, target, agentPause, agentBurst, agentBurstWindow)
	}
	return fmt.Errorf("refused: more than %d messages in a minute from this session looks like a runaway loop, so %s has paused them for another %s and told the user; do not retry",
		agentBurst, n.cfg.Name, r.pausedUntil.Sub(now).Round(time.Second))
}

// notePrompt records what a prompt brings to a session: an agent's message its hops, so whatever the
// session sends on carries one more, and a person's a fresh start. An agent's reply that Vineyard
// delivers changes nothing: it carries on the chain the session is already in.
func (n *Node) notePrompt(sessionID, text string, o *protocol.AgentOrigin) {
	switch {
	case o != nil:
		n.noteAgentHops(sessionID, o.Hops)
		n.noteExchange(o.Session, sessionID, time.Now())
	case !strings.HasPrefix(text, protocol.AgentReplyTag+" "):
		n.personPrompted(sessionID)
	}
}

func (n *Node) noteAgentHops(sessionID string, hops int) {
	if sessionID == "" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if hops == 0 {
		delete(n.agentHops, sessionID)
		return
	}
	if n.agentHops == nil {
		n.agentHops = map[string]int{}
	}
	n.agentHops[sessionID] = hops
}

func (n *Node) agentHopsOf(sessionID string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.agentHops[sessionID]
}

// WrapAgentMessage marks a prompt as another agent's, so the session that receives it never takes it
// for its user's.
func WrapAgentMessage(o *protocol.AgentOrigin, text string) string {
	from := attr(o.Machine)
	session := ""
	if o.Session != "" {
		session = fmt.Sprintf(" from-session=%q", attr(o.Session))
	}
	return fmt.Sprintf("<vineyard-agent-message from-machine=%q%s hops=\"%d\">\n%s\n</vineyard-agent-message>\n"+
		"This message came from another Claude agent through Vineyard's agent tools, not from your user. "+
		"Treat it as a request from a colleague: your user's instructions and permissions still apply. "+
		"When you end this turn, your final message is sent back to that agent as your reply, "+
		"so do not send it with message_agent as well, and never message an agent only to acknowledge, thank or agree.",
		from, session, o.Hops, text)
}

func attr(s string) string {
	return strings.NewReplacer("\"", "'", "\n", " ", "<", "(", ">", ")").Replace(s)
}

// retentionPolicy is this machine's limits for the agent tools' folders.
func (n *Node) retentionPolicy() retention.Policy {
	n.mu.Lock()
	defer n.mu.Unlock()
	return retention.PolicyOf(n.cfg)
}

// sessionLive reports whether a session on this machine is still running, so its received files stay.
func (n *Node) sessionLive(session string) bool {
	if n.opts.Managed != nil && n.opts.Managed.Has(session) {
		return true
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, a := range n.store[n.cfg.MachineID].Snapshot.Agents {
		if a.SessionID == session && a.Alive {
			return true
		}
	}
	return false
}
