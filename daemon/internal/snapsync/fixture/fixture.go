// Package fixture builds a machine snapshot the size and shape of frogmouth's in December 2026
// (25 live managed sessions, about 2.1 MB as JSON), for tests and measurements. Nothing outside
// tests imports it.
package fixture

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
)

// Machine is the fixture's machine id.
const Machine = "frogmouth.dolkens.net"

// Commands is the slash-command list every session reports: about 30 KB, the same in each.
func Commands() []model.CommandInfo {
	r := rand.New(rand.NewSource(7))
	var out []model.CommandInfo
	for i := 0; i < 121; i++ {
		out = append(out, model.CommandInfo{
			Name:         fmt.Sprintf("%s-%s-%d", words(r, 1), words(r, 1), i),
			Description:  sentence(r, 22) + " (plugin:" + words(r, 1) + ")",
			ArgumentHint: "[" + words(r, 2) + "]",
		})
	}
	return out
}

// Models is the model picker list every session reports, about 3 KB.
func Models() []model.ModelInfo {
	r := rand.New(rand.NewSource(8))
	var out []model.ModelInfo
	for i, v := range []string{"default", "opus", "sonnet", "haiku", "opus[1m]", "sonnet[1m]", "fable", "opusplan", "best", "fast"} {
		out = append(out, model.ModelInfo{
			Value: v, ResolvedModel: fmt.Sprintf("claude-%s-5-%d", strings.Trim(v, "[]1m"), i),
			DisplayName: strings.ToUpper(v[:1]) + v[1:], Description: sentence(r, 24),
			SupportedEffortLevels: []string{"low", "medium", "high", "xhigh", "max"},
		})
	}
	return out
}

var vocab = strings.Fields(`the agent session daemon falcon frogmouth hawk snapshot workspace review build test
deploy fleet relay link status model effort permission transcript subagent context window token
usage limit commit branch merge release upgrade binary platform config cache store viewer peer
delta digest stream compress frame queue control bulk chunk upload resume verify checksum`)

func words(r *rand.Rand, n int) string {
	w := make([]string, n)
	for i := range w {
		w[i] = vocab[r.Intn(len(vocab))]
	}
	return strings.Join(w, " ")
}

func sentence(r *rand.Rand, n int) string {
	s := words(r, n)
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

// Snapshot builds the fixture: agents sessions, each managed, with subagents and tasks, grouped into
// workspaces the way the collector groups them (every agent copied into its workspace).
func Snapshot(agents int) model.Snapshot {
	r := rand.New(rand.NewSource(1))
	cmds, models := Commands(), Models()
	home := "/Users/peter.dolkens"
	now := int64(1_766_900_000_000)
	snap := model.Snapshot{
		MachineID: Machine, Name: "frogmouth",
		Host: model.HostInfo{Hostname: "frogmouth.local", OS: "darwin", Arch: "arm64", Home: home, ClaudeDir: home + "/.claude",
			VineyardSettings: home + "/.vineyard/claude-settings.json", Now: now, Tools: []string{"docker", "gh", "go", "node", "python3"},
			MACs: []string{"aa:bb:cc:dd:ee:01", "aa:bb:cc:dd:ee:02"}},
		At: now, Seq: 1, DaemonVersion: "0.3.43", Listen: Machine + ":7734", HasClaude: true,
		AgentTools: &model.AgentToolsStatus{Tools: []string{"machines", "workspaces", "sessions", "transcripts", "drive", "files"}, At: now - 1e6},
		WebApp:     &model.WebAppStatus{At: now - 2e6},
	}
	projects := []string{"vineyard", "clubspark", "magpie", "echidna", "miner", "harvest", "bower", "wombat"}
	for i := 0; i < agents; i++ {
		sid := fmt.Sprintf("%08x-%04x-4%03x-a%03x-%012x", r.Uint32(), r.Intn(1<<16), r.Intn(1<<12), r.Intn(1<<12), r.Int63n(1<<48))
		proj := projects[i%len(projects)]
		cwd := home + "/Projects/" + proj
		if i%3 == 1 {
			cwd += "/.claude/worktrees/agent-" + fmt.Sprintf("%x", r.Int63n(1<<40))
		}
		tpath := home + "/.claude/projects/-Users-peter-dolkens-Projects-" + proj + "/" + sid + ".jsonl"
		usage := &model.Usage{Status: "allowed", RateLimitType: "five_hour", Utilization: 0.42, ResetsAt: now + 3e6,
			Windows: map[string]model.UsageWindow{"five_hour": {Utilization: 0.42, ResetsAt: now + 3e6}, "seven_day": {Utilization: 0.61, ResetsAt: now + 4e8}}, At: now}
		a := model.Agent{
			ID: Machine + "::" + sid, Provider: "claude", MachineID: Machine, WorkspacePath: cwd, Cwd: cwd, SessionID: sid,
			PID: 40000 + i, Alive: true, Name: proj + "-" + fmt.Sprint(i), Title: sentence(r, 6), Kind: "managed", Entrypoint: "vineyard",
			Version: "2.3.1", State: model.StateIdle, StateDetail: sentence(r, 12), Model: "claude-opus-5-5", Effort: "high",
			PermissionMode: "auto", GitBranch: "worktree-agent-" + fmt.Sprintf("%x", r.Int63n(1<<40)), LastPrompt: sentence(r, 40),
			StartedAt: now - int64(r.Intn(1e7)), LastActivityAt: now - int64(r.Intn(1e6)), ContextTokens: int64(r.Intn(200000)),
			ContextWindow: 1000000, ContextAt: now - int64(r.Intn(1e6)), PendingTools: []model.PendingTool{}, TranscriptPath: tpath,
			Managed: &model.ManagedInfo{SessionID: sid, PID: 40000 + i, Cwd: cwd, Model: "claude-opus-5-5", Effort: "high", PermissionMode: "auto",
				BypassAvailable: true, StartedAt: now - int64(r.Intn(1e7)), Ready: true, Turns: r.Intn(200), CostUSD: float64(r.Intn(10000)) / 100,
				Models: models, Commands: cmds, Account: "peter@example.com", AccountOrg: "Example Org", AccountPlan: "max", Usage: usage,
				Context: &model.ContextUsage{TotalTokens: int64(r.Intn(200000)), MaxTokens: 1000000, Percentage: 12, Model: "claude-opus-5-5", At: now}},
		}
		for j := 0; j < 14; j++ {
			aid := fmt.Sprintf("a%016x", r.Int63())
			a.Subagents = append(a.Subagents, model.Subagent{
				AgentID: aid, Type: []string{"general-purpose", "Explore", "claude", "Plan"}[j%4], Description: words(r, 4),
				Model: "claude-sonnet-5", State: model.StateDone, StateDetail: sentence(r, 8), StartedAt: now - int64(r.Intn(1e7)),
				LastActivityAt: now - int64(r.Intn(1e6)), ContextTokens: int64(r.Intn(90000)),
				TranscriptPath: strings.TrimSuffix(tpath, ".jsonl") + "/subagents/agent-" + aid + ".jsonl", ToolUseID: fmt.Sprintf("toolu_%024x", r.Int63()),
			})
		}
		for j := 0; j < 2; j++ {
			a.Tasks = append(a.Tasks, model.BackgroundTask{ToolUseID: fmt.Sprintf("toolu_%024x", r.Int63()), TaskID: fmt.Sprintf("b%06x", r.Intn(1<<24)),
				Description: words(r, 5), Kind: "shell", State: "completed", StartedAt: now - 5e5, EndedAt: now - 4e5})
		}
		snap.Agents = append(snap.Agents, a)
	}
	sort.Slice(snap.Agents, func(i, j int) bool { return snap.Agents[i].ID < snap.Agents[j].ID })
	byPath := map[string]*model.Workspace{}
	var paths []string
	for _, a := range snap.Agents {
		w := byPath[a.WorkspacePath]
		if w == nil {
			w = &model.Workspace{ID: Machine + "::" + a.WorkspacePath, MachineID: Machine, Path: a.WorkspacePath, Agents: []model.Agent{}, HistoryCount: r.Intn(300), OpenInIDE: r.Intn(2) == 0}
			byPath[a.WorkspacePath] = w
			paths = append(paths, a.WorkspacePath)
		}
		w.Agents = append(w.Agents, a)
		w.LastActivityAt = max(w.LastActivityAt, a.LastActivityAt)
	}
	for i := 0; i < 30; i++ { // workspaces with history and nobody running
		p := fmt.Sprintf("%s/Projects/old-%02d", home, i)
		byPath[p] = &model.Workspace{ID: Machine + "::" + p, MachineID: Machine, Path: p, Agents: []model.Agent{}, HistoryCount: r.Intn(50), LastActivityAt: now - 1e9}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		snap.Workspaces = append(snap.Workspaces, *byPath[p])
	}
	return snap
}

// Tick is the typical change: one agent's state line and activity time move on, as they do every
// few seconds while it works. The agent's copy in its workspace changes with it, as in the collector.
func Tick(s model.Snapshot, n int) model.Snapshot {
	out := s
	out.Agents = append([]model.Agent(nil), s.Agents...)
	i := n % len(out.Agents)
	a := out.Agents[i]
	a.State = model.StateTool
	a.StateDetail = fmt.Sprintf("Bash: go test ./... (step %d)", n)
	a.LastActivityAt += int64(n) * 1000
	a.ContextTokens += int64(n) * 37
	out.Agents[i] = a
	out.Workspaces = append([]model.Workspace(nil), s.Workspaces...)
	for w := range out.Workspaces {
		if out.Workspaces[w].Path != a.WorkspacePath {
			continue
		}
		ws := out.Workspaces[w]
		ws.Agents = append([]model.Agent(nil), ws.Agents...)
		for k := range ws.Agents {
			if ws.Agents[k].ID == a.ID {
				ws.Agents[k] = a
			}
		}
		ws.LastActivityAt = max(ws.LastActivityAt, a.LastActivityAt)
		out.Workspaces[w] = ws
	}
	out.Seq = s.Seq + 1
	out.At = s.At + 1000
	out.Host.Now = out.At
	return out
}
