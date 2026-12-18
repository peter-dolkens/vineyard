package mesh

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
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
	var errs []string
	for _, r := range routes {
		for _, t := range targets {
			tc, err := n.dialSSHOne(want, r, t)
			if err == nil {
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
	go func() { _ = cmd.Wait() }()
	return c, nil
}

// sshAddr names an SSH route connection's far end; it is not an IP address.
type sshAddr string

func (a sshAddr) Network() string { return "ssh" }
func (a sshAddr) String() string  { return string(a) }

// cmdConn is a child process's stdout and stdin as a net.Conn. Closing it ends the process.
type cmdConn struct {
	cmd    *exec.Cmd
	r      *os.File
	w      *os.File
	addr   net.Addr
	stderr tailBuffer
	once   sync.Once
}

func (c *cmdConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *cmdConn) Write(p []byte) (int, error) { return c.w.Write(p) }

func (c *cmdConn) Close() error {
	c.once.Do(func() {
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
