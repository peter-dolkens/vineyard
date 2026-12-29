//go:build !windows

package mesh

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// logBuffer captures a node's log.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(n *Node) *logBuffer {
	lb := &logBuffer{}
	n.opts.Log = log.New(lb, "", 0)
	n.upgrade.logf = n.logf
	return lb
}

// A damaged file chunk is refused before it is written; the sender's retry goes through. A resumed
// transfer whose held part differs from the sender's is refused and dropped.
func TestPutFileChunkChecksumAndResume(t *testing.T) {
	n := newTestNode(t, "m1")
	logs := captureLog(n)
	data := []byte(strings.Repeat("0123456789abcdef", 1024)) // 16 KB
	sum := sha256.Sum256(data)
	base := protocol.PutFileArgs{ID: "transfer-crc1", SessionID: testSession, Name: "f.bin", Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	chunk := func(off, end int) protocol.PutFileArgs {
		a := base
		a.Offset = int64(off)
		a.Data = base64.StdEncoding.EncodeToString(data[off:end])
		a.CRC = protocol.ChunkCRC(data[off:end])
		a.Done = end == len(data)
		return a
	}
	if _, err := n.putFile(chunk(0, 4096)); err != nil {
		t.Fatal(err)
	}
	// Damaged in flight: the data changed, the CRC did not.
	bad := chunk(4096, 8192)
	damaged := append([]byte(nil), data[4096:8192]...)
	damaged[100] ^= 1
	bad.Data = base64.StdEncoding.EncodeToString(damaged)
	if _, err := n.putFile(bad); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("damaged chunk: %v", err)
	}
	if !strings.Contains(logs.String(), "failed its checksum") {
		t.Fatal("damaged chunk not logged")
	}
	// The retry, resuming with a correct prefix, continues where the receiver is.
	good := chunk(4096, 8192)
	good.Prefix = protocol.PrefixSHA256(data[:4096])
	if _, err := n.putFile(good); err != nil {
		t.Fatalf("resume with the right prefix: %v", err)
	}
	// A resume whose prefix does not match what is held: refused, and the transfer is gone.
	wrong := chunk(8192, 12288)
	wrong.Prefix = protocol.PrefixSHA256(bytes.Repeat([]byte{'x'}, 8192))
	if _, err := n.putFile(wrong); err == nil || !strings.Contains(err.Error(), "resume check failed") {
		t.Fatalf("resume with a wrong prefix: %v", err)
	}
	if !strings.Contains(logs.String(), "resume refused") {
		t.Fatal("refused resume not logged")
	}
	if _, err := n.putFile(chunk(8192, 12288)); err == nil || !strings.Contains(err.Error(), "start again at offset 0") {
		t.Fatalf("the refused transfer should be gone: %v", err)
	}
	// Starting over works end to end.
	for off := 0; off < len(data); off += 4096 {
		if _, err := n.putFile(chunk(off, off+4096)); err != nil {
			t.Fatalf("restart at %d: %v", off, err)
		}
	}
}

// Upgrade chunks: the same per-chunk check, the same resume check; an upload that took longer than
// staleAfter per chunk is not dropped while its own sender continues, and a drop is logged.
func TestUpgradeChunkChecksumResumeAndStaleness(t *testing.T) {
	n := newTestNode(t, "zebra")
	logs := captureLog(n)
	bin := fakeBinary()
	sum := sha256.Sum256(bin)
	sha := hex.EncodeToString(sum[:])
	base := protocol.UpgradeArgs{Version: "9.9.9-fake", SHA256: sha, Size: int64(len(bin))}
	chunk := func(off, end int) protocol.UpgradeArgs {
		a := base
		a.Offset = int64(off)
		a.Data = base64.StdEncoding.EncodeToString(bin[off:end])
		a.CRC = protocol.ChunkCRC(bin[off:end])
		return a
	}
	q := len(bin) / 4
	if _, err := sendChunk(t, n, chunk(0, q)); err != nil {
		t.Fatal(err)
	}
	bad := chunk(q, 2*q)
	bad.CRC = "00000000"
	if _, err := sendChunk(t, n, bad); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("damaged upgrade chunk: %v", err)
	}
	// A slow link: the next chunk comes long after staleAfter, from the same sender. It goes on.
	n.upgrade.mu.Lock()
	n.upgrade.cur[sha].touched = time.Now().Add(-staleAfter - time.Minute)
	n.upgrade.mu.Unlock()
	if res, err := sendChunk(t, n, chunk(q, 2*q)); err != nil || res.Received != int64(2*q) {
		t.Fatalf("slow sender's next chunk refused: %v %+v", err, res)
	}
	// Resume with a prefix that does not match the staged bytes: refused and dropped, and logged.
	wrong := chunk(2*q, 3*q)
	wrong.Prefix = protocol.PrefixSHA256(make([]byte, 2*q))
	if _, err := sendChunk(t, n, wrong); err == nil || !strings.Contains(err.Error(), "resume check failed") {
		t.Fatalf("bad resume: %v", err)
	}
	// Start over, and resume properly after a "lost" response.
	if _, err := sendChunk(t, n, chunk(0, q)); err != nil {
		t.Fatal(err)
	}
	right := chunk(q, 2*q)
	right.Prefix = protocol.PrefixSHA256(bin[:q])
	if _, err := sendChunk(t, n, right); err != nil {
		t.Fatalf("good resume: %v", err)
	}
	// A newcomer after a real stall takes over, and the drop is logged.
	n.upgrade.mu.Lock()
	n.upgrade.cur[sha].touched = time.Now().Add(-staleAfter - time.Second)
	n.upgrade.mu.Unlock()
	if _, err := sendChunk(t, n, chunk(0, q)); err != nil {
		t.Fatalf("newcomer after a stall: %v", err)
	}
	for _, want := range []string{"failed its checksum", "resume of", "dropping the upload"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, logs.String())
		}
	}
}

// The dist sender resumes a push that fails part way, with the prefix check, instead of giving up.
func TestResumeOffsetParsing(t *testing.T) {
	for _, c := range []struct {
		msg      string
		off, sz  int
		want     int
		retrying bool
	}{
		{"request timed out", 65536, 1 << 20, 65536, true},
		{"offset mismatch: have 131072 bytes, got chunk at 65536", 65536, 1 << 20, 131072, true},
		{"chunk at offset 65536 arrived damaged (checksum differs); send it again", 65536, 1 << 20, 65536, true},
		{"resume check failed: the 65536 bytes already received differ from the sender's; start again at offset 0", 65536, 1 << 20, 0, true},
		{"refusing to downgrade", 0, 1 << 20, 0, false},
	} {
		if got := retryableChunk(c.msg); got != c.retrying {
			t.Errorf("%q retryable = %v", c.msg, got)
		}
		if c.retrying {
			if got := resumeOffset(c.msg, c.off, c.sz); got != c.want {
				t.Errorf("%q resumes at %d, want %d", c.msg, got, c.want)
			}
		}
	}
}

// A transcript page carries the CRC of its entries as they arrive (after a relay's re-encoding, with
// HTML characters escaped), and HashTo gives the SHA-256 of a whole download.
func TestTranscriptChecksums(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "projects", "-w", "s.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, "{\"uuid\":\"e%d\", \"text\":\"<b>&amp; %d</b>\"}\n", i, i)
	}
	b.WriteString("not json\n")
	_ = os.WriteFile(path, []byte(b.String()), 0o600)
	n := &Node{opts: Options{ClaudeDir: dir}}
	raw, err := n.readTranscript(protocol.TranscriptArgs{Path: path, Lines: 1000})
	if err != nil {
		t.Fatal(err)
	}
	// Through a relay: the response is decoded and encoded again.
	res, _ := json.Marshal(protocol.Response{T: "res", ID: "x", OK: true, Data: raw})
	var r protocol.Response
	_ = json.Unmarshal(res, &r)
	res2, _ := json.Marshal(r)
	_ = json.Unmarshal(res2, &r)
	var d protocol.TranscriptData
	if err := json.Unmarshal(r.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.CRC == "" || protocol.EntriesCRC(d.Entries) != d.CRC {
		t.Fatalf("page checksum %q does not match its entries after a relay", d.CRC)
	}
	// A damaged entry no longer matches.
	d.Entries[3] = json.RawMessage(strings.Replace(string(d.Entries[3]), "e3", "e4", 1))
	if protocol.EntriesCRC(d.Entries) == d.CRC {
		t.Fatal("a damaged page passes its checksum")
	}
	d.Entries[3] = json.RawMessage(strings.Replace(string(d.Entries[3]), "e4", "e3", 1))

	raw, err = n.readTranscript(protocol.TranscriptArgs{Path: path, HashTo: d.Offset})
	if err != nil {
		t.Fatal(err)
	}
	var h protocol.TranscriptData
	_ = json.Unmarshal(raw, &h)
	if h.SHA256 == "" || h.SHA256 != protocol.EntriesSHA256(d.Entries) {
		t.Fatalf("whole-transcript digest %q does not match the entries downloaded", h.SHA256)
	}
	if _, err := n.readTranscript(protocol.TranscriptArgs{Path: path, HashTo: d.Offset - 3}); err == nil {
		t.Fatal("a digest up to the middle of a line was given")
	}
}
