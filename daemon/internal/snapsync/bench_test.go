package snapsync

import (
	"encoding/json"
	"testing"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/snapsync/fixture"
)

// The source: one state per change, from a Builder kept across changes.
func BenchmarkSourceState(b *testing.B) {
	s := fixture.Snapshot(25)
	var bl Builder
	for i := 0; i < b.N; i++ {
		s = fixture.Tick(s, i)
		if _, err := bl.FromSnapshot(s); err != nil {
			b.Fatal(err)
		}
	}
}

// A receiver: apply one typical delta to the state the previous one produced.
func BenchmarkReceiverApply(b *testing.B) {
	s := fixture.Snapshot(25)
	var bl Builder
	src, _ := bl.FromSnapshot(s)
	held, err := FromFull(Full("m", src))
	if err != nil {
		b.Fatal(err)
	}
	deltas := make([]deltaT, b.N)
	for i := range deltas {
		s = fixture.Tick(s, i+1)
		next, _ := bl.FromSnapshot(s)
		deltas[i] = Delta("m", src, next, nil)
		src = next
	}
	b.ResetTimer()
	for _, d := range deltas {
		if held, err = held.Apply(d); err != nil {
			b.Fatal(err)
		}
	}
}

// Today: a whole snapshot marshalled at the source and unmarshalled at each receiver.
func BenchmarkLegacyFullSnapshot(b *testing.B) {
	s := fixture.Snapshot(25)
	for i := 0; i < b.N; i++ {
		s = fixture.Tick(s, i)
		raw, _ := json.Marshal(s)
		var x model.Snapshot
		_ = json.Unmarshal(raw, &x)
	}
}
