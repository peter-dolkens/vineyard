package agenttools

import (
	"fmt"
	"os"
	"testing"
)

// TestMain points VINEYARD_DIR at a throwaway directory for the whole package. Tests set their own
// with t.Setenv, which is undone when each test ends; a node's background work (a config or cache
// save) can still run after that, and without this it lands in the real ~/.vineyard. That
// overwrote falcon's config.json with a test node's in December 2026.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "vineyard-agenttools-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("VINEYARD_DIR", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
