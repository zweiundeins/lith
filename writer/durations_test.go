package writer

import (
	"testing"
	"time"
)

// The times keep the last maxDurations batches, also past the wrap, and
// take memory for the batches there were.
func TestDurationsGrow(t *testing.T) {
	var r durations
	if last, p99 := r.get(); last != 0 || p99 != 0 {
		t.Fatalf("empty: %v, %v", last, p99)
	}
	for i := range 3*maxDurations + 5 {
		r.add(time.Duration(i + 1))
		if i == 2 && cap(r.d) > 16 {
			t.Fatalf("room for %d batches after 3", cap(r.d))
		}
		n := min(i+1, maxDurations)
		wantP99 := time.Duration(i + 1 - n + (n*99+99)/100)
		if last, p99 := r.get(); last != time.Duration(i+1) || p99 != wantP99 {
			t.Fatalf("after %d batches: last %v, p99 %v, want %v and %v", i+1, last, p99, i+1, wantP99)
		}
	}
	if len(r.d) != maxDurations {
		t.Fatalf("%d batches kept", len(r.d))
	}
}
