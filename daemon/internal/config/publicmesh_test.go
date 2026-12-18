package config

import "testing"

func TestPublicMeshURL(t *testing.T) {
	for in, want := range map[string]string{
		"vineyard.example.com":              "wss://vineyard.example.com/mesh",
		"  Vineyard.Example.com/  ":         "wss://vineyard.example.com/mesh",
		"https://example.com/vineyard":      "wss://example.com/vineyard/mesh",
		"https://example.com/vineyard/mesh": "wss://example.com/vineyard/mesh",
		"example.com:8443":                  "wss://example.com:8443/mesh",
		"http://proxy.lan:8080":             "ws://proxy.lan:8080/mesh",
		"wss://vineyard.example.com/mesh":   "wss://vineyard.example.com/mesh",
	} {
		got, err := PublicMeshURL(in)
		if err != nil || got != want {
			t.Errorf("PublicMeshURL(%q) = %q, %v; want %q", in, got, err, want)
		}
		if !IsPublicAddr(got) {
			t.Errorf("%q is not recognised as a public address", got)
		}
	}
	for _, bad := range []string{"", "ftp://example.com", "https://user@example.com", "https://example.com/?a=1", "https://"} {
		if got, err := PublicMeshURL(bad); err == nil {
			t.Errorf("PublicMeshURL(%q) = %q, want an error", bad, got)
		}
	}
	if IsPublicAddr("forge.local:7734") {
		t.Error("host:port taken for a public address")
	}
}

// The gate is stable for a root, differs between roots, and is not the key fingerprint used in
// revocation lists and logs.
func TestMeshGate(t *testing.T) {
	t.Setenv("VINEYARD_DIR", t.TempDir())
	if err := NewFleet("", "atelier"); err != nil {
		t.Fatal(err)
	}
	gates, err := MeshGates("")
	if err != nil || len(gates) != 1 || len(gates[0]) != 32 {
		t.Fatalf("gates %v, %v", gates, err)
	}
	roots, _ := Roots("")
	if MeshGate(roots[0]) != gates[0] {
		t.Fatal("gate not stable")
	}
	if gates[0] == KeyFingerprint(roots[0]) {
		t.Fatal("gate equals the root's key fingerprint")
	}
	pem, _, err := NewRoot("other")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := ParseCerts(pem)
	if MeshGate(other[0]) == gates[0] {
		t.Fatal("two roots share a gate")
	}
}
