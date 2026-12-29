package snapsync

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// randTree builds a snapshot-like tree: keyed lists of objects nested in keyed lists, plain arrays,
// strings with awkward characters, integers and floats.
func randTree(r *rand.Rand) any {
	agents := []any{}
	for i := 0; i < 3+r.Intn(5); i++ {
		agents = append(agents, randAgent(r, fmt.Sprintf("m::s%d", i)))
	}
	return map[string]any{
		"machineId": "m",
		"agents":    agents,
		"host":      map[string]any{"os": "darwin", "macs": []any{"aa", "bb"}},
		"seq":       json.Number("1"),
	}
}

var awkward = []string{"plain", "quote\"d", "back\\slash", "new\nline", "tab\t", "ctl\x01", "<html>&", "ünï", "emoji 🍇", "\u2028sep", ""}

func randScalar(r *rand.Rand) any {
	switch r.Intn(6) {
	case 0:
		return awkward[r.Intn(len(awkward))]
	case 1:
		return json.Number(fmt.Sprint(r.Int63n(1 << 50)))
	case 2:
		return json.Number(fmt.Sprint(r.Float64() * 100))
	case 3:
		return r.Intn(2) == 0
	case 4:
		return nil
	}
	return fmt.Sprintf("v%d", r.Intn(1000))
}

func randAgent(r *rand.Rand, id string) map[string]any {
	a := map[string]any{"id": id, "state": randScalar(r), "detail": randScalar(r), "n": randScalar(r)}
	subs := []any{}
	for i := 0; i < r.Intn(4); i++ {
		subs = append(subs, map[string]any{"agentId": fmt.Sprintf("a%d", i), "state": randScalar(r)})
	}
	a["subagents"] = subs
	a["tools"] = []any{randScalar(r), randScalar(r)}
	return a
}

// mutate returns a changed deep copy of t.
func mutate(r *rand.Rand, t any) any {
	raw, _ := json.Marshal(t)
	c, _ := Decode(raw)
	root := c.(map[string]any)
	agents := root["agents"].([]any)
	for n := 0; n < 1+r.Intn(4); n++ {
		switch r.Intn(9) {
		case 0: // add an agent
			agents = append(agents, randAgent(r, fmt.Sprintf("m::n%d", r.Intn(1e6))))
		case 1: // remove one
			if len(agents) > 0 {
				i := r.Intn(len(agents))
				agents = append(agents[:i], agents[i+1:]...)
			}
		case 2: // reorder
			r.Shuffle(len(agents), func(i, j int) { agents[i], agents[j] = agents[j], agents[i] })
		case 3, 4: // change a field
			if len(agents) > 0 {
				agents[r.Intn(len(agents))].(map[string]any)["detail"] = randScalar(r)
			}
		case 5: // drop or add a field
			if len(agents) > 0 {
				a := agents[r.Intn(len(agents))].(map[string]any)
				if _, ok := a["extra"]; ok {
					delete(a, "extra")
				} else {
					a["extra"] = map[string]any{"x": randScalar(r)}
				}
			}
		case 6: // nested list change
			if len(agents) > 0 {
				a := agents[r.Intn(len(agents))].(map[string]any)
				subs := a["subagents"].([]any)
				if len(subs) > 0 && r.Intn(2) == 0 {
					subs[r.Intn(len(subs))].(map[string]any)["state"] = randScalar(r)
				} else {
					subs = append(subs, map[string]any{"agentId": fmt.Sprintf("z%d", r.Intn(1e6)), "state": "new"})
				}
				a["subagents"] = subs
			}
		case 7: // plain array
			if len(agents) > 0 {
				a := agents[r.Intn(len(agents))].(map[string]any)
				a["tools"] = []any{randScalar(r), randScalar(r), randScalar(r)}[:1+r.Intn(3)]
			}
		case 8: // type change
			root["host"] = randScalar(r)
		}
	}
	root["agents"] = agents
	root["seq"] = json.Number(fmt.Sprint(r.Intn(1e6)))
	return root
}

func TestDiffApplyRandomSequences(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for run := 0; run < 200; run++ {
		cur := randTree(r)
		for step := 0; step < 30; step++ {
			next := mutate(r, cur)
			p, changed := Diff(cur, next)
			if !changed {
				if !Equal(cur, next) {
					t.Fatalf("run %d step %d: no diff reported for different trees", run, step)
				}
				continue
			}
			// The patch must survive the wire.
			wire, err := Decode(EncodePatch(p))
			if err != nil {
				t.Fatal(err)
			}
			got, err := Apply(cur, wire)
			if err != nil {
				t.Fatalf("run %d step %d: apply: %v\npatch %s", run, step, err, EncodePatch(p))
			}
			if Digest(got) != Digest(next) || !Equal(got, next) {
				t.Fatalf("run %d step %d: round trip differs\nwant %s\ngot  %s", run, step, Canonical(next), Canonical(got))
			}
			// Diff is deterministic.
			p2, _ := Diff(cur, next)
			if string(EncodePatch(p)) != string(EncodePatch(p2)) {
				t.Fatal("diff not deterministic")
			}
			cur = next
		}
	}
}

func TestApplyDoesNotModifyBase(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	a := randTree(r)
	before := string(Canonical(a))
	for i := 0; i < 50; i++ {
		b := mutate(r, a)
		p, changed := Diff(a, b)
		if changed {
			if _, err := Apply(a, p); err != nil {
				t.Fatal(err)
			}
		}
	}
	if string(Canonical(a)) != before {
		t.Fatal("Apply modified its base")
	}
}

func TestApplyRejectsBadPatches(t *testing.T) {
	base, _ := Decode([]byte(`{"agents":[{"id":"a","x":1},{"id":"b","x":2}],"n":1}`))
	bad := []string{
		`[]`,
		`{"o":{"missing":{"o":{}}}}`,
		`{"-":["missing"]}`,
		`{"o":{"agents":{"k":"id","a":{"zzz":{"=":1}}}}}`,
		`{"o":{"agents":{"k":"id","+":{"c":{"id":"c"}}}}}`,
		`{"o":{"agents":{"k":"id","i":["a","a"]}}}`,
		`{"o":{"agents":{"k":"id","i":["a","q"]}}}`,
		`{"o":{"agents":{"k":"id","i":["a","b","c"],"+":{"c":{"id":"d"}}}}}`,
		`{"o":{"agents":{"k":"id","a":{"a":{"o":{"id":{"=":"z"}}}}}}}`,
		`{"o":{"agents":{"x":{"5":{"=":1}}}}}`,
		`{"o":{"n":{"o":{}}}}`,
		`{"bogus":1}`,
	}
	for _, s := range bad {
		p, err := Decode([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Apply(base, p); err == nil {
			t.Errorf("patch %s applied", s)
		}
	}
}

func TestCanonicalForm(t *testing.T) {
	v, err := Decode([]byte(`{"b":1,"a":[1.5,1e-7,1e21,100,-0.000001,123456789012],"c":"<\u2028\"\u0001>","é":true,"z":null}`))
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"a\":[1.5,1e-7,1e+21,100,-0.000001,123456789012],\"b\":1,\"c\":\"<\u2028\\\"\\u0001>\",\"z\":null,\"é\":true}"
	if got := string(Canonical(v)); got != want {
		t.Fatalf("canonical\n got %s\nwant %s", got, want)
	}
	// Pinned from Node: JSON.stringify of the same value with keys sorted, SHA-256, so a TypeScript
	// implementation (or any other) can check itself against it.
	if d := Digest(v); d != goldenDigest {
		t.Fatalf("digest %s, want %s", d, goldenDigest)
	}
}

const goldenDigest = "054f40b69eaded4d3398a1934c012c7c"

// The digest must not depend on the process: map iteration order, for one, is random per run.
func TestDigestStableAcrossProcesses(t *testing.T) {
	if os.Getenv("SNAPSYNC_DIGEST_CHILD") != "" {
		fmt.Print("DIGEST=" + Digest(randTree(rand.New(rand.NewSource(42)))))
		return
	}
	want := Digest(randTree(rand.New(rand.NewSource(42))))
	for i := 0; i < 3; i++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDigestStableAcrossProcesses$")
		cmd.Env = append(os.Environ(), "SNAPSYNC_DIGEST_CHILD=1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		s := string(out)
		i := strings.Index(s, "DIGEST=")
		if i < 0 {
			t.Fatalf("child printed %q", s)
		}
		if got := s[i+7 : i+7+32]; got != want {
			t.Fatalf("child digest %s, parent %s", got, want)
		}
	}
}
