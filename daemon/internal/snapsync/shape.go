package snapsync

import (
	"strings"
)

// The wire shape. A snapshot as model.Snapshot marshals it repeats a lot: every workspace embeds a
// full copy of its agents (half of frogmouth's 2.1 MB), and every managed session carries the same
// 30 KB slash-command list and model list. On the wire (snapf/snapd, and the digest) it is
// normalised instead, and expanded back exactly on arrival:
//
//   - workspaces[].agents becomes workspaces[].agentIds when every embedded agent is the agent of
//     that id at the top level (it always is from the collector; otherwise the copy stays);
//   - managed.commands and managed.models move into a catalogue, root "cat", keyed by the SHA-256 of
//     their canonical form, and the session keeps managed.commandsRef / managed.modelsRef. A changed
//     list in one session costs one new catalogue entry; the receiver checks every entry against its
//     hash before using it, and a reference to an entry it does not have fails the state (resync);
//   - fields the receiver can derive are left out when they equal what it would derive: an agent's
//     id (machineId::sessionId) and machineId, a workspace's id (machineId::path) and machineId, and
//     a subagent's transcriptPath (beside its session's transcript). A value that differs is kept,
//     and an empty one the receiver would otherwise derive is sent as "".
//
// Only tree shape changes: the rest of the daemon, the cache and legacy viewers see model.Snapshot.

const (
	catKey       = "cat"
	agentIDsKey  = "agentIds"
	commandsRef  = "commandsRef"
	modelsRef    = "modelsRef"
	subagentsDir = "/subagents/agent-"
)

var catalogued = [][2]string{{"commands", commandsRef}, {"models", modelsRef}}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func subagentPath(parent, agentID string) string {
	if parent == "" || agentID == "" {
		return ""
	}
	return strings.TrimSuffix(parent, ".jsonl") + subagentsDir + agentID + ".jsonl"
}

// toWire turns a snapshot tree as model.Snapshot marshals it into the wire shape.
func toWire(legacy any) (any, error) {
	root, ok := legacy.(map[string]any)
	if !ok {
		return nil, errf("snapshot is not an object")
	}
	if _, clash := root[catKey]; clash {
		return nil, errf("snapshot already has a %q member", catKey)
	}
	machine, _ := root["machineId"].(string)
	out := copyMap(root)
	cat := map[string]any{}
	byID := map[string]any{}
	if agents, ok := root["agents"].([]any); ok {
		list := make([]any, len(agents))
		for i, a := range agents {
			am, ok := a.(map[string]any)
			if !ok {
				list[i] = a
				continue
			}
			if id, ok := am["id"].(string); ok {
				if _, dup := byID[id]; dup {
					byID[id] = nil // ambiguous: workspaces keep their copies
				} else {
					byID[id] = am
				}
			}
			list[i] = wireAgent(am, machine, cat)
		}
		out["agents"] = list
	}
	if wss, ok := root["workspaces"].([]any); ok {
		list := make([]any, len(wss))
		for i, w := range wss {
			wm, ok := w.(map[string]any)
			if !ok {
				list[i] = w
				continue
			}
			list[i] = wireWorkspace(wm, machine, byID)
		}
		out["workspaces"] = list
	}
	if len(cat) > 0 {
		out[catKey] = cat
	}
	return out, nil
}

func wireAgent(a map[string]any, machine string, cat map[string]any) map[string]any {
	c := copyMap(a)
	if sid, ok := a["sessionId"].(string); ok && a["id"] == machine+"::"+sid {
		delete(c, "id")
	}
	if a["machineId"] == machine {
		delete(c, "machineId")
	}
	if m, ok := a["managed"].(map[string]any); ok {
		mc := copyMap(m)
		for _, f := range catalogued {
			if _, clash := m[f[1]]; clash {
				continue
			}
			if list, ok := m[f[0]].([]any); ok && len(list) > 0 {
				h := ContentHash(list)
				cat[h] = list
				delete(mc, f[0])
				mc[f[1]] = h
			}
		}
		c["managed"] = mc
	}
	parent, _ := a["transcriptPath"].(string)
	if subs, ok := a["subagents"].([]any); ok && parent != "" {
		list := make([]any, len(subs))
		for i, s := range subs {
			sm, ok := s.(map[string]any)
			if !ok {
				list[i] = s
				continue
			}
			id, _ := sm["agentId"].(string)
			derived := subagentPath(parent, id)
			tp, has := sm["transcriptPath"]
			switch {
			case derived == "":
				list[i] = s
			case has && tp == derived:
				sc := copyMap(sm)
				delete(sc, "transcriptPath")
				list[i] = sc
			case !has:
				sc := copyMap(sm)
				sc["transcriptPath"] = ""
				list[i] = sc
			default:
				list[i] = s
			}
		}
		c["subagents"] = list
	}
	return c
}

func wireWorkspace(w map[string]any, machine string, byID map[string]any) map[string]any {
	c := copyMap(w)
	if p, ok := w["path"].(string); ok && w["id"] == machine+"::"+p {
		delete(c, "id")
	}
	if w["machineId"] == machine {
		delete(c, "machineId")
	}
	if _, clash := w[agentIDsKey]; clash {
		return c
	}
	agents, ok := w["agents"].([]any)
	if !ok {
		return c
	}
	ids := make([]any, 0, len(agents))
	seen := map[string]bool{}
	for _, a := range agents {
		am, ok := a.(map[string]any)
		if !ok {
			return c
		}
		id, ok := am["id"].(string)
		if !ok || seen[id] || byID[id] == nil || !Equal(am, byID[id]) {
			return c
		}
		seen[id] = true
		ids = append(ids, id)
	}
	delete(c, "agents")
	c[agentIDsKey] = ids
	return c
}

// fromWire expands the wire shape back into the tree model.Snapshot marshals to.
func fromWire(wire any) (any, error) {
	root, ok := wire.(map[string]any)
	if !ok {
		return nil, errf("snapshot is not an object")
	}
	machine, _ := root["machineId"].(string)
	out := copyMap(root)
	delete(out, catKey)
	cat := map[string]any{}
	if c, ok := root[catKey]; ok {
		cm, ok := c.(map[string]any)
		if !ok {
			return nil, errf("catalogue is not an object")
		}
		for h, v := range cm {
			if ContentHash(v) != h {
				return nil, errf("catalogue entry %.12s does not match its hash", h)
			}
		}
		cat = cm
	}
	byID := map[string]any{}
	if agents, ok := root["agents"].([]any); ok {
		list := make([]any, len(agents))
		for i, a := range agents {
			am, ok := a.(map[string]any)
			if !ok {
				list[i] = a
				continue
			}
			x, err := expandAgent(am, machine, cat)
			if err != nil {
				return nil, err
			}
			list[i] = x
			if id, ok := x["id"].(string); ok {
				byID[id] = x
			}
		}
		out["agents"] = list
	}
	if wss, ok := root["workspaces"].([]any); ok {
		list := make([]any, len(wss))
		for i, w := range wss {
			wm, ok := w.(map[string]any)
			if !ok {
				list[i] = w
				continue
			}
			x, err := expandWorkspace(wm, machine, byID)
			if err != nil {
				return nil, err
			}
			list[i] = x
		}
		out["workspaces"] = list
	}
	return out, nil
}

func expandAgent(a map[string]any, machine string, cat map[string]any) (map[string]any, error) {
	c := copyMap(a)
	if _, ok := a["id"]; !ok {
		sid, ok := a["sessionId"].(string)
		if !ok {
			return nil, errf("agent without id or sessionId")
		}
		c["id"] = machine + "::" + sid
	}
	if _, ok := a["machineId"]; !ok {
		c["machineId"] = machine
	}
	if m, ok := a["managed"].(map[string]any); ok {
		mc := copyMap(m)
		for _, f := range catalogued {
			ref, has := m[f[1]]
			if !has {
				continue
			}
			h, _ := ref.(string)
			list, ok := cat[h]
			if !ok {
				return nil, errf("agent %v refers to catalogue entry %.12s, which is not in the snapshot", c["id"], h)
			}
			delete(mc, f[1])
			mc[f[0]] = list
		}
		c["managed"] = mc
	}
	parent, _ := a["transcriptPath"].(string)
	if subs, ok := a["subagents"].([]any); ok && parent != "" {
		list := make([]any, len(subs))
		for i, s := range subs {
			sm, ok := s.(map[string]any)
			if !ok {
				list[i] = s
				continue
			}
			if _, has := sm["transcriptPath"]; has {
				list[i] = s
				continue
			}
			id, _ := sm["agentId"].(string)
			if derived := subagentPath(parent, id); derived != "" {
				sc := copyMap(sm)
				sc["transcriptPath"] = derived
				list[i] = sc
			} else {
				list[i] = s
			}
		}
		c["subagents"] = list
	}
	return c, nil
}

func expandWorkspace(w map[string]any, machine string, byID map[string]any) (map[string]any, error) {
	c := copyMap(w)
	if _, ok := w["id"]; !ok {
		p, ok := w["path"].(string)
		if !ok {
			return nil, errf("workspace without id or path")
		}
		c["id"] = machine + "::" + p
	}
	if _, ok := w["machineId"]; !ok {
		c["machineId"] = machine
	}
	if ids, ok := w[agentIDsKey]; ok {
		list, ok := ids.([]any)
		if !ok {
			return nil, errf("workspace agentIds is not an array")
		}
		agents := make([]any, len(list))
		for i, id := range list {
			s, _ := id.(string)
			a, ok := byID[s]
			if !ok {
				return nil, errf("workspace %v lists agent %v, which is not in the snapshot", c["id"], id)
			}
			agents[i] = a
		}
		delete(c, agentIDsKey)
		c["agents"] = agents
	}
	return c, nil
}
