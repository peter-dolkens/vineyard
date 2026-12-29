package agenttools

import (
	"bytes"
	"encoding/json"
	"log"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/peter-dolkens/vineyard/daemon/internal/mesh"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// transcriptDaemon answers transcript requests with one page whose entries are damaged on the first
// `bad` answers (the checksum is the page's real one).
func transcriptDaemon(t *testing.T, bad int32) (func() (*mesh.Conn, error), *atomic.Int32) {
	var served atomic.Int32
	entries := []json.RawMessage{json.RawMessage(`{"uuid":"a"}`), json.RawMessage(`{"uuid":"b"}`)}
	return func() (*mesh.Conn, error) {
		cli, srv := net.Pipe()
		c := mesh.NewConn(srv)
		go func() {
			_ = c.Send(protocol.Fleet{T: "fleet", Self: "a", Entries: []model.FleetEntry{{Snapshot: model.Snapshot{MachineID: "a"}, Online: true}}})
			for {
				b, err := c.Recv(5e9)
				if err != nil {
					return
				}
				var r protocol.Request
				if json.Unmarshal(b, &r) != nil || r.T != "req" {
					continue
				}
				d := protocol.TranscriptData{Path: "/p", Entries: entries, CRC: protocol.EntriesCRC(entries)}
				if served.Add(1) <= bad {
					d.Entries = []json.RawMessage{json.RawMessage(`{"uuid":"a"}`), json.RawMessage(`{"uuid":"X"}`)}
				}
				data, _ := json.Marshal(d)
				_ = c.Send(protocol.Response{T: "res", ID: r.ID, OK: true, Data: data})
			}
		}()
		return mesh.NewConn(cli), nil
	}, &served
}

func TestDamagedTranscriptPageIsFetchedAgainNeverUsed(t *testing.T) {
	var logs bytes.Buffer
	dial, served := transcriptDaemon(t, 1)
	s := New(Options{Machine: "a", Dial: dial, Log: log.New(&logs, "", 0)})
	d, err := s.readTranscript("a", protocol.TranscriptArgs{Path: "/p"})
	if err != nil {
		t.Fatal(err)
	}
	if string(d.Entries[1]) != `{"uuid":"b"}` || served.Load() != 2 {
		t.Fatalf("got %s after %d requests", d.Entries, served.Load())
	}
	if !strings.Contains(logs.String(), "failed its checksum") {
		t.Fatal("the damaged page was not logged")
	}

	dial, _ = transcriptDaemon(t, 5)
	s = New(Options{Machine: "a", Dial: dial, Log: log.New(&logs, "", 0)})
	if _, err := s.readTranscript("a", protocol.TranscriptArgs{Path: "/p"}); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("a page damaged every time: %v", err)
	}
}
