package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// servePublic stands in for n's web app behind a proxy: an HTTP server whose /mesh hands gated
// WebSockets to n, as web.Server does. It returns the mesh URL members are told.
func servePublic(t *testing.T, n *Node) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != config.MeshPath || !n.GateOK(r.Header.Values(config.MeshGateHeader)) {
			http.NotFound(w, r)
			return
		}
		c, err := AcceptWebSocket(w, r)
		if err != nil {
			return
		}
		go n.AcceptPublic(c, "public.test")
	}))
	t.Cleanup(srv.Close)
	u := "ws://" + strings.TrimPrefix(srv.URL, "http://") + config.MeshPath
	n.opts.WebApp = &fakeWebApp{listen: ":0", mesh: u}
	return u
}

func peerPublic(n *Node, id string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if p := n.peers[id]; p != nil {
		return slices.Clone(p.public)
	}
	return nil
}

// falcon's direct address is out of atelier's reach and nobody can relay, but atelier knows
// falcon's public address: it connects there, end to end over fleet TLS, and falcon's hello is the
// one that names it.
func TestPublicAddressIsTheLastResort(t *testing.T) {
	newMeshDir(t)
	falcon, falconAddr := meshNode(t, "falcon")
	pub := servePublic(t, falcon)
	atelier, atelierAddr := meshNode(t, "atelier", protocol.PeerAddr{MachineID: "falcon", Addr: falconAddr, Public: []string{pub}})
	block(atelier, falconAddr)
	block(falcon, atelierAddr) // otherwise falcon heals the link to a direct one, as it should
	runNodes(t, falcon, atelier)
	atelier.setWantFleet(true)

	waitFor(t, "falcon over its public address", func() bool {
		e, ok := atelier.entry("falcon")
		return ok && e.Online && strings.HasPrefix(e.Via, "public:")
	})
	if v := linkVia(falcon, "atelier"); v != "public:public.test" {
		t.Fatalf("falcon sees atelier via %q", v)
	}
	// The public URL never becomes a direct candidate or the primary.
	atelier.mu.Lock()
	p := atelier.peers["falcon"]
	primary, addrs := p.addr, slices.Clone(p.addrs)
	atelier.mu.Unlock()
	if primary != falconAddr || slices.ContainsFunc(addrs, config.IsPublicAddr) {
		t.Fatalf("public URL leaked into direct addresses: %q %v", primary, addrs)
	}
}

// With a member able to relay, the relay wins over the target's public address.
func TestRelayBeatsPublicAddress(t *testing.T) {
	newMeshDir(t)
	orchard, orchardAddr := meshNode(t, "orchard")
	pub := servePublic(t, orchard)
	forge, forgeAddr := meshNode(t, "forge", protocol.PeerAddr{MachineID: "orchard", Addr: orchardAddr})
	atelier, atelierAddr := meshNode(t, "atelier", protocol.PeerAddr{MachineID: "forge", Addr: forgeAddr},
		protocol.PeerAddr{MachineID: "orchard", Addr: orchardAddr, Public: []string{pub}})
	block(atelier, orchardAddr)
	block(orchard, atelierAddr)
	runNodes(t, orchard, forge, atelier)
	atelier.setWantFleet(true)

	waitFor(t, "orchard through the relay", func() bool {
		e, ok := atelier.entry("orchard")
		return ok && e.Online && e.Via == "relay:forge"
	})
}

// A member that hears a machine's public address second-hand passes it on and dials it; the
// machine's own hello is what sets it, and its own hello without one clears it.
func TestPublicAddressSpreadsAndClears(t *testing.T) {
	newMeshDir(t)
	falcon, falconAddr := meshNode(t, "falcon")
	pub := servePublic(t, falcon)
	forge, forgeAddr := meshNode(t, "forge", protocol.PeerAddr{MachineID: "falcon", Addr: falconAddr})
	atelier, _ := meshNode(t, "atelier", protocol.PeerAddr{MachineID: "forge", Addr: forgeAddr})
	runNodes(t, falcon, forge, atelier)
	forge.setWantFleet(true)
	waitFor(t, "forge to learn falcon's public address", func() bool { return slices.Equal(peerPublic(forge, "falcon"), []string{pub}) })
	atelier.setWantFleet(true)
	waitFor(t, "atelier to hear it from forge", func() bool { return slices.Equal(peerPublic(atelier, "falcon"), []string{pub}) })

	// falcon's app stops serving: its next hello says so, and that is believed over forge's news.
	falcon.opts.WebApp = &fakeWebApp{}
	ours, theirs := net.Pipe()
	defer theirs.Close()
	h := falcon.hello("peer")
	if len(h.Public) != 0 {
		t.Fatalf("hello still advertises %v", h.Public)
	}
	atelier.register(&link{conn: NewConn(ours), outbound: true, peerID: "falcon", role: "peer"}, h)
	if got := peerPublic(atelier, "falcon"); len(got) != 0 {
		t.Fatalf("falcon's own hello did not clear its public address: %v", got)
	}
}

// The public route turns away strangers twice: without the gate header the web server says 404,
// and with it but without a fleet certificate the TLS handshake fails (strict: no invites here).
func TestPublicAddressRefusesStrangers(t *testing.T) {
	newMeshDir(t)
	falcon, _ := meshNode(t, "falcon")
	pub := servePublic(t, falcon)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := wsDial(ctx, pub, http.Header{}, "test"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("no gate: %v", err)
	}
	h := http.Header{}
	h.Set(config.MeshGateHeader, "0123456789abcdef0123456789abcdef")
	if _, err := wsDial(ctx, pub, h, "test"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("wrong gate: %v", err)
	}
	// An invite being open must not loosen the public route.
	falcon.mu.Lock()
	falcon.invites["x"] = invite{expires: time.Now().Add(time.Minute)}
	falcon.mu.Unlock()
	for _, g := range falcon.MeshGates() {
		h.Add(config.MeshGateHeader, g)
	}
	ws, err := wsDial(ctx, pub, h, "test")
	if err != nil {
		t.Fatalf("right gate refused: %v", err)
	}
	tc := tls.Client(ws, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13})
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	if err := tc.Handshake(); err == nil {
		// TLS 1.3 reports a missing client certificate on the first read.
		_, err = tc.Read(make([]byte, 1))
		if err == nil {
			t.Fatal("a client without a fleet certificate got through")
		}
	}
	tc.Close()
}

// The WebSocket carries a byte stream faithfully both ways, in frames of every length class.
func TestWebSocketStream(t *testing.T) {
	sizes := []int{1, 125, 126, 65535, 65536, 1 << 20}
	total := 0
	for _, n := range sizes {
		total += n
	}
	got := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := AcceptWebSocket(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		b := make([]byte, total)
		_, _ = io.ReadFull(c, b)
		got <- b
		_, _ = c.Write(b)              // echo in one frame
		_, _ = c.Read(make([]byte, 1)) // until the client goes
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := wsDial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/x", http.Header{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var want []byte
	for _, n := range sizes {
		b := make([]byte, n)
		_, _ = rand.Read(b)
		want = append(want, b...)
		if _, err := c.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	echo := make([]byte, total)
	if _, err := io.ReadFull(c, echo); err != nil {
		t.Fatal(err)
	}
	if b := <-got; !bytes.Equal(b, want) || !bytes.Equal(echo, want) {
		t.Fatalf("stream corrupted: server got %v, echo %v", bytes.Equal(b, want), bytes.Equal(echo, want))
	}
}
