package lanescheduling

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestResponsePipeline(t *testing.T) {
	var scenarios struct {
		Pipeline struct {
			Bytes  uint64
			Queues []struct {
				Name                                               string
				PendingBytes                                       uint64
				LatencyMs, SpacingMs, Pending, AgeMs, MinMs, MaxMs int
			}
			Stream struct {
				Bytes                                         uint64
				Blocks, LatencyMs, ServiceMs, Parallel, MaxMs int
			}
		}
	}
	data, err := os.ReadFile("../../../testdata/transfer/delivery.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &scenarios); err != nil {
		t.Fatal(err)
	}
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	start := time.Unix(1, 0)
	for _, q := range scenarios.Pipeline.Queues {
		t.Run(q.Name, func(t *testing.T) {
			var w ReceiveWindow
			now := start
			reserve := func(bytes uint64) *ReceivePermit {
				p := w.TryReserve(bytes, now)
				if p == nil {
					t.Fatal("pipeline did not refill")
				}
				return p
			}
			deliver := func(p *ReceivePermit, delay int) {
				now = now.Add(ms(delay))
				p.Complete(now)
				p.Close()
			}
			sample := scenarios.Pipeline.Bytes
			deliver(reserve(sample), q.LatencyMs)
			first, second := reserve(sample), reserve(sample)
			deliver(first, q.LatencyMs)
			deliver(second, q.SpacingMs)
			var pending []*ReceivePermit
			for range q.Pending {
				pending = append(pending, reserve(q.PendingBytes))
			}
			initial := w.EstimateQueue(now)
			now = now.Add(ms(q.AgeMs))
			if got := w.EstimateQueue(now); got < ms(q.MinMs) || got > ms(q.MaxMs) || got >= initial {
				t.Fatalf("queue after shared wait: %v, initially %v", got, initial)
			}
			for _, p := range pending {
				p.Close()
			}
			if w.EstimateQueue(now) != 0 {
				t.Fatal("cancelled work still charged")
			}
			large := w.TryReserve(1<<20, now)
			defer large.Close()
			if w.EstimateQueue(now.Add(ms(q.AgeMs))) != InitialBlockTime {
				t.Fatal("small replies discounted a pending bulk request")
			}
		})
	}
	t.Run("short replies fill a distant link without granting service evidence", func(t *testing.T) {
		r := scenarios.Pipeline.Stream
		var w ReceiveWindow
		type reply struct {
			permit *ReceivePermit
			due    time.Time
		}
		var pending []reply
		now, free := start, start
		for left := r.Blocks; left > 0; left-- {
			for len(pending) < min(left, r.Parallel) && w.Available() {
				if ready := now.Add(ms(r.LatencyMs)); ready.After(free) {
					free = ready
				}
				free = free.Add(ms(r.ServiceMs))
				pending = append(pending, reply{w.TryReserve(r.Bytes, now), free})
			}
			if len(pending) == 0 {
				t.Fatal("pipeline stalled")
			}
			next := pending[0]
			pending = pending[1:]
			now = next.due
			next.permit.Complete(now)
			next.permit.Close()
			if w.Load(now).Evidence != DeliveryResponse {
				t.Fatal("single replies authorized service")
			}
		}
		if elapsed := now.Sub(start); elapsed > ms(r.MaxMs) {
			t.Fatalf("underfilled pipeline took %v", elapsed)
		}
		now = now.Add(2 * EvidenceLifetime)
		cold := w.TryReserve(r.Bytes, now)
		defer cold.Close()
		if w.Available() {
			t.Fatal("idle lane reused the old window")
		}
	})
}
