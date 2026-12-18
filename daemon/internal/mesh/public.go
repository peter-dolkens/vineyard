package mesh

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
)

// Public mesh addresses (config/publicmesh.go). A machine whose web app runs behind a public HTTPS
// address serves the mesh there too, as a WebSocket; its hello names the URL and members pass it on.
// Dialling a machine tries, in order: its direct addresses, a relay through a member we hold a direct
// or public link to, and only then its public URLs. Whatever carries it, the fleet TLS handshake runs
// end to end, and only the strict configuration is offered: no invite can be redeemed this way.

// maxPublic bounds how many public URLs one machine may advertise.
const maxPublic = 4

// relayed: the link is spliced by another member (tunnel.go).
func (l *link) relayed() bool { return strings.HasPrefix(l.via, "relay:") }

// public: the link runs over a public mesh URL.
func (l *link) public() bool { return strings.HasPrefix(l.via, "public:") }

// viaRank orders links to the same peer, lower first: direct; an SSH route that ends at one of the
// two machines (the dialler ran ssh straight to the other one, a single hop); relayed; any other SSH
// route; public. Both ends must agree on it, or each keeps a different one of two duplicates and both
// close: so it looks only at what both ends see alike, the via and the two machine ids.
func (n *Node) viaRank(l *link) int {
	switch {
	case l.via == "":
		return 0
	case l.relayed():
		return 2
	case strings.HasPrefix(l.via, "ssh:"):
		if sshRouteEndsAt(strings.TrimPrefix(l.via, "ssh:"), n.cfg.MachineID, l.peerID) {
			return 1
		}
		return 3
	}
	return 4
}

// sshRouteEndsAt reports whether an SSH route names one of the machines with these ids: by its id or the
// id's short name, ignoring any user@. A relay needs a third member's links as well; such a route
// needs nothing but the two ends.
func sshRouteEndsAt(route string, ids ...string) bool {
	if i := strings.LastIndexByte(route, '@'); i >= 0 {
		route = route[i+1:]
	}
	route = strings.TrimSuffix(strings.ToLower(route), ".")
	if route == "" {
		return false
	}
	for _, id := range ids {
		id = strings.ToLower(id)
		if id != "" && (route == id || route == config.ShortName(id)) {
			return true
		}
	}
	return false
}

// describeLastResort says how a last-resort link runs, for the log.
func describeLastResort(via string) string {
	if r, ok := strings.CutPrefix(via, "ssh:"); ok {
		return "through SSH route " + r
	}
	return "over its public address " + strings.TrimPrefix(via, "public:")
}

// cleanPublic keeps only well-formed public URLs, at most maxPublic.
func cleanPublic(in []string) []string {
	var out []string
	for _, u := range in {
		if config.IsPublicAddr(u) && len(u) < 512 && !slices.Contains(out, u) && len(out) < maxPublic {
			out = append(out, u)
		}
	}
	return out
}

// publicSelf is what our hello advertises: the mesh URL of our public address, while the web app
// that serves it is running. Must be called without n.mu held.
func (n *Node) publicSelf() []string {
	if n.opts.WebApp == nil {
		return nil
	}
	if st := n.opts.WebApp.Status(); st.Mesh != "" {
		return []string{st.Mesh}
	}
	return nil
}

// MeshGates are the values a public mesh request must carry (config.MeshGates); nil if fleet.crt
// cannot be read.
func (n *Node) MeshGates() []string {
	g, err := config.MeshGates(n.opts.Dir)
	if err != nil {
		return nil
	}
	return g
}

// GateOK reports whether any of the values presented matches one of our gates.
func (n *Node) GateOK(values []string) bool {
	for _, g := range n.MeshGates() {
		for _, v := range values {
			for _, part := range strings.Split(v, ",") {
				if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(part)), []byte(g)) == 1 {
					return true
				}
			}
		}
	}
	return false
}

// dialPublic tries each public URL in turn (no racing: this is the last resort) and returns the
// fleet-TLS connection inside the first WebSocket that reaches want ("" = any member).
func (n *Node) dialPublic(want string, urls []string) (*tls.Conn, string, error) {
	gates := n.MeshGates()
	if len(gates) == 0 {
		return nil, "", errors.New("no fleet root to open a public address with")
	}
	h := http.Header{}
	for _, g := range gates {
		h.Add(config.MeshGateHeader, g)
	}
	var errs []string
	for _, u := range urls {
		tc, err := n.dialPublicOne(want, u, h)
		if err == nil {
			return tc, u, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", u, err))
	}
	return nil, "", errors.New(strings.Join(errs, "; "))
}

func (n *Node) dialPublicOne(want, u string, h http.Header) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout+helloTimeout)
	defer cancel()
	ws, err := wsDial(ctx, u, h, n.opts.Version)
	if err != nil {
		return nil, err
	}
	tc := tls.Client(ws, n.client())
	if err := tc.HandshakeContext(ctx); err != nil {
		ws.Close()
		return nil, err
	}
	if want != "" {
		if id, _, ierr := identityOf(tc.ConnectionState()); ierr == nil && id.id != "" && id.id != want {
			tc.Close()
			return nil, fmt.Errorf("reached %s instead", id.id)
		}
	}
	return tc, nil
}

// publicVia names a link over public URL u in peer status ("public:<host>").
func publicVia(u string) string {
	if p, err := url.Parse(u); err == nil && p.Host != "" {
		return "public:" + p.Host
	}
	return "public:" + u
}

// AcceptPublic serves a connection that arrived over our public address (the web app's /mesh
// WebSocket). It owns c. Strict TLS only: a client without a fleet certificate cannot join here.
func (n *Node) AcceptPublic(c net.Conn, host string) {
	tc := tls.Server(c, n.strict())
	_ = tc.SetDeadline(time.Now().Add(helloTimeout))
	if err := tc.Handshake(); err != nil {
		c.Close()
		return
	}
	_ = tc.SetDeadline(time.Time{})
	n.route(tc, "public:"+host)
}

// waitForRelays holds a dial that is about to fall back to a public address while other members are
// still being dialled (watching just started and every peer is dialled at once), so a relay through
// one of them gets its chance first. Returns whether any of them came up, making a relay worth
// asking again. Bounded by one dial attempt's worth of time.
func (n *Node) waitForRelays(target string) bool {
	deadline := time.Now().Add(dialTimeout + helloTimeout)
	n.mu.Lock()
	if p := n.peers[target]; p != nil {
		p.lastResort = true // peers waiting here do not wait on each other
	}
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		if p := n.peers[target]; p != nil {
			p.lastResort = false
		}
		n.mu.Unlock()
	}()
	for {
		n.mu.Lock()
		pending, linked := false, false
		for id, q := range n.peers {
			if id == target {
				continue
			}
			if q.link != nil && !q.link.relayed() {
				linked = true
			} else if q.dialing && !q.lastResort {
				pending = true
			}
		}
		n.mu.Unlock()
		if !pending || time.Now().After(deadline) {
			return linked
		}
		time.Sleep(100 * time.Millisecond)
	}
}
