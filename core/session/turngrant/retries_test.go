package turngrant

import (
	"testing"
	"time"

	p "github.com/windshare/windshare/core/session/protocolsession"
)

func TestIssuerRetryBudgetAndDemand(t *testing.T) {
	var retries IssuerRetries
	now := time.Unix(100, 0)
	const id = "home"
	for i, delay := range []time.Duration{
		2 * time.Second, 10 * time.Second, 30 * time.Second,
		5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 30 * time.Minute,
	} {
		if got := retries.Failed(id, now); got != delay {
			t.Fatalf("failure %d delay %v, want %v", i+1, got, delay)
		}
		now = now.Add(delay)
		if due, slow := retries.Deferred(id, p.TURNAll, now.Add(-time.Millisecond)); !due.Equal(now) || slow != (i >= 3) {
			t.Fatalf("wrong deadline or demand for attempt %d: %v, slow=%v", i+1, due, slow)
		}
		if due, _ := retries.Deferred(id, p.TURNParallel, now); due.IsZero() != (i < 3) {
			t.Fatalf("parallel eligibility after %d failures: %v", i+1, due)
		}
		if due, _ := retries.Deferred(id, p.TURNAll, now); !due.IsZero() {
			t.Fatalf("missed due probe after %d failures", i+1)
		}
	}
	if delay := retries.Failed("other", now); delay != 2*time.Second {
		t.Fatal("different service inherited exhausted retries")
	}
	retries.Succeeded(id)
	if delay := retries.Failed(id, now); delay != 2*time.Second {
		t.Fatal("successful probe did not restore fast retries")
	}
}
