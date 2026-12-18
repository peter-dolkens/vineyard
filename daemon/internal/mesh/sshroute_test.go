package mesh

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// TestHelperSSH is not a test: run as a child with VINEYARD_TEST_SSH=1, it stands in for
// `ssh -W target route`, connecting to target itself and piping stdin and stdout to it. Route
// "denied" fails the way ssh does when the key is refused.
func TestHelperSSH(t *testing.T) {
	if os.Getenv("VINEYARD_TEST_SSH") != "1" {
		t.Skip("helper process")
	}
	args := os.Args
	i := slices.Index(args, "-W")
	if i < 0 || i+3 >= len(args) || args[i+2] != "--" {
		fmt.Fprintln(os.Stderr, "usage: -W target -- route")
		os.Exit(255)
	}
	target, route := args[i+1], args[i+3]
	if route == "denied" {
		fmt.Fprintln(os.Stderr, "peter@bastion: Permission denied (publickey).")
		os.Exit(255)
	}
	c, err := net.Dial("tcp", target)
	if err != nil {
		fmt.Fprintf(os.Stderr, "channel 0: open failed: connect failed: %v\n", err)
		os.Exit(255)
	}
	if route == "drops" { // carries the link for a moment, then gives up the way ssh does
		go func() { _, _ = io.Copy(c, os.Stdin) }()
		go func() { _, _ = io.Copy(os.Stdout, c) }()
		time.Sleep(time.Second)
		fmt.Fprintln(os.Stderr, "Timeout, server bastion not responding.")
		os.Exit(255)
	}
	go func() { _, _ = io.Copy(c, os.Stdin); c.Close() }()
	_, _ = io.Copy(os.Stdout, c)
	os.Exit(0)
}

// fakeSSH makes n run the helper above instead of ssh.
func fakeSSH(n *Node, routes ...string) {
	n.cfg.SSHRoutes = routes
	n.sshCommand = func(args []string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestHelperSSH$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "VINEYARD_TEST_SSH=1")
		return cmd
	}
}

// falcon is out of atelier's direct reach and nobody relays, but atelier has an SSH route into
// falcon's network: it gets there through ssh -W, ahead of falcon's public address. A route whose
// key is refused is skipped for the next one.
func TestSSHRouteBeforePublicAddress(t *testing.T) {
	newMeshDir(t)
	falcon, falconAddr := meshNode(t, "falcon")
	pub := servePublic(t, falcon)
	atelier, atelierAddr := meshNode(t, "atelier", protocol.PeerAddr{MachineID: "falcon", Addr: falconAddr, Public: []string{pub}})
	block(atelier, falconAddr)
	block(falcon, atelierAddr)
	fakeSSH(atelier, "denied", "home-bastion")
	runNodes(t, falcon, atelier)
	atelier.setWantFleet(true)

	waitFor(t, "falcon through the SSH route", func() bool {
		e, ok := atelier.entry("falcon")
		return ok && e.Online && e.Via == "ssh:home-bastion"
	})
}

// A member that can relay still comes first.
func TestRelayBeatsSSHRoute(t *testing.T) {
	newMeshDir(t)
	orchard, orchardAddr := meshNode(t, "orchard")
	forge, forgeAddr := meshNode(t, "forge", protocol.PeerAddr{MachineID: "orchard", Addr: orchardAddr})
	atelier, atelierAddr := meshNode(t, "atelier", protocol.PeerAddr{MachineID: "forge", Addr: forgeAddr}, protocol.PeerAddr{MachineID: "orchard", Addr: orchardAddr})
	block(atelier, orchardAddr)
	block(orchard, atelierAddr)
	fakeSSH(atelier, "home-bastion")
	runNodes(t, orchard, forge, atelier)
	atelier.setWantFleet(true)

	waitFor(t, "orchard through the relay", func() bool {
		e, ok := atelier.entry("orchard")
		return ok && e.Online && e.Via == "relay:forge"
	})
}

// Reaching one member over SSH is enough: the others come through it as relayed links.
func TestSSHRouteThenRelay(t *testing.T) {
	newMeshDir(t)
	orchard, orchardAddr := meshNode(t, "orchard")
	falcon, falconAddr := meshNode(t, "falcon", protocol.PeerAddr{MachineID: "orchard", Addr: orchardAddr})
	atelier, atelierAddr := meshNode(t, "atelier", protocol.PeerAddr{MachineID: "falcon", Addr: falconAddr})
	block(atelier, falconAddr, orchardAddr)
	block(falcon, atelierAddr)
	block(orchard, atelierAddr)
	// Only falcon's address works through the route, as if the bastion sat next to falcon alone.
	fakeSSH(atelier, "home-bastion")
	inner := atelier.sshCommand
	atelier.sshCommand = func(args []string) *exec.Cmd {
		if !slices.Contains(args, falconAddr) {
			args = []string{"-W", falconAddr, "--", "denied"}
		}
		return inner(args)
	}
	runNodes(t, orchard, falcon, atelier)
	atelier.setWantFleet(true)

	waitFor(t, "orchard relayed through falcon", func() bool {
		f, fok := atelier.entry("falcon")
		o, ook := atelier.entry("orchard")
		return fok && f.Online && f.Via == "ssh:home-bastion" && ook && o.Online && o.Via == "relay:falcon"
	})
}

// ssh's own complaint reaches the peer's error, so "Permission denied" is visible in the tooltip.
func TestSSHRouteErrorSaysWhy(t *testing.T) {
	newMeshDir(t)
	atelier, _ := meshNode(t, "atelier")
	fakeSSH(atelier, "denied")
	_, _, err := atelier.dialSSH("falcon", atelier.sshRoutes(), []string{"127.0.0.1:1"})
	if err == nil || !strings.Contains(err.Error(), "Permission denied (publickey)") {
		t.Fatalf("error %v", err)
	}
}

// A route can never be read by ssh as an option.
func TestSSHRouteValidation(t *testing.T) {
	for _, r := range []string{"", "-oProxyCommand=touch /tmp/x", "two words", "tab\there", "new\nline"} {
		if validSSHRoute(r) {
			t.Errorf("%q accepted", r)
		}
	}
	for _, r := range []string{"falcon.example.com", "peter@bastion", "bastion:2222", "home"} {
		if !validSSHRoute(r) {
			t.Errorf("%q refused", r)
		}
	}
	args := sshArgs("bastion", "10.0.0.5:7734")
	if n := len(args); args[n-2] != "--" || args[n-1] != "bastion" || !slices.Contains(args, "BatchMode=yes") {
		t.Fatalf("args %v", args)
	}
}

// When every member that could relay is itself reached over SSH, SSH goes straight to the target
// instead of hairpinning through the relay.
func TestSSHRouteBeforeARelayThatRidesSSH(t *testing.T) {
	newMeshDir(t)
	orchard, orchardAddr := meshNode(t, "orchard")
	falcon, falconAddr := meshNode(t, "falcon", protocol.PeerAddr{MachineID: "orchard", Addr: orchardAddr})
	atelier, atelierAddr := meshNode(t, "atelier", protocol.PeerAddr{MachineID: "falcon", Addr: falconAddr}, protocol.PeerAddr{MachineID: "orchard", Addr: orchardAddr})
	block(atelier, falconAddr, orchardAddr)
	block(falcon, atelierAddr)
	block(orchard, atelierAddr)
	fakeSSH(atelier, "home-bastion")
	runNodes(t, orchard, falcon, atelier)
	atelier.setWantFleet(true)

	waitFor(t, "both machines over the SSH route", func() bool {
		f, fok := atelier.entry("falcon")
		o, ook := atelier.entry("orchard")
		return fok && f.Via == "ssh:home-bastion" && ook && o.Via == "ssh:home-bastion"
	})
}

// A machine our SSH routes cannot reach costs one round of ssh, not one per retry, until something
// says it may be back.
func TestSSHRouteRestsAfterFailing(t *testing.T) {
	newMeshDir(t)
	atelier, _ := meshNode(t, "atelier", protocol.PeerAddr{MachineID: "lapwing", Addr: "127.0.0.1:1"})
	fakeSSH(atelier, "home-bastion")
	runs := 0
	inner := atelier.sshCommand
	atelier.sshCommand = func(args []string) *exec.Cmd { runs++; return inner(args) }
	addrs := []string{"127.0.0.1:1"}

	if _, _, err := atelier.dialSSHFor("lapwing", addrs); err == nil || errors.Is(err, errNoSSH) {
		t.Fatalf("first attempt: %v", err)
	}
	if _, _, err := atelier.dialSSHFor("lapwing", addrs); !errors.Is(err, errNoSSH) || runs != 1 {
		t.Fatalf("retried while resting (%d runs): %v", runs, err)
	}
	// Another member reports lapwing seen since: try again.
	atelier.mu.Lock()
	atelier.wantFleet = true
	atelier.mu.Unlock()
	atelier.applySync(&link{peerID: "forge"}, []model.FleetEntry{{Snapshot: model.Snapshot{MachineID: "lapwing"}, LastSeen: time.Now().Add(time.Second).UnixMilli()}})
	if _, _, err := atelier.dialSSHFor("lapwing", addrs); errors.Is(err, errNoSSH) || runs != 2 {
		t.Fatalf("not retried after being seen (%d runs): %v", runs, err)
	}
	// And when it connects to us itself.
	atelier.mu.Lock()
	atelier.peers["lapwing"].sshFailedAt = time.Now()
	atelier.mu.Unlock()
	ours, theirs := net.Pipe()
	defer theirs.Close()
	atelier.register(&link{conn: NewConn(ours), peerID: "lapwing", role: "peer"}, protocol.Hello{T: "hello", Role: "peer", MachineID: "lapwing", Protocol: protocol.Version})
	atelier.mu.Lock()
	failed := atelier.peers["lapwing"].sshFailedAt
	atelier.mu.Unlock()
	if !failed.IsZero() {
		t.Fatal("still resting after lapwing connected")
	}
	// register saves config and cache in the background; let that finish before the temp dir goes.
	theirs.Close()
	time.Sleep(300 * time.Millisecond)
}

// The route and address that reached a member are remembered, tried first next time, and forgotten
// once a direct address answers.
func TestSSHRouteRemembersWhatWorked(t *testing.T) {
	newMeshDir(t)
	falcon, falconAddr := meshNode(t, "falcon")
	atelier, _ := meshNode(t, "atelier")
	runNodes(t, falcon)
	fakeSSH(atelier, "denied", "home-bastion")
	runs := 0
	inner := atelier.sshCommand
	atelier.sshCommand = func(args []string) *exec.Cmd { runs++; return inner(args) }

	if _, used, err := atelier.dialSSH("falcon", atelier.sshRoutes(), []string{"127.0.0.1:1", falconAddr}); err != nil || used != "ssh:home-bastion" {
		t.Fatalf("first dial: %q %v", used, err)
	}
	atelier.mu.Lock()
	hint := atelier.cfg.SSHLast["falcon"]
	atelier.mu.Unlock()
	if hint != "home-bastion "+falconAddr {
		t.Fatalf("hint %q", hint)
	}
	runs = 0
	tc, _, err := atelier.dialSSH("falcon", atelier.sshRoutes(), []string{"127.0.0.1:1", falconAddr})
	if err != nil || runs != 1 {
		t.Fatalf("second dial took %d runs: %v", runs, err)
	}
	tc.Close()
	tc, used, err := atelier.dialFirst("falcon", []string{falconAddr})
	if err != nil || used != falconAddr {
		t.Fatalf("direct: %q %v", used, err)
	}
	tc.Close()
	atelier.setSSHHint("falcon", "") // as dial does when the direct link registers
	if _, _, ok := atelier.sshHint("falcon"); ok {
		t.Fatal("hint kept after a direct connection")
	}
}

// Away from a member's network its direct addresses only time out. With an SSH history the route
// starts after sshHeadStart instead of after the whole direct timeout.
func TestSSHRouteRacesAHangingDirectAddress(t *testing.T) {
	newMeshDir(t)
	falcon, falconAddr := meshNode(t, "falcon")
	atelier, _ := meshNode(t, "atelier")
	runNodes(t, falcon)
	hang, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hang.Close()
	go func() {
		for {
			c, err := hang.Accept()
			if err != nil {
				return
			}
			defer c.Close() // accept and say nothing: a TLS handshake that never finishes
		}
	}()
	hangAddr := hang.Addr().String()
	fakeSSH(atelier, "home-bastion")
	inner := atelier.sshCommand
	atelier.sshCommand = func(args []string) *exec.Cmd { // the bastion reaches falcon at hangAddr
		args = slices.Clone(args)
		if i := slices.Index(args, hangAddr); i >= 0 {
			args[i] = falconAddr
		}
		return inner(args)
	}
	atelier.setSSHHint("falcon", "home-bastion "+hangAddr)

	start := time.Now()
	tc, used, err := atelier.dialFirst("falcon", []string{hangAddr})
	if err != nil || used != "ssh:home-bastion" {
		t.Fatalf("%q %v", used, err)
	}
	tc.Close()
	if d := time.Since(start); d >= dialTimeout {
		t.Fatalf("took %v: waited for the direct timeout", d)
	}
}

// The far end of an SSH-route link sees a plain TCP connection from the route's host. The hello
// says it rides SSH, so both ends rank it the same and keep the same one of two duplicate links.
func TestSSHRouteLinkIsSSHAtBothEnds(t *testing.T) {
	newMeshDir(t)
	falcon, falconAddr := meshNode(t, "falcon")
	atelier, atelierAddr := meshNode(t, "atelier", protocol.PeerAddr{MachineID: "falcon", Addr: falconAddr})
	block(atelier, falconAddr)
	block(falcon, atelierAddr)
	fakeSSH(atelier, "home-bastion")
	runNodes(t, falcon, atelier)
	atelier.setWantFleet(true)

	waitFor(t, "the link ranked as SSH at both ends", func() bool {
		return linkVia(atelier, "falcon") == "ssh:home-bastion" && linkVia(falcon, "atelier") == "ssh:home-bastion"
	})
}

// When the ssh under a link gives up, the log says why (its exit and last words), not just "EOF".
func TestSSHRouteLogsWhyALinkEnded(t *testing.T) {
	newMeshDir(t)
	falcon, falconAddr := meshNode(t, "falcon")
	atelier, _ := meshNode(t, "atelier")
	var logs strings.Builder
	var mu sync.Mutex
	atelier.opts.Log = log.New(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return logs.Write(p) }), "", 0)
	runNodes(t, falcon)
	fakeSSH(atelier, "drops")
	sshLogAfter.Store(int64(time.Nanosecond))
	defer sshLogAfter.Store(0)
	tc, _, err := atelier.dialSSH("falcon", atelier.sshRoutes(), []string{falconAddr})
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	waitFor(t, "the reason in the log", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(logs.String(), "ssh route drops to "+falconAddr+" exited (exit status 255)") &&
			strings.Contains(logs.String(), "Timeout, server bastion not responding.")
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
