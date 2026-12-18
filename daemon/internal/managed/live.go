package managed

// LiveSession is a running managed session as a restart needs it to resume it: where it runs, how it
// was launched, and the question it is blocked on, if any.
type LiveSession struct {
	SessionID              string `json:"sessionId"`
	Cwd                    string `json:"cwd"`
	PID                    int    `json:"pid"`
	AllowBypassPermissions bool   `json:"allowBypassPermissions,omitempty"`
	// PermissionMode is the mode the session is in now (it may have been switched since launch);
	// AllowedTools the tools it was launched pre-approving.
	PermissionMode string             `json:"permissionMode,omitempty"`
	AllowedTools   []string           `json:"allowedTools,omitempty"`
	Question       *RecoveredQuestion `json:"question,omitempty"`
	// MidTurn: a turn was under way, as the session's own output stream says.
	MidTurn bool `json:"midTurn,omitempty"`
}

// Live lists the managed sessions that have not exited.
func (m *Manager) Live() []LiveSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []LiveSession
	for _, p := range m.procs {
		if p.info.Exited {
			continue
		}
		s := LiveSession{SessionID: p.info.SessionID, Cwd: p.info.Cwd, PID: p.info.PID, AllowBypassPermissions: p.info.BypassAvailable,
			PermissionMode: p.info.PermissionMode, AllowedTools: p.allowedTools, MidTurn: p.inTurn}
		for _, pr := range p.queue {
			// An AskUserQuestion, asked through the control channel or carried over an earlier
			// takeover, is asked again after the restart; other prompts come back on their own when
			// the session retries the tool.
			if pr.ToolName == "AskUserQuestion" && pr.ToolUseID != "" && len(pr.Input) > 0 {
				s.Question = &RecoveredQuestion{ToolUseID: pr.ToolUseID, Input: pr.Input}
				break
			}
		}
		out = append(out, s)
	}
	return out
}
