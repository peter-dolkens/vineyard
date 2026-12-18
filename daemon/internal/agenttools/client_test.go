package agenttools

import (
	"encoding/json"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/mesh"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// fakeDaemon hands the client one end of an in-memory pipe per dial and, after a delay, sends a fleet
// listing the machines in its current list, as the daemon does once its peers' snapshots are in.
type fakeDaemon struct {
	delay time.Duration

	mu       sync.Mutex
	machines []string
	conns    []net.Conn
}

func (d *fakeDaemon) set(machines ...string) {
	d.mu.Lock()
	d.machines = machines
	d.mu.Unlock()
}

func (d *fakeDaemon) dial() (*mesh.Conn, error) {
	cli, srv := net.Pipe()
	d.mu.Lock()
	d.conns = append(d.conns, srv)
	f := protocol.Fleet{T: "fleet", Self: "a"}
	for _, m := range d.machines {
		f.Entries = append(f.Entries, model.FleetEntry{Snapshot: model.Snapshot{MachineID: m}})
	}
	d.mu.Unlock()
	go func() { _, _ = io.Copy(io.Discard, srv) }()
	go func() {
		time.Sleep(d.delay)
		b, _ := json.Marshal(f)
		_, _ = srv.Write(append(b, '\n'))
	}()
	return mesh.NewConn(cli), nil
}

// dropAll closes every server end, as the daemon going away does.
func (d *fakeDaemon) dropAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.conns {
		c.Close()
	}
	d.conns = nil
}

// concurrentFleets calls Fleet from n goroutines at once and returns how many machines each saw.
func concurrentFleets(t *testing.T, c *Client, n int) []int {
	t.Helper()
	got := make([]int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, all, err := c.Fleet()
			if err != nil {
				t.Error(err)
				return
			}
			got[i] = len(all)
		}()
	}
	close(start)
	wg.Wait()
	return got
}

// Parallel tool calls on a fresh client (list_machines next to list_sessions) must all wait for the
// first fleet, not return the empty cache because another call is the one that connected. The same
// holds after the link drops and a new one is opened.
func TestConcurrentCallsWaitForSettle(t *testing.T) {
	d := &fakeDaemon{delay: 200 * time.Millisecond}
	d.set("a", "b")
	c := NewClient(d.dial)
	for i, n := range concurrentFleets(t, c, 8) {
		if n != 2 {
			t.Fatalf("call %d saw %d machines, want 2", i, n)
		}
	}

	d.dropAll()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.mu.Lock()
		gone := c.conn == nil
		c.mu.Unlock()
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("client did not notice the dropped link")
		}
		time.Sleep(10 * time.Millisecond)
	}
	d.set("a", "b", "c")
	for i, n := range concurrentFleets(t, c, 8) {
		if n != 3 {
			t.Fatalf("after reconnect, call %d saw %d machines, want 3", i, n)
		}
	}
}
