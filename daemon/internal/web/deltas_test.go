package web

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/mesh"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync/fixture"
)

type counter struct {
	r io.Reader
	n int
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += n
	return n, err
}

// stream opens /api/events and returns a reader of its messages and the bytes that crossed the wire.
func stream(t *testing.T, url string, cookie *http.Cookie, query string, gz bool) (next func() []byte, wire *counter) {
	t.Helper()
	req, _ := http.NewRequest("GET", url+"/api/events"+query, nil)
	req.AddCookie(cookie)
	req.Header.Set("Accept-Encoding", map[bool]string{true: "gzip, br", false: "identity"}[gz]) // set by hand: no transparent decoding
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if got := res.Header.Get("Content-Encoding") == "gzip"; got != gz {
		t.Fatalf("gzip = %v, want %v", got, gz)
	}
	wire = &counter{r: res.Body}
	var body io.Reader = wire
	if gz {
		if body, err = gzip.NewReader(wire); err != nil {
			t.Fatal(err)
		}
	}
	br := bufio.NewReader(body)
	return func() []byte {
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("stream ended: %v", err)
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				return []byte(data)
			}
		}
	}, wire
}

// TestBrowsersGetDeltas runs a frogmouth-sized machine through the server to a page that takes deltas
// and one loaded from an older version, and checks what each ends up with and what it cost.
func TestBrowsersGetDeltas(t *testing.T) {
	a, b := net.Pipe()
	daemon := mesh.NewConn(b)
	go func() { // whatever the bridge says (pings)
		for {
			if _, err := daemon.Recv(time.Minute); err != nil {
				return
			}
		}
	}()
	devices := NewDevices(t.TempDir() + "/web-devices.json")
	token, _, err := devices.Add("phone")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Bridge: NewBridge(func() (*mesh.Conn, error) { return mesh.NewConn(a), nil }, func(string, ...any) {}), Devices: devices, Pairing: NewPairing()})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(ts.CloseClientConnections)
	cookie := &http.Cookie{Name: deviceCookie, Value: token}

	next, wire := stream(t, ts.URL, cookie, "?deltas=1", true)
	oldNext, oldWire := stream(t, ts.URL, cookie, "", false)

	snap := fixture.Snapshot(25)
	snap.Epoch = "ep1"
	if err := daemon.Send(protocol.Fleet{T: "fleet", Self: "falcon", Entries: []model.FleetEntry{{Snapshot: snap, Online: true, Via: "direct"}}}); err != nil {
		t.Fatal(err)
	}
	read := func(next func() []byte, want ...string) (string, []byte) {
		for {
			m := next()
			var env protocol.Envelope
			_ = json.Unmarshal(m, &env)
			for _, w := range want {
				if env.T == w {
					return w, m
				}
			}
		}
	}
	page := &snapsync.Viewer{}
	apply := func(kind string, m []byte) *model.FleetEntry {
		e, resync := page.Handle(kind, m)
		if resync != nil || e == nil {
			t.Fatalf("page could not use the %s: %v", kind, resync)
		}
		return e
	}
	_, m := read(next, "fleet")
	var fleet struct {
		Entries []json.RawMessage   `json:"entries"`
		Streams []protocol.SnapFull `json:"streams"`
	}
	if json.Unmarshal(m, &fleet) != nil || len(fleet.Entries) != 0 || len(fleet.Streams) != 1 {
		t.Fatalf("fleet: %d entries, %d streams", len(fleet.Entries), len(fleet.Streams))
	}
	raw, _ := json.Marshal(fleet.Streams[0])
	apply("snapf", raw)
	read(oldNext, "fleet")
	first, oldFirst := wire.n, oldWire.n

	// The daemon's stream: whole once (which these pages already have), then deltas.
	prev, err := snapsync.FromSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	meta := &protocol.EntryMeta{Online: true, Via: "ssh:falcon"}
	f := snapsync.Full(snap.MachineID, prev)
	f.Meta = meta
	_ = daemon.Send(f)
	kind, m := read(next, "snapf", "snapd")
	if kind != "snapd" || len(m) > 1000 {
		t.Fatalf("a state the page holds was sent again: %s of %d bytes", kind, len(m))
	}
	if e := apply(kind, m); e.Via != "ssh:falcon" {
		t.Fatalf("metadata not passed on: %+v", e.Via)
	}
	read(oldNext, "update")

	const ticks = 5
	before, oldBefore := wire.n, oldWire.n
	for i := 1; i <= ticks; i++ {
		snap = fixture.Tick(snap, i)
		st, err := snapsync.FromSnapshot(snap)
		if err != nil {
			t.Fatal(err)
		}
		d := snapsync.Delta(snap.MachineID, prev, st, nil)
		d.Meta = meta
		_ = daemon.Send(d)
		prev = st
		kind, m := read(next, "snapf", "snapd")
		if kind != "snapd" {
			t.Fatalf("tick %d came as %s", i, kind)
		}
		got, _ := json.Marshal(apply(kind, m).Snapshot)
		want, _ := json.Marshal(snap)
		if string(got) != string(want) {
			t.Fatalf("tick %d: the page's snapshot differs from the daemon's", i)
		}
		_, m = read(oldNext, "update")
		var u protocol.Update
		_ = json.Unmarshal(m, &u)
		if got, _ := json.Marshal(u.Entry.Snapshot); string(got) != string(want) {
			t.Fatalf("tick %d: an older page's snapshot differs from the daemon's", i)
		}
	}
	perTick, oldPerTick := (wire.n-before)/ticks, (oldWire.n-oldBefore)/ticks
	t.Logf("fleet %d bytes (was %d); per change %d bytes (was %d)", first, oldFirst, perTick, oldPerTick)
	if perTick > 2000 || first > 400_000 {
		t.Fatalf("too much traffic: fleet %d bytes, per change %d", first, perTick)
	}

	// The source restarts: a new epoch cannot be a delta.
	snap.Epoch, snap.Seq = "ep2", 1
	st, _ := snapsync.FromSnapshot(snap)
	_ = daemon.Send(snapsync.Full(snap.MachineID, st))
	if kind, m = read(next, "snapf", "snapd"); kind != "snapf" {
		t.Fatalf("a restarted source came as %s", kind)
	}
	apply(kind, m)

	// A page that joins late starts from the same state and follows on.
	late, _ := stream(t, ts.URL, cookie, "?deltas=1&resync=test", true)
	_, m = read(late, "fleet")
	_ = json.Unmarshal(m, &fleet)
	if len(fleet.Streams) != 1 || fleet.Streams[0].Epoch != "ep2" || fleet.Streams[0].Dig != st.Digest {
		t.Fatal("a late page did not get the current state")
	}
}

func TestAnswersAreCompressed(t *testing.T) {
	big := strings.Repeat(`{"type":"assistant","text":"grapes"}`, 200)
	h := compressed(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			writeJSON(w, 200, map[string]string{"data": big})
		case "/small":
			writeJSON(w, 200, map[string]bool{"ok": true})
		case "/image":
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, big)
		case "/none":
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	for _, c := range []struct {
		path, accept string
		gz           bool
		status       int
	}{
		{"/big", "gzip, deflate, br", true, 200}, {"/big", "", false, 200}, {"/big", "gzip;q=0", false, 200},
		{"/small", "gzip", false, 200}, {"/image", "gzip", false, 200}, {"/none", "gzip", false, 304},
	} {
		req := httptest.NewRequest("GET", c.path, nil)
		req.Header.Set("Accept-Encoding", c.accept)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if got := w.Header().Get("Content-Encoding") == "gzip"; got != c.gz || w.Code != c.status {
			t.Errorf("%s with %q: gzip %v, status %d", c.path, c.accept, got, w.Code)
		}
		if c.gz {
			zr, err := gzip.NewReader(w.Body)
			if err != nil {
				t.Fatal(err)
			}
			var out map[string]string
			if json.NewDecoder(zr).Decode(&out) != nil || out["data"] != big {
				t.Errorf("%s did not survive compression", c.path)
			}
		}
	}
}
