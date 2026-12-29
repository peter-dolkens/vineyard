package mesh

import (
	"crypto/sha256"
	"encoding/json"
	"hash/crc32"
	"os"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync/fixture"
)

// stream sends a frogmouth-sized machine (25 managed sessions) through a Conn pair for `changes`
// one-line state changes, one per "second", the way a daemon sends its snapshot to a subscribed peer,
// and reports the bytes on the wire and the wall time both ends spent. deltas: snapf once, then snapd
// (else a legacy snapshot per change); compress: the framed, compressed stream (else JSON lines).
func stream(t testing.TB, changes int, deltas, compress bool) (wire, msg int64, took time.Duration) {
	a, b := pair()
	defer a.Close()
	defer b.Close()
	a.SetPriority(true)
	if compress {
		a.StartCompression()
	}
	base := fixture.Snapshot(25)
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		var held *snapsync.State
		for i := 0; i <= changes; i++ {
			line, err := b.Recv(time.Minute)
			if err != nil {
				done <- err
				return
			}
			switch msgType(line) {
			case "snapshot":
				var m protocol.SnapshotMsg
				if err := json.Unmarshal(line, &m); err != nil {
					done <- err
					return
				}
			case "snapf":
				var m protocol.SnapFull
				_ = json.Unmarshal(line, &m)
				if held, err = snapsync.FromFull(m); err != nil {
					done <- err
					return
				}
			case "snapd":
				var d protocol.SnapDelta
				_ = json.Unmarshal(line, &d)
				if held, err = held.Apply(d); err != nil {
					done <- err
					return
				}
			}
		}
		done <- nil
	}()
	var prev *snapsync.State
	var builder snapsync.Builder // as the daemon keeps one for its own snapshots
	s := base
	for i := 0; i <= changes; i++ {
		if i > 0 {
			s = fixture.Tick(s, i)
		}
		if !deltas {
			_ = a.Send(protocol.SnapshotMsg{T: "snapshot", Snapshot: s})
			continue
		}
		st, err := builder.FromSnapshot(s)
		if err != nil {
			t.Fatal(err)
		}
		if prev == nil {
			_ = a.Send(snapsync.Full(fixture.Machine, st))
		} else {
			_ = a.Send(snapsync.Delta(fixture.Machine, prev, st, nil))
		}
		prev = st
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	return a.Stats().WireOut.Load(), a.Stats().MsgOut.Load(), time.Since(start)
}

// The four ways, side by side. Logs the numbers the PR quotes; set VINEYARD_MEASURE=1 for the long
// run (60 changes) instead of a quick one.
func TestMeasureFrogmouthStream(t *testing.T) {
	changes := 10
	if os.Getenv("VINEYARD_MEASURE") != "" {
		changes = 60
	}
	type row struct {
		name             string
		deltas, compress bool
	}
	var legacyWire int64
	for _, r := range []row{{"today: full snapshot per change", false, false}, {"compression only", false, true}, {"deltas only", true, false}, {"deltas + compression", true, true}} {
		wire, msg, took := stream(t, changes, r.deltas, r.compress)
		if !r.deltas && !r.compress {
			legacyWire = wire
		}
		perChange := (wire) / int64(changes+1)
		t.Logf("%-32s %4d changes: %10d bytes on the wire (%9d as JSON), %8d per change on average, %6.1fs at 15 KB/s; %v wall",
			r.name, changes+1, wire, msg, perChange, float64(wire)/15e3, took.Round(time.Millisecond))
		if r.deltas && r.compress && wire*100 > legacyWire {
			t.Fatalf("deltas and compression should cut the bytes a hundredfold: %d against %d", wire, legacyWire)
		}
	}
}

// What the integrity checks cost on the frogmouth-sized snapshot: the state digest (canonical form
// and SHA-256), the catalogue hashes a receiver verifies, and the frame CRC.
func TestMeasureHashingCost(t *testing.T) {
	s := fixture.Snapshot(25)
	st, err := snapsync.FromSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	const n = 20
	t0 := time.Now()
	for i := 0; i < n; i++ {
		_ = snapsync.Digest(st.Tree)
	}
	digest := time.Since(t0) / n
	canon := snapsync.Canonical(st.Tree)
	t0 = time.Now()
	for i := 0; i < n; i++ {
		_ = sha256.Sum256(canon)
	}
	sha := time.Since(t0) / n
	legacy, _ := json.Marshal(s)
	t0 = time.Now()
	for i := 0; i < n; i++ {
		_ = crc32.Checksum(legacy, castagnoli)
	}
	crc := time.Since(t0) / n
	t0 = time.Now()
	for i := 0; i < n; i++ {
		if _, err := snapsync.FromFull(snapsync.Full(fixture.Machine, st)); err != nil {
			t.Fatal(err)
		}
	}
	full := time.Since(t0) / n
	var bl snapsync.Builder
	_, _ = bl.FromSnapshot(s)
	t0 = time.Now()
	for i := 1; i <= n; i++ {
		_, _ = bl.FromSnapshot(fixture.Tick(s, i))
	}
	build := time.Since(t0) / n
	t.Logf("state digest of the %d-byte wire state: %v (of which SHA-256 %v); CRC-32C of the %d-byte legacy snapshot: %v; "+
		"verifying a full snapshot (digest, catalogue hashes, expand): %v; the source's next state after a one-line change (wire shape + digest): %v",
		len(canon), digest, sha, len(legacy), crc, full, build)
}
