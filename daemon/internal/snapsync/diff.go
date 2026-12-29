package snapsync

import (
	"encoding/json"
	"strconv"
)

// A patch turns one tree into another. It is a JSON object of one of these forms:
//
//	{"=": v}                          replace with v
//	{"o": {k: patch}, "-": [k]}       object: patch these members, delete those
//	{"k": f, "i": [id], "a": {id: patch}, "+": {id: v}}
//	                                  array of objects keyed by member f: "a" patches elements by id,
//	                                  "+" adds new ones, and "i" (present whenever membership or order
//	                                  changed) is the new order; elements not in "i" are removed
//	{"x": {index: patch}}             array of unchanged length: patch elements by position
//
// Diff picks the key member from keyFields: the first one that every element on both sides has as
// a non-empty string, unique within each side. Agents are keyed by "id", workspaces by "id",
// subagents by "agentId", tasks by "toolUseId", commands by "name", models by "value", and so on.
// Apply checks everything it relies on and fails rather than guess; a failure means resync.

var keyFields = []string{"id", "agentId", "toolUseId", "requestId", "sessionId", "taskId", "name", "value"}

// Diff returns the patch from a to b, and whether there is any difference at all.
func Diff(a, b any) (any, bool) {
	switch at := a.(type) {
	case map[string]any:
		if bt, ok := b.(map[string]any); ok {
			return diffObject(at, bt)
		}
	case []any:
		if bt, ok := b.([]any); ok {
			return diffArray(at, bt)
		}
	default:
		if Equal(a, b) {
			return nil, false
		}
	}
	return replace(b), true
}

func replace(v any) any { return map[string]any{"=": v} }

func diffObject(a, b map[string]any) (any, bool) {
	var set map[string]any
	var del []any
	for k, av := range a {
		bv, ok := b[k]
		if !ok {
			del = append(del, k)
			continue
		}
		if p, changed := Diff(av, bv); changed {
			if set == nil {
				set = map[string]any{}
			}
			set[k] = p
		}
	}
	for k, bv := range b {
		if _, ok := a[k]; !ok {
			if set == nil {
				set = map[string]any{}
			}
			set[k] = replace(bv)
		}
	}
	if set == nil && del == nil {
		return nil, false
	}
	p := map[string]any{}
	if set != nil {
		p["o"] = set
	}
	if del != nil {
		sortAny(del)
		p["-"] = del
	}
	return p, true
}

func diffArray(a, b []any) (any, bool) {
	if key := pickKey(a, b); key != "" {
		return diffKeyed(key, a, b)
	}
	if len(a) != len(b) {
		return replace(b), true
	}
	var x map[string]any
	for i := range a {
		if p, changed := Diff(a[i], b[i]); changed {
			if x == nil {
				x = map[string]any{}
			}
			x[strconv.Itoa(i)] = p
		}
	}
	if x == nil {
		return nil, false
	}
	// Replacing a short array outright is smaller than patching most of it.
	if len(x) == len(a) {
		return replace(b), true
	}
	return map[string]any{"x": x}, true
}

// pickKey finds the member that identifies elements on both sides, or "".
func pickKey(a, b []any) string {
	if len(a) == 0 && len(b) == 0 {
		return ""
	}
	for _, f := range keyFields {
		if keyedBy(a, f) && keyedBy(b, f) {
			return f
		}
	}
	return ""
}

func keyedBy(list []any, f string) bool {
	seen := make(map[string]struct{}, len(list))
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return false
		}
		id, ok := m[f].(string)
		if !ok || id == "" {
			return false
		}
		if _, dup := seen[id]; dup {
			return false
		}
		seen[id] = struct{}{}
	}
	return true
}

func diffKeyed(key string, a, b []any) (any, bool) {
	old := make(map[string]any, len(a))
	oldIDs := make([]string, len(a))
	for i, e := range a {
		id := e.(map[string]any)[key].(string)
		old[id] = e
		oldIDs[i] = id
	}
	newIDs := make([]any, len(b))
	sameOrder := len(a) == len(b)
	var patches, added map[string]any
	for i, e := range b {
		id := e.(map[string]any)[key].(string)
		newIDs[i] = id
		if sameOrder && oldIDs[i] != id {
			sameOrder = false
		}
		ov, ok := old[id]
		if !ok {
			if added == nil {
				added = map[string]any{}
			}
			added[id] = e
			continue
		}
		if p, changed := Diff(ov, e); changed {
			if patches == nil {
				patches = map[string]any{}
			}
			patches[id] = p
		}
	}
	if sameOrder && patches == nil {
		return nil, false
	}
	p := map[string]any{"k": key}
	if !sameOrder {
		p["i"] = newIDs
	}
	if patches != nil {
		p["a"] = patches
	}
	if added != nil {
		p["+"] = added
	}
	return p, true
}

// Apply returns base with patch applied. base is not modified.
func Apply(base, patch any) (any, error) {
	p, ok := patch.(map[string]any)
	if !ok {
		return nil, errf("patch is not an object")
	}
	if v, ok := p["="]; ok {
		if len(p) != 1 {
			return nil, errf("replace patch has other members")
		}
		return v, nil
	}
	if _, ok := p["k"]; ok {
		return applyKeyed(base, p)
	}
	if x, ok := p["x"]; ok {
		return applyIndexed(base, x, len(p))
	}
	return applyObject(base, p)
}

func applyObject(base any, p map[string]any) (any, error) {
	m, ok := base.(map[string]any)
	if !ok {
		return nil, errf("object patch on a non-object")
	}
	for k := range p {
		if k != "o" && k != "-" {
			return nil, errf("unknown patch member %q", k)
		}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	if del, ok := p["-"]; ok {
		list, ok := del.([]any)
		if !ok {
			return nil, errf("delete list is not an array")
		}
		for _, k := range list {
			ks, ok := k.(string)
			if !ok {
				return nil, errf("delete key is not a string")
			}
			if _, ok := out[ks]; !ok {
				return nil, errf("delete of missing member %q", ks)
			}
			delete(out, ks)
		}
	}
	if set, ok := p["o"]; ok {
		sm, ok := set.(map[string]any)
		if !ok {
			return nil, errf("member patches are not an object")
		}
		for k, sub := range sm {
			cur, exists := out[k]
			if !exists {
				// Only a replace can create a member.
				sp, ok := sub.(map[string]any)
				if !ok || len(sp) != 1 || !hasKey(sp, "=") {
					return nil, errf("patch of missing member %q", k)
				}
			}
			v, err := Apply(cur, sub)
			if err != nil {
				return nil, errf("%s: %w", k, err)
			}
			out[k] = v
		}
	}
	return out, nil
}

func hasKey(m map[string]any, k string) bool { _, ok := m[k]; return ok }

func applyIndexed(base, x any, members int) (any, error) {
	if members != 1 {
		return nil, errf("index patch has other members")
	}
	list, ok := base.([]any)
	if !ok {
		return nil, errf("index patch on a non-array")
	}
	xm, ok := x.(map[string]any)
	if !ok {
		return nil, errf("index patches are not an object")
	}
	out := append([]any(nil), list...)
	for k, sub := range xm {
		i, err := strconv.Atoi(k)
		if err != nil || i < 0 || i >= len(out) || strconv.Itoa(i) != k {
			return nil, errf("bad index %q", k)
		}
		v, err := Apply(out[i], sub)
		if err != nil {
			return nil, errf("[%d]: %w", i, err)
		}
		out[i] = v
	}
	return out, nil
}

func applyKeyed(base any, p map[string]any) (any, error) {
	list, ok := base.([]any)
	if !ok {
		return nil, errf("keyed patch on a non-array")
	}
	key, ok := p["k"].(string)
	if !ok || key == "" {
		return nil, errf("keyed patch without a key")
	}
	for k := range p {
		if k != "k" && k != "i" && k != "a" && k != "+" {
			return nil, errf("unknown patch member %q", k)
		}
	}
	old := make(map[string]any, len(list))
	ids := make([]string, len(list))
	for i, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, errf("element %d is not an object", i)
		}
		id, ok := m[key].(string)
		if !ok || id == "" {
			return nil, errf("element %d has no %q", i, key)
		}
		if _, dup := old[id]; dup {
			return nil, errf("duplicate %s %q", key, id)
		}
		old[id] = e
		ids[i] = id
	}
	var added map[string]any
	if a, ok := p["+"]; ok {
		if added, ok = a.(map[string]any); !ok {
			return nil, errf("added elements are not an object")
		}
	}
	var patches map[string]any
	if a, ok := p["a"]; ok {
		if patches, ok = a.(map[string]any); !ok {
			return nil, errf("element patches are not an object")
		}
	}
	order := ids
	if i, ok := p["i"]; ok {
		il, ok := i.([]any)
		if !ok {
			return nil, errf("order is not an array")
		}
		order = make([]string, len(il))
		seen := make(map[string]struct{}, len(il))
		for n, v := range il {
			s, ok := v.(string)
			if !ok || s == "" {
				return nil, errf("order entry %d is not an id", n)
			}
			if _, dup := seen[s]; dup {
				return nil, errf("order repeats %q", s)
			}
			seen[s] = struct{}{}
			order[n] = s
		}
	} else if len(added) > 0 {
		return nil, errf("elements added without an order")
	}
	used := map[string]bool{}
	out := make([]any, 0, len(order))
	for _, id := range order {
		if v, ok := added[id]; ok {
			if _, clash := old[id]; clash {
				return nil, errf("added %s %q already exists", key, id)
			}
			m, ok := v.(map[string]any)
			if !ok || m[key] != id {
				return nil, errf("added element %q does not carry its id", id)
			}
			used[id] = true
			out = append(out, v)
			continue
		}
		v, ok := old[id]
		if !ok {
			return nil, errf("unknown %s %q", key, id)
		}
		if sub, ok := patches[id]; ok {
			nv, err := Apply(v, sub)
			if err != nil {
				return nil, errf("%s %q: %w", key, id, err)
			}
			if m, ok := nv.(map[string]any); !ok || m[key] != id {
				return nil, errf("patched element %q lost its id", id)
			}
			v = nv
			used[id] = true
		}
		out = append(out, v)
	}
	for id := range added {
		if !used[id] {
			return nil, errf("added %s %q is not in the order", key, id)
		}
	}
	for id := range patches {
		if !used[id] {
			return nil, errf("patched %s %q is not in the result", key, id)
		}
	}
	return out, nil
}

// sortAny sorts a list of strings in canonical key order, so patches are deterministic.
func sortAny(l []any) {
	for i := 1; i < len(l); i++ {
		for j := i; j > 0 && compareUTF16(l[j-1].(string), l[j].(string)) > 0; j-- {
			l[j-1], l[j] = l[j], l[j-1]
		}
	}
}

// EncodePatch marshals a patch (or a tree) to JSON. Map keys come out sorted, so equal patches
// encode to equal bytes.
func EncodePatch(p any) json.RawMessage {
	b, _ := json.Marshal(p)
	return b
}
