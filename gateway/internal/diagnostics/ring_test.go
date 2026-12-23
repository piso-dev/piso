package diagnostics

import (
	"testing"
	"time"
)

func TestRingKeepsOldestFirstAndDropsOldest(t *testing.T) {
	r := New(3)
	base := time.Unix(0, 0).UTC()
	for i := 0; i < 5; i++ {
		r.Add(Entry{Time: base.Add(time.Duration(i) * time.Second), Text: string(rune('a' + i))})
	}
	if r.Len() != 3 {
		t.Fatalf("len %d want 3", r.Len())
	}
	got := r.List()
	if len(got) != 3 || got[0].Text != "c" || got[2].Text != "e" {
		t.Fatalf("got %+v", got)
	}
}

func TestRingDefaults(t *testing.T) {
	r := New(0)
	if r.Len() != 0 {
		t.Fatalf("new ring should be empty")
	}
	r.Info(SubsystemLink, "w", "connected %d", 1)
	e := r.List()[0]
	if e.Level != LevelInfo || e.Subsystem != SubsystemLink || e.Worker != "w" || e.Text != "connected 1" {
		t.Fatalf("got %+v", e)
	}
	if e.Time.IsZero() {
		t.Fatalf("time not set")
	}
}

func TestNilRingIsSafe(t *testing.T) {
	var r *Ring
	r.Info(SubsystemLink, "", "x")
	if r.List() != nil || r.Len() != 0 {
		t.Fatalf("nil ring should be inert")
	}
}
