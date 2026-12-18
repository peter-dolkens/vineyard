package mesh

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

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
