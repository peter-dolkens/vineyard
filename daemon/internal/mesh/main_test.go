package mesh

import (
	"fmt"
	"os"
	"testing"
)

// testRoot holds every directory the package's tests use as VINEYARD_DIR; TestMain removes it.
var testRoot string

// nodeDir is a fresh VINEYARD_DIR for one test. Unlike t.TempDir it is not removed when the test
// ends: a node's background saves can still be writing then, which made t.TempDir's cleanup fail
// ("directory not empty"). TestMain removes them all once every test has finished.
func nodeDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp(testRoot, "node-")
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestMain points VINEYARD_DIR at a throwaway directory for the whole package. Tests set their own
// with t.Setenv, which is undone when each test ends; a node's background work (a config or cache
// save) can still run after that, and without this it lands in the real ~/.vineyard. That
// overwrote falcon's config.json with a test node's in December 2026.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "vineyard-mesh-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	testRoot = dir
	os.Setenv("VINEYARD_DIR", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
