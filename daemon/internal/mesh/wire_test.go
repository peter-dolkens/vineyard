package mesh

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync/fixture"
)

// pair returns two connected Conns over an in-memory pipe.
func pair() (*Conn, *Conn) {
	a, b := net.Pipe()
	return NewConn(a), NewConn(b)
}

func TestCompressedStreamRoundTrips(t *testing.T) {
	a, b := pair()
	defer a.Close()
	defer b.Close()
	snap := fixture.Snapshot(6)
	var want [][]byte
	r := rand.New(rand.NewSource(3))
	big := make([]byte, 200<<10)
	r.Read(big)
	msgs := []any{
		protocol.Ping{T: "ping"}, // before the switch: a plain line
		protocol.SnapshotMsg{T: "snapshot", Snapshot: snap},
	}
	go func() {
		_ = a.Send(msgs[0])
		a.StartCompression()
		_ = a.Send(msgs[1])
		for i := 0; i < 50; i++ {
			switch i % 3 {
			case 0:
				_ = a.Send(protocol.Ping{T: "ping"})
			case 1:
				snap.Seq++
				_ = a.Send(protocol.SnapshotMsg{T: "snapshot", Snapshot: snap})
			case 2: // incompressible
				_ = a.Send(protocol.Response{T: "res", ID: fmt.Sprint(i), OK: true, Data: json.RawMessage(b64String(big[:1000+i*3000]))})
			}
		}
	}()
	// Rebuild what was sent, to compare.
	snap2 := fixture.Snapshot(6)
	add := func(v any) {
		b, _ := json.Marshal(v)
		want = append(want, b)
	}
	add(msgs[0])
	add(msgs[1])
	for i := 0; i < 50; i++ {
		switch i % 3 {
		case 0:
			add(protocol.Ping{T: "ping"})
		case 1:
			snap2.Seq++
			add(protocol.SnapshotMsg{T: "snapshot", Snapshot: snap2})
		case 2:
			add(protocol.Response{T: "res", ID: fmt.Sprint(i), OK: true, Data: json.RawMessage(b64String(big[:1000+i*3000]))})
		}
	}
	for i, w := range want {
		got, err := b.Recv(5 * time.Second)
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		if !bytes.Equal(got, w) {
			t.Fatalf("message %d differs (%d vs %d bytes)", i, len(got), len(w))
		}
	}
	st := a.Stats()
	t.Logf("sent %d message bytes as %d on the wire", st.MsgOut.Load(), st.WireOut.Load())
	if st.WireOut.Load()*3 > st.MsgOut.Load() {
		t.Fatalf("compression saved too little: %d of %d", st.WireOut.Load(), st.MsgOut.Load())
	}
}

func b64String(b []byte) string { return `"` + base64.StdEncoding.EncodeToString(b) + `"` }

// tap sits between two Conns and lets a test change the bytes in flight.
func tap(t *testing.T, mangle func(n int, p []byte)) (*Conn, *Conn) {
	t.Helper()
	a1, a2 := net.Pipe()
	b1, b2 := net.Pipe()
	go func() {
		buf := make([]byte, 32<<10)
		total := 0
		for {
			n, err := a2.Read(buf)
			if err != nil {
				b1.Close()
				return
			}
			mangle(total, buf[:n])
			total += n
			if _, err := b1.Write(buf[:n]); err != nil {
				return
			}
		}
	}()
	go func() { _, _ = io.Copy(a2, b1) }()
	return NewConn(a1), NewConn(b2)
}

// A frame damaged in flight is never handed on: the CRC (or the inflater) catches it and the
// connection closes, so the link reconnects.
func TestCorruptedFrameDropsTheConnection(t *testing.T) {
	marker := len(zMarker) + 1
	flipAt := -1
	a, b := tap(t, func(off int, p []byte) {
		// Flip one bit well inside the first frame's payload.
		if flipAt < 0 && off+len(p) > marker+400 {
			flipAt = marker + 400 - off
			if flipAt >= 0 && flipAt < len(p) {
				p[flipAt] ^= 0x10
			}
		}
	})
	defer a.Close()
	a.StartCompression()
	msg := protocol.SnapshotMsg{T: "snapshot", Snapshot: fixture.Snapshot(2)}
	_ = a.Send(msg)
	_, err := b.Recv(5 * time.Second)
	if err == nil {
		t.Fatal("a corrupted frame was delivered")
	}
	if !errors.Is(err, ErrChecksum) && !strings.Contains(err.Error(), "inflate") && !strings.Contains(err.Error(), "frame") {
		t.Fatalf("unexpected error %v", err)
	}
	select {
	case <-b.Done():
	case <-time.After(time.Second):
		t.Fatal("connection still open after a bad frame")
	}
	t.Logf("detected: %v", err)
}

// A stored (small) frame with a bad checksum is caught the same way.
func TestCorruptedSmallFrameIsCaught(t *testing.T) {
	marker := len(zMarker) + 1
	a, b := tap(t, func(off int, p []byte) {
		at := marker + 10 - off // inside the stored ping frame's payload
		if at >= 0 && at < len(p) {
			p[at] ^= 0x01
		}
	})
	defer a.Close()
	a.StartCompression()
	_ = a.Send(protocol.Ping{T: "ping"})
	if _, err := b.Recv(5 * time.Second); !errors.Is(err, ErrChecksum) {
		t.Fatalf("got %v, want a checksum error", err)
	}
}

// A compressed stream that stalls mid-frame times out like any other and closes.
func TestStalledFrameTimesOut(t *testing.T) {
	x, y := net.Pipe()
	b := NewConn(y)
	go func() {
		_, _ = x.Write([]byte(zMarker + "\n"))
		_, _ = x.Write([]byte{1, 0xC8, 0x01, 0x50}) // a frame header promising 200 bytes, then silence
	}()
	start := time.Now()
	if _, err := b.Recv(300 * time.Millisecond); err == nil {
		t.Fatal("stalled frame delivered")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("stall was not cut off by the idle timeout")
	}
	select {
	case <-b.Done():
	default:
		t.Fatal("connection still open")
	}
	x.Close()
}

// On a peer link, control messages overtake queued bulk sends.
func TestControlGoesBeforeBulk(t *testing.T) {
	x, y := net.Pipe()
	a := NewConn(x)
	a.SetPriority(true)
	far := NewConn(y)
	defer a.Close()
	defer far.Close()
	big := protocol.SnapshotMsg{T: "snapshot", Snapshot: fixture.Snapshot(2)}
	for i := 0; i < 4; i++ {
		_ = a.Send(big) // the first blocks in Write until the far end reads; the rest queue
	}
	time.Sleep(50 * time.Millisecond)
	_ = a.Send(protocol.Ping{T: "ping"})
	time.Sleep(50 * time.Millisecond)
	var order []string
	for i := 0; i < 5; i++ {
		b, err := far.Recv(5 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		order = append(order, msgType(b))
	}
	if order[1] != "ping" {
		t.Fatalf("order %v: the ping waited behind bulk data", order)
	}
}

// Viewer links keep strict order.
func TestViewerLinksKeepOrder(t *testing.T) {
	x, y := net.Pipe()
	a := NewConn(x)
	far := NewConn(y)
	defer a.Close()
	defer far.Close()
	_ = a.Send(protocol.Fleet{T: "fleet"})
	_ = a.Send(protocol.PeersUpdate{T: "peerstatus"})
	for _, want := range []string{"fleet", "peerstatus"} {
		b, err := far.Recv(time.Second)
		if err != nil || msgType(b) != want {
			t.Fatalf("got %s (%v), want %s", b, err, want)
		}
	}
}
