package mesh

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// SSH routes. A machine can list SSH destinations that put it on another network (config sshRoutes):
// a bastion, or a host behind a `cloudflared access ssh` ProxyCommand. When a member answers on no
// direct address and no member can relay, the daemon runs `ssh -W <member address> <route>` and uses
// ssh's stdin and stdout as the connection, with the fleet TLS handshake end to end inside it. SSH
// and whatever proxy it uses only ever carry ciphertext; ~/.ssh/config decides how ssh gets there.
//
// It has to work with nobody at the keyboard (BatchMode): a key the daemon's service can use without
// a passphrase prompt, and a ProxyCommand that needs no browser. Reaching one member is enough; the
// rest come through it as relayed links. Routes are tried after direct addresses and relays, before
// public addresses, one ssh process per attempt, and the process lives exactly as long as the link.

// sshMaxTargets bounds how many of a member's addresses are tried through each route.
const sshMaxTargets = 4

// sshAttempt bounds one attempt: ssh, its proxy, the forward and the fleet handshake.
const sshAttempt = 20 * time.Second

// sshRoutes are this machine's valid SSH routes.
func (n *Node) sshRoutes() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	for _, r := range n.cfg.SSHRoutes {
		if validSSHRoute(r) {
			out = append(out, r)
		}
	}
	return out
}

// validSSHRoute refuses anything ssh could read as an option or that is not one word.
func validSSHRoute(r string) bool {
	return r != "" && !strings.HasPrefix(r, "-") && !strings.ContainsFunc(r, func(c rune) bool { return c <= ' ' || c == 0x7f })
}

// sshArgs is the ssh command line for reaching target through route.
func sshArgs(route, target string) []string {
	return []string{
		"-o", "BatchMode=yes", // never prompt: there is nobody to answer
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=30", // under the idle limit of proxies such as Cloudflare (100 s)
		"-o", "ServerAliveCountMax=3",
		"-o", "ClearAllForwardings=yes",
		"-T", "-a", "-x",
		"-W", target,
		"--", route,
	}
}

// dialSSH tries each route with each of the member's first few addresses, one at a time, and returns
// the fleet TLS connection to want ("" = any member) inside the first that works. used is
// "ssh:<route>".
func (n *Node) dialSSH(want string, routes, addrs []string) (*tls.Conn, string, error) {
	var targets []string
	for _, a := range addrs {
		if !config.IsPublicAddr(a) && len(targets) < sshMaxTargets {
			targets = append(targets, a)
		}
	}
	if len(targets) == 0 {
		return nil, "", errors.New("no address to reach through an SSH route")
	}
	// What worked last time goes first: a member's address list often starts with one that only
	// answers on another network.
	if hr, ht, ok := n.sshHint(want); ok {
		routes = moveFirst(routes, hr)
		targets = moveFirst(targets, ht)
	}
	var errs []string
	for _, r := range routes {
		for _, t := range targets {
			tc, err := n.dialSSHOne(want, r, t)
			if err == nil {
				n.setSSHHint(want, r+" "+t)
				return tc, "ssh:" + r, nil
			}
			errs = append(errs, fmt.Sprintf("ssh %s to %s: %v", r, t, err))
		}
	}
	return nil, "", errors.New(strings.Join(errs, "; "))
}

func (n *Node) dialSSHOne(want, route, target string) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sshAttempt)
	defer cancel()
	c, err := n.startSSH(route, target)
	if err != nil {
		return nil, err
	}
	tc := tls.Client(c, n.client())
	if err := tc.HandshakeContext(ctx); err != nil {
		c.Close()
		if msg := c.stderrTail(); msg != "" {
			return nil, fmt.Errorf("%v (ssh: %s)", err, msg)
		}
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

// sshLogAfter overrides, for tests, how long an ssh must have run for its end to be logged (0:
// sshAttempt).
var sshLogAfter atomic.Int64

// startSSH starts ssh (or the test stand-in) and wraps its stdin and stdout as a connection.
func (n *Node) startSSH(route, target string) (*cmdConn, error) {
	args := sshArgs(route, target)
	var cmd *exec.Cmd
	if n.sshCommand != nil {
		cmd = n.sshCommand(args)
	} else {
		cmd = exec.Command("ssh", args...)
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	c := &cmdConn{cmd: cmd, r: outR, w: inW, addr: sshAddr("ssh:" + route + "/" + target)}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, &c.stderr
	if err := cmd.Start(); err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	inR.Close() // the child holds its own copies
	outW.Close()
	started := time.Now()
	// An ssh that ends sooner than this was a dial attempt, whose error carries its output already.
	logAfter := time.Duration(sshLogAfter.Load())
	if logAfter == 0 {
		logAfter = sshAttempt
	}
	go func() {
		err := cmd.Wait()
		// A link that rode this ssh only says "EOF" or "i/o timeout"; what ssh (and any ProxyCommand,
		// such as cloudflared) said on the way out is the reason. Dial failures report it already.
		if time.Since(started) < logAfter {
			return
		}
		how := "exited"
		if c.closing.Load() {
			how = "was closed by this daemon"
		}
		if err != nil {
			how += " (" + err.Error() + ")"
		}
		tail := c.stderrTail()
		if tail == "" {
			tail = "no output"
		}
		n.logf("ssh route %s to %s %s after %s: %s", route, target, how, time.Since(started).Round(time.Second), tail)
	}()
	return c, nil
}

// sshAddr names an SSH route connection's far end; it is not an IP address.
type sshAddr string

func (a sshAddr) Network() string { return "ssh" }
func (a sshAddr) String() string  { return string(a) }

// cmdConn is a child process's stdout and stdin as a net.Conn. Closing it ends the process.
type cmdConn struct {
	cmd     *exec.Cmd
	r       *os.File
	w       *os.File
	addr    net.Addr
	stderr  tailBuffer
	once    sync.Once
	closing atomic.Bool // Close was called: the daemon ended it, not ssh
}

func (c *cmdConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *cmdConn) Write(p []byte) (int, error) { return c.w.Write(p) }

func (c *cmdConn) Close() error {
	c.once.Do(func() {
		c.closing.Store(true)
		c.w.Close()
		c.r.Close()
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
	})
	return nil
}

func (c *cmdConn) stderrTail() string { return c.stderr.String() }

func (c *cmdConn) LocalAddr() net.Addr  { return sshAddr("ssh") }
func (c *cmdConn) RemoteAddr() net.Addr { return c.addr }

// Pipes support deadlines where the platform can poll them (not on Windows); the fleet handshake's
// context bounds the wait there.
func (c *cmdConn) SetDeadline(t time.Time) error {
	return errors.Join(c.r.SetReadDeadline(t), c.w.SetWriteDeadline(t))
}
func (c *cmdConn) SetReadDeadline(t time.Time) error  { return c.r.SetReadDeadline(t) }
func (c *cmdConn) SetWriteDeadline(t time.Time) error { return c.w.SetWriteDeadline(t) }

// tailBuffer keeps the last few hundred bytes written to it (ssh's stderr), for error messages.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > 512 {
		b.buf = b.buf[len(b.buf)-512:]
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(strings.ReplaceAll(string(b.buf), "\n", " "))
}

// errNoSSH: no SSH route to try for this peer (none configured, or resting after a failure).
var errNoSSH = errors.New("no SSH route to try")

// sshRetryAfter bounds how long a peer's SSH routes rest after failing to reach it, should none of
// the events that clear sshFailedAt come first. Checked only when a dial happens anyway.
const sshRetryAfter = 30 * time.Minute

// dialSSHFor tries our SSH routes to want's addresses, unless they failed to reach it recently and
// nothing suggests it has come back: a machine that is off then costs one round of ssh, not one per
// retry. want "" (any member) is never rested.
func (n *Node) dialSSHFor(want string, addrs []string) (*tls.Conn, string, error) {
	routes := n.sshRoutes()
	if len(routes) == 0 || len(addrs) == 0 {
		return nil, "", errNoSSH
	}
	n.mu.Lock()
	p := n.peers[want]
	if p != nil && !p.sshFailedAt.IsZero() && time.Since(p.sshFailedAt) < sshRetryAfter {
		n.mu.Unlock()
		return nil, "", errNoSSH
	}
	n.mu.Unlock()
	tc, used, err := n.dialSSH(want, routes, addrs)
	if p != nil {
		n.mu.Lock()
		if err != nil {
			p.sshFailedAt = time.Now()
		} else {
			p.sshFailedAt = time.Time{}
		}
		n.mu.Unlock()
	}
	return tc, used, err
}

// relaysOnlyViaSSH reports whether every member that could relay to target is itself linked over one
// of our SSH routes. A relay would then cost an SSH tunnel anyway (askRelay opens a fresh connection
// to it), so SSH straight to the target skips a hop and does not depend on the relay staying up.
func (n *Node) relaysOnlyViaSSH(target string) bool {
	if len(n.sshRoutes()) == 0 {
		return false
	}
	cands := n.relayCandidates(target)
	if len(cands) == 0 {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range cands {
		if c.link == nil || !strings.HasPrefix(c.link.via, "ssh:") {
			return false
		}
	}
	return true
}

// dialIndirect reaches a peer none of whose direct addresses answered (directErr), in order: a relay
// through a member, our SSH routes, the peer's public URLs. SSH routes go first when every member
// that could relay is itself reached over SSH (relaysOnlyViaSSH). A dial about to give up on relays
// waits for members still being dialled, so a relay gets its chance when watching starts. It stops
// early once the peer is linked some other way.
func (n *Node) dialIndirect(p *peerState, addrs, public []string, directErr error) (net.Conn, string, error) {
	errs := []string{trimErr(directErr)}
	done := func(c net.Conn, via string) (net.Conn, string, error) {
		n.logf("peer %s: no direct address answered (%v); connecting %s", p.id, trimErr(directErr), describeHow(via))
		n.mu.Lock()
		if r, ok := strings.CutPrefix(via, "relay:"); ok {
			p.lastRelay = r
		}
		n.mu.Unlock()
		return c, via, nil
	}
	// The peer may link to us while this runs (over its own SSH route, say): then each step left is
	// a connection dial would only drop, and the steps can take a while (ssh, waiting for members).
	linked := func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		return p.link != nil
	}
	relay := func() (net.Conn, string, bool) {
		if linked() {
			return nil, "", false
		}
		rc, r, err := n.viaRelay(p.id)
		if err != nil {
			errs = append(errs, err.Error())
			return nil, "", false
		}
		return rc, "relay:" + r, true
	}
	sshTried := false
	ssh := func() (net.Conn, string, bool) {
		sshTried = true
		if linked() {
			return nil, "", false
		}
		tc, used, err := n.dialSSHFor(p.id, addrs)
		if err != nil {
			if !errors.Is(err, errNoSSH) {
				errs = append(errs, err.Error())
			}
			return nil, "", false
		}
		return tc, used, true
	}
	if n.relaysOnlyViaSSH(p.id) {
		if c, v, ok := ssh(); ok {
			return done(c, v)
		}
	}
	if c, v, ok := relay(); ok {
		return done(c, v)
	}
	if n.hasLastResort(public) && n.waitForRelays(p.id) {
		// Members that were still being dialled are up now: one of them may relay after all.
		if !sshTried && n.relaysOnlyViaSSH(p.id) {
			if c, v, ok := ssh(); ok {
				return done(c, v)
			}
		}
		if c, v, ok := relay(); ok {
			return done(c, v)
		}
	}
	if !sshTried {
		if c, v, ok := ssh(); ok {
			return done(c, v)
		}
	}
	if n.dialFilter != nil {
		public = n.dialFilter(public)
	}
	if len(public) > 0 && !linked() {
		tc, u, err := n.dialPublic(p.id, public)
		if err == nil {
			return done(tc, publicVia(u))
		}
		errs = append(errs, err.Error())
	}
	return nil, "", errors.New(strings.Join(errs, "; "))
}

// describeHow says how an indirect link runs, for the log.
func describeHow(via string) string {
	if r, ok := strings.CutPrefix(via, "relay:"); ok {
		return "relaying through " + r
	}
	return describeLastResort(via)
}

// sshHeadStart is how long direct addresses have to themselves before a member last reached over
// an SSH route is dialled through it as well. On the member's own network a direct address answers
// well inside it, and ssh never starts.
const sshHeadStart = time.Second

func moveFirst(list []string, s string) []string {
	if i := slices.Index(list, s); i > 0 {
		out := append([]string{s}, list[:i]...)
		return append(out, list[i+1:]...)
	}
	return list
}

// sshHint is the route and address that last reached want through an SSH route, if any.
func (n *Node) sshHint(want string) (route, target string, ok bool) {
	if want == "" {
		return "", "", false
	}
	n.mu.Lock()
	h := n.cfg.SSHLast[want]
	n.mu.Unlock()
	route, target, ok = strings.Cut(h, " ")
	return route, target, ok && validSSHRoute(route) && target != ""
}

// setSSHHint records (h != "") or forgets (h == "") how want was last reached over SSH.
func (n *Node) setSSHHint(want, h string) {
	if want == "" {
		return
	}
	n.mu.Lock()
	if n.cfg.SSHLast[want] == h {
		n.mu.Unlock()
		return
	}
	if h == "" {
		delete(n.cfg.SSHLast, want)
	} else {
		if n.cfg.SSHLast == nil {
			n.cfg.SSHLast = map[string]string{}
		}
		n.cfg.SSHLast[want] = h
	}
	n.mu.Unlock()
	if err := n.saveConfig(); err != nil {
		n.logf("save config: %v", err)
	}
}

// dialFirst is a member's own addresses, raced against our SSH route to it when that is how it was
// last reached: away from its network, the direct addresses only time out, and waiting for them
// (and for relays) is what made SSH links slow to come up. Direct gets sshHeadStart to itself; the
// first to connect wins and the other is closed. Without an SSH history it is plain dialDirect.
func (n *Node) dialFirst(want string, addrs []string) (*tls.Conn, string, error) {
	if _, _, ok := n.sshHint(want); !ok || len(n.sshRoutes()) == 0 {
		return n.dialDirect(want, addrs)
	}
	type result struct {
		tc   *tls.Conn
		used string
		err  error
	}
	direct := make(chan result, 1)
	go func() {
		tc, used, err := n.dialDirect(want, addrs)
		direct <- result{tc, used, err}
	}()
	var directErr error
	select {
	case r := <-direct:
		if r.err == nil {
			return r.tc, r.used, nil
		}
		directErr, direct = r.err, nil
	case <-time.After(sshHeadStart):
	}
	viaSSH := make(chan result, 1)
	go func() {
		tc, used, err := n.dialSSHFor(want, addrs)
		viaSSH <- result{tc, used, err}
	}()
	var sshErr error
	for direct != nil || viaSSH != nil {
		var r result
		fromDirect := false
		select {
		case r = <-direct:
			fromDirect, direct = true, nil
		case r = <-viaSSH:
			viaSSH = nil
		}
		if r.err != nil {
			if fromDirect {
				directErr = r.err
			} else {
				sshErr = r.err
			}
			continue
		}
		for _, rest := range []chan result{direct, viaSSH} { // close the loser when it lands
			if rest != nil {
				go func() {
					if o := <-rest; o.tc != nil {
						o.tc.Close()
					}
				}()
			}
		}
		return r.tc, r.used, nil
	}
	if sshErr != nil && !errors.Is(sshErr, errNoSSH) {
		return nil, "", fmt.Errorf("%w; %v", directErr, sshErr)
	}
	return nil, "", directErr
}

// helloOver is our peer hello for outbound link l, saying so when l rides one of our SSH routes.
func (n *Node) helloOver(l *link) protocol.Hello {
	h := n.hello("peer")
	if r, ok := strings.CutPrefix(l.via, "ssh:"); ok {
		h.SSHRoute = r
	}
	return h
}
