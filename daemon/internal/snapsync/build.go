package snapsync

import (
	"encoding/json"
	"reflect"
	"sync"
	"unsafe"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
)

// Most of a snapshot does not change from one state to the next: of 25 sessions, one moved on. The
// costs that matter (decoding JSON into a tree at the source, and turning a tree back into a
// model.Snapshot at every receiver) are therefore paid per changed agent only. Trees are immutable,
// so an agent subtree that a delta did not touch is the very same map in the next state, and its
// decoded form can be reused; at the source, an agent whose JSON is byte for byte what it was reuses
// its tree.

func mapPtr(m map[string]any) unsafe.Pointer { return reflect.ValueOf(m).UnsafePointer() }

func listPtr(l []any) unsafe.Pointer {
	if len(l) == 0 {
		return nil
	}
	return unsafe.Pointer(&l[0])
}

// hashMemo remembers the content hash of catalogue lists by identity. Each entry holds its list, so
// the address cannot be reused by another list while the entry exists.
type hashMemo map[unsafe.Pointer]hashEntry

type hashEntry struct {
	list []any
	hash string
}

// Builder makes states from whole snapshots of one machine, reusing the work for whatever did not
// change since its previous call. Safe for concurrent use; meant to be kept per source machine.
type Builder struct {
	mu     sync.Mutex
	agents map[string]any // an agent's JSON -> its tree, from the previous build
	hashes hashMemo
}

// FromSnapshot is snapsync.FromSnapshot, faster when called again for the next state.
func (b *Builder) FromSnapshot(s model.Snapshot) (*State, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	next := map[string]any{}
	agentTree := func(a model.Agent) (any, error) {
		raw, err := json.Marshal(a)
		if err != nil {
			return nil, err
		}
		k := string(raw)
		if t, ok := next[k]; ok {
			return t, nil
		}
		t, ok := b.agents[k]
		if !ok {
			if t, err = Decode(raw); err != nil {
				return nil, err
			}
		}
		next[k] = t
		return t, nil
	}
	agentList := func(list []model.Agent) (any, error) {
		if list == nil {
			return nil, nil
		}
		out := make([]any, len(list))
		for i, a := range list {
			t, err := agentTree(a)
			if err != nil {
				return nil, err
			}
			out[i] = t
		}
		return out, nil
	}

	shell := s
	shell.Agents, shell.Workspaces = nil, nil
	root, err := decodeValue(shell)
	if err != nil {
		return nil, err
	}
	rm := root.(map[string]any)
	if rm["agents"], err = agentList(s.Agents); err != nil {
		return nil, err
	}
	if s.Workspaces != nil {
		wss := make([]any, len(s.Workspaces))
		for i, w := range s.Workspaces {
			ws := w
			ws.Agents = nil
			wt, err := decodeValue(ws)
			if err != nil {
				return nil, err
			}
			wm := wt.(map[string]any)
			if wm["agents"], err = agentList(w.Agents); err != nil {
				return nil, err
			}
			wss[i] = wm
		}
		rm["workspaces"] = wss
	}
	b.agents = next
	memo := hashMemo{}
	w, err := toWireMemo(rm, b.hashes, memo)
	if err != nil {
		return nil, err
	}
	b.hashes = memo
	return &State{Epoch: s.Epoch, Seq: s.Seq, Digest: Digest(w), Tree: w, Snap: s}, nil
}

func decodeValue(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return Decode(raw)
}

// snapshotOf turns a wire tree into a model.Snapshot, reusing prev's decoded agents for every agent
// subtree the two trees share. It returns the decoded agents by subtree, for the next call.
func snapshotOf(tree any, prev map[unsafe.Pointer]model.Agent) (model.Snapshot, map[unsafe.Pointer]model.Agent, error) {
	var snap model.Snapshot
	root, ok := tree.(map[string]any)
	if !ok {
		return snap, nil, errf("snapshot is not an object")
	}
	machine, _ := root["machineId"].(string)
	cat, err := catalogue(root)
	if err != nil {
		return snap, nil, err
	}
	shell := copyMap(root)
	delete(shell, catKey)
	delete(shell, "agents")
	delete(shell, "workspaces")
	if err := remarshal(shell, &snap); err != nil {
		return snap, nil, err
	}
	memo := map[unsafe.Pointer]model.Agent{}
	byID := map[string]int{}
	if v, ok := root["agents"]; ok && v != nil {
		list, ok := v.([]any)
		if !ok {
			return snap, nil, errf("agents is not an array")
		}
		snap.Agents = make([]model.Agent, len(list))
		for i, e := range list {
			am, ok := e.(map[string]any)
			if !ok {
				return snap, nil, errf("agent %d is not an object", i)
			}
			p := mapPtr(am)
			a, ok := prev[p]
			if !ok {
				x, err := expandAgent(am, machine, cat)
				if err != nil {
					return snap, nil, err
				}
				if err := remarshal(x, &a); err != nil {
					return snap, nil, err
				}
			}
			memo[p] = a
			snap.Agents[i] = a
			byID[a.ID] = i
		}
	}
	if v, ok := root["workspaces"]; ok && v != nil {
		list, ok := v.([]any)
		if !ok {
			return snap, nil, errf("workspaces is not an array")
		}
		snap.Workspaces = make([]model.Workspace, len(list))
		for i, e := range list {
			wm, ok := e.(map[string]any)
			if !ok {
				return snap, nil, errf("workspace %d is not an object", i)
			}
			sh := copyMap(wm)
			delete(sh, agentIDsKey)
			delete(sh, "agents")
			x, err := expandWorkspace(sh, machine, nil)
			if err != nil {
				return snap, nil, err
			}
			var w model.Workspace
			if err := remarshal(x, &w); err != nil {
				return snap, nil, err
			}
			if ids, ok := wm[agentIDsKey]; ok {
				il, ok := ids.([]any)
				if !ok {
					return snap, nil, errf("workspace agentIds is not an array")
				}
				w.Agents = make([]model.Agent, len(il))
				for k, id := range il {
					s, _ := id.(string)
					j, ok := byID[s]
					if !ok {
						return snap, nil, errf("workspace %s lists agent %v, which is not in the snapshot", w.ID, id)
					}
					w.Agents[k] = snap.Agents[j]
				}
			} else if raw, ok := wm["agents"]; ok {
				if err := remarshal(raw, &w.Agents); err != nil {
					return snap, nil, err
				}
			}
			snap.Workspaces[i] = w
		}
	}
	return snap, memo, nil
}

// catalogue returns the root's catalogue after checking every entry against its hash.
func catalogue(root map[string]any) (map[string]any, error) {
	c, ok := root[catKey]
	if !ok {
		return map[string]any{}, nil
	}
	cm, ok := c.(map[string]any)
	if !ok {
		return nil, errf("catalogue is not an object")
	}
	for h, v := range cm {
		if ContentHash(v) != h {
			return nil, errf("catalogue entry %.12s does not match its hash", h)
		}
	}
	return cm, nil
}

func remarshal(v any, out any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
