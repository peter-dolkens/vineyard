package config

import (
	"os"
	"path/filepath"
	"testing"
)

// A Config saves where it was created or loaded, not wherever VINEYARD_DIR points at save time. A
// test node saving after its t.Setenv was undone once overwrote a real ~/.vineyard/config.json.
func TestSaveGoesWhereConfigCameFrom(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	t.Setenv("VINEYARD_DIR", a)
	made := New("made", "", 0, "")
	if err := made.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VINEYARD_DIR", b)
	if err := made.Save(); err != nil {
		t.Fatal(err)
	}
	if err := loaded.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b, ConfigFile)); !os.IsNotExist(err) {
		t.Fatalf("config saved into the later VINEYARD_DIR (stat err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(a, ConfigFile)); err != nil {
		t.Fatal(err)
	}
}
