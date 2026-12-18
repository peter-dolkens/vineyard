package config

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// Public mesh addresses. A machine that serves the web app behind an HTTPS proxy (a Cloudflare
// tunnel, say) can also carry the mesh there: a WebSocket at <public address>/mesh, with the ordinary
// fleet mTLS running end to end inside it. Members learn the URL from that machine's hello and dial
// it only after every direct address and every relay through a directly linked member has failed.
//
// The proxy in front cannot check fleet certificates, so the WebSocket request carries a gate header
// that strangers do not know: a hash of the fleet root, which every member can work out from
// fleet.crt. It is not a credential (holding it gets you only as far as the mTLS handshake); it lets
// the proxy turn away probes before they reach the machine.

// MeshPath is where the mesh WebSocket is served, below the public address.
const MeshPath = "/mesh"

// MeshGateHeader carries the gate value(s) on the WebSocket request.
const MeshGateHeader = "X-Vineyard-Fleet"

// PublicMeshURL turns a public address as the user typed it ("vineyard.example.com",
// "https://example.com/vineyard", "example.com:8443") into the mesh WebSocket URL
// ("wss://vineyard.example.com/mesh"). Plain http:// becomes ws://, for a proxy on a trusted network.
func PublicMeshURL(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", errors.New("empty public address")
	}
	if !strings.Contains(addr, "://") {
		addr = "https://" + addr
	}
	u, err := url.Parse(addr)
	if err != nil {
		return "", fmt.Errorf("public address %q: %w", addr, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("public address %q: use a host name or an https:// URL", addr)
	}
	if u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("public address %q: use a host name or an https:// URL", addr)
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimSuffix(u.Path, "/")
	if !strings.HasSuffix(u.Path, MeshPath) {
		u.Path += MeshPath
	}
	u.RawPath = ""
	return u.String(), nil
}

// IsPublicAddr reports whether a peer address is a public mesh URL rather than host:port.
func IsPublicAddr(a string) bool {
	return strings.HasPrefix(a, "wss://") || strings.HasPrefix(a, "ws://")
}

// MeshGate is the gate value for one fleet root: hex SHA-256 over a fixed label and the root's
// public key, 128 bits. The label keeps it distinct from the key fingerprints used elsewhere, so a
// fingerprint seen in a log is not the gate.
func MeshGate(root *x509.Certificate) string {
	h := sha256.New()
	h.Write([]byte("vineyard mesh gate\n"))
	h.Write(root.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// MeshGates are the gate values for every root in fleet.crt in dir ("" = the default directory).
func MeshGates(dir string) ([]string, error) {
	roots, err := Roots(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range roots {
		g := MeshGate(r)
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out, nil
}

// SetPeerPublic records a member's public mesh URLs; returns true if that changed anything.
func (c *Config) SetPeerPublic(machineID string, public []string) bool {
	for i, e := range c.Peers {
		if e.MachineID != machineID {
			continue
		}
		if slices.Equal(e.Public, public) {
			return false
		}
		c.Peers[i].Public = append([]string(nil), public...)
		return true
	}
	return false
}
