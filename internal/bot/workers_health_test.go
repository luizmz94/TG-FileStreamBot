package bot

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestUnhealthyPenaltyDecays(t *testing.T) {
	w := &Worker{}
	if p := w.unhealthyPenalty(); p != 0 {
		t.Fatalf("fresh worker penalty = %v, want 0", p)
	}

	w.RecordFetchFailure()
	if p := w.unhealthyPenalty(); p != unhealthyWeight {
		t.Fatalf("after failure penalty = %v, want %v", p, float64(unhealthyWeight))
	}

	// Pretend the failure happened longer ago than the decay window.
	atomic.StoreInt64(&w.metrics.LastFailureUnixNano, time.Now().Add(-unhealthyDecay-time.Second).UnixNano())
	if p := w.unhealthyPenalty(); p != 0 {
		t.Fatalf("expired streak penalty = %v, want 0", p)
	}
	if cf := w.GetConsecutiveFailures(); cf != 0 {
		t.Fatalf("expired streak reports %d consecutive failures, want 0", cf)
	}
	if mf := w.GetMetadataFailures(); mf != 1 {
		t.Fatalf("lifetime failures = %d, want 1", mf)
	}

	// A new failure re-penalizes immediately (streak continues at 2).
	w.RecordFetchFailure()
	if p := w.unhealthyPenalty(); p != 2*unhealthyWeight {
		t.Fatalf("re-failure penalty = %v, want %v", p, float64(2*unhealthyWeight))
	}

	w.RecordFetchSuccess()
	if p := w.unhealthyPenalty(); p != 0 {
		t.Fatalf("after success penalty = %v, want 0", p)
	}
}
