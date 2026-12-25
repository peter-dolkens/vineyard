package mesh

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/peter-dolkens/vineyard/daemon/internal/claude"
	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/managed"
)

// The model, effort and permission mode last chosen on this machine, per workspace and overall, so a
// new session starts the way the last one was left whichever VS Code or phone starts it. (Each viewer
// used to keep its own memory, so a mode picked on one was unknown to the others.) Every choice keeps
// its basis, the settings default it was made against, and gives way once that default changes.

const choicesFile = "choices.json"

type choice struct {
	Value string `json:"value"` // "" is a choice too: Claude Code's default
	Basis string `json:"basis"`
}

type choiceSet map[string]choice // by field: model, effort, permissionMode

type choiceStore struct {
	mu         sync.Mutex
	Machine    choiceSet            `json:"machine,omitempty"`
	Workspaces map[string]choiceSet `json:"workspaces,omitempty"`
}

// transientModes belong to one task or one session, never to the next session.
var transientModes = map[string]bool{"plan": true, "bypassPermissions": true}

// spawnMemory rides along a spawn request from a viewer that leaves remembering to the daemon.
type spawnMemory struct {
	// UseChoices asks for this machine's remembered choices. The request's own model, effort and mode
	// are then what that viewer remembers for the workspace from before the daemon did.
	UseChoices bool `json:"useChoices,omitempty"`
	// DefaultMode is the viewer's setting for when no mode was ever chosen here.
	DefaultMode string `json:"defaultMode,omitempty"`
}

// workspaceKey is one name per folder: Windows paths differ in case ("d:\x", "D:\x") for the same one.
func workspaceKey(cwd string) string {
	if t := strings.TrimRight(cwd, `/\`); t != "" {
		cwd = t
	}
	if runtime.GOOS == "windows" {
		cwd = strings.ToLower(strings.ReplaceAll(cwd, "/", `\`))
	}
	return cwd
}

func (s *choiceStore) loadLocked() {
	if s.Workspaces != nil {
		return
	}
	if b, err := os.ReadFile(config.Path(choicesFile)); err == nil {
		_ = json.Unmarshal(b, s)
	}
	if s.Workspaces == nil {
		s.Workspaces = map[string]choiceSet{}
	}
	if s.Machine == nil {
		s.Machine = choiceSet{}
	}
}

// remember records what the user just chose in a session in cwd. here and user are the settings
// defaults for that workspace and for the machine as a whole.
func (s *choiceStore) remember(cwd string, picked map[string]string, here, user claude.Defaults) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	key := workspaceKey(cwd)
	for field, v := range picked {
		if field == "permissionMode" && transientModes[v] {
			continue
		}
		if s.Workspaces[key] == nil {
			s.Workspaces[key] = choiceSet{}
		}
		hb, _ := here.Field(field)
		ub, _ := user.Field(field)
		s.Workspaces[key][field] = choice{Value: v, Basis: hb}
		s.Machine[field] = choice{Value: v, Basis: ub}
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(config.Path(choicesFile), b)
}

// apply fills in a new session's model, effort and mode: the workspace's last choice, then what the
// viewer remembers for it, then the machine's last choice, then the viewer's default mode. A choice
// whose settings default has since changed is passed over, and so is the machine's where the project's
// own settings say something else.
func (s *choiceStore) apply(o *managed.SpawnOptions, defaultMode string, here, user claude.Defaults) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	ws := s.Workspaces[workspaceKey(o.Cwd)]
	for field, val := range map[string]*string{"model": &o.Model, "effort": &o.Effort, "permissionMode": &o.PermissionMode} {
		hd, _ := here.Field(field)
		ud, _ := user.Field(field)
		if c, ok := ws[field]; ok && c.Basis == hd {
			*val = c.Value
			continue
		}
		if *val != "" {
			continue
		}
		if hd == ud {
			if c, ok := s.Machine[field]; ok && c.Basis == ud {
				*val = c.Value
				continue
			}
		}
		if field == "permissionMode" && hd == "" {
			*val = defaultMode
		}
	}
}

// rememberChoice is remember for a configure request on session sid.
func (n *Node) rememberChoice(cwd string, model, effort, mode *string) {
	picked := map[string]string{}
	for field, v := range map[string]*string{"model": model, "effort": effort, "permissionMode": mode} {
		if v != nil {
			picked[field] = *v
		}
	}
	if len(picked) == 0 || cwd == "" {
		return
	}
	if err := n.choices.remember(cwd, picked, claude.SettingsDefaults(n.opts.ClaudeDir, cwd), claude.SettingsDefaults(n.opts.ClaudeDir, "")); err != nil {
		n.logf("cannot remember the choice made in %s: %v", cwd, err)
	}
}

// restoreMode puts a session being resumed back in the permission mode it was last in, unless the
// request names one.
func (n *Node) restoreMode(o *managed.SpawnOptions) {
	if o.Resume != "" && o.PermissionMode == "" {
		o.PermissionMode = claude.LastPermissionMode(n.opts.ClaudeDir, o.Cwd, o.Resume)
	}
}
