package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLastPermissionMode(t *testing.T) {
	dir, cwd := t.TempDir(), "/home/kim/orchard"
	pdir := filepath.Join(dir, "projects", EncodeProjectDir(cwd))
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	user := func(mode string) string {
		return `{"type":"user","message":{"role":"user","content":"hi"},"permissionMode":"` + mode + `"}` + "\n"
	}
	nested := `{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"permissionMode":"plan"}}]}}` + "\n"
	filler := `{"type":"assistant","message":{"content":"` + strings.Repeat("x", 1<<20) + `"}}` + "\n"
	for name, c := range map[string]struct{ body, want string }{
		"last one wins":        {user("default") + user("auto"), "auto"},
		"permission-mode line": {user("default") + `{"type":"permission-mode","permissionMode":"auto"}` + "\n", "auto"},
		"not a tool's input":   {user("auto") + nested, "auto"},
		"not a subagent's":     {user("auto") + `{"isSidechain":true,"permissionMode":"plan"}` + "\n", "auto"},
		"far from the end":     {user("auto") + filler + filler, "auto"},
		"bypass is not kept":   {user("auto") + user("bypassPermissions"), ""},
		"none":                 {nested, ""},
	} {
		if err := os.WriteFile(filepath.Join(pdir, "s.jsonl"), []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := LastPermissionMode(dir, cwd, "s"); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	if err := os.WriteFile(filepath.Join(pdir, "s.jsonl"), []byte(user("auto")), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LastPermissionMode(dir, "/somewhere/else", "s"); got != "auto" {
		t.Errorf("session listed under another folder: %q", got)
	}
	if got := LastPermissionMode(dir, cwd, "../s"); got != "" {
		t.Errorf("path in a session id was followed: %q", got)
	}
}
