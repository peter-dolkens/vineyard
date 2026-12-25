package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A first prompt with a pasted image is one line of hundreds of KB with its cwd at the end. Its
// project must still be listed: when that is its only session, the workspace vanished from the tree.
func TestProjectWithLargeFirstPromptIsListed(t *testing.T) {
	dir := t.TempDir()
	cwd := "/home/kim/orchard"
	pdir := filepath.Join(dir, "projects", EncodeProjectDir(cwd))
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{10, findCwdFirstRead - 60, 442 << 10, 3 << 20} {
		body := `{"type":"queue-operation"}` + "\n" +
			`{"type":"user","message":{"role":"user","content":"` + strings.Repeat("A", size) + `"},"cwd":"` + cwd + `"}` + "\n"
		path := filepath.Join(pdir, "s.jsonl")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		r := &Report{}
		NewCollector(dir, 0).collectProjects(r)
		if len(r.Projects) != 1 || r.Projects[0].Cwd != cwd {
			t.Errorf("first prompt of %d bytes: projects = %+v, want %s", size, r.Projects, cwd)
		}
	}
}
