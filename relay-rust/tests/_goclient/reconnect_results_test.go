package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type reconnectResult struct {
	elapsed time.Duration
	err     error
}

type operationSamples struct {
	attempts  int
	successes []time.Duration
	failures  map[string]int
}

type reconnectResults map[string]*operationSamples

func (results reconnectResults) run(t *testing.T, requests []reconnectRequest) {
	outcomes := make([]reconnectResult, len(requests))
	var ready, done sync.WaitGroup
	ready.Add(len(requests))
	start := make(chan struct{})
	var released time.Time
	for i, req := range requests {
		done.Go(func() {
			ready.Done()
			<-start
			ctx, cancel := context.WithDeadline(t.Context(), released.Add(operationTimeout))
			defer cancel()
			err := req.call(ctx)
			outcomes[i] = reconnectResult{time.Since(released), err}
		})
	}
	ready.Wait()
	released = time.Now()
	close(start)
	done.Wait()
	for i, req := range requests {
		samples := results[req.operation]
		if samples == nil {
			samples = &operationSamples{failures: make(map[string]int)}
			results[req.operation] = samples
		}
		samples.attempts++
		if result := outcomes[i]; result.err == nil {
			samples.successes = append(samples.successes, result.elapsed)
		} else {
			samples.failures[reconnectFailure(t, req.operation, result.err)]++
		}
	}
}

func reconnectFailure(t *testing.T, operation string, err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if dial, ok := errors.AsType[*relayv2.WebSocketDialError](err); ok {
		switch dial.StatusCode {
		case 0:
			// A full TCP backlog and an HTTP refusal both look like a
			// missing status. Keep the failing transport operation visible.
			stage := "upgrade"
			if op, ok := errors.AsType[*net.OpError](dial); ok {
				stage = "tcp_" + op.Op
			}
			if errno, ok := errors.AsType[syscall.Errno](dial); ok {
				return fmt.Sprintf("%s_errno_%d", stage, errno)
			}
			return stage + "_no_response"
		case http.StatusServiceUnavailable:
			return "http_503"
		}
	}
	if refusal, ok := errors.AsType[*relayv2.RelayError](err); ok {
		switch refusal.Code {
		case v2.ErrorAdmission:
			return "relay_admission"
		case v2.ErrorAccessUnavailable:
			return "access_unavailable"
		}
	}
	t.Errorf("unexpected %s failure: %v", operation, err)
	return "unexpected"
}

func (results reconnectResults) report(t *testing.T, phase string) {
	for _, operation := range []string{"RESUME", "REGISTER", "JOIN", "STOP"} {
		samples := results[operation]
		if samples == nil {
			continue
		}
		successes := samples.successes
		slices.Sort(successes)
		t.Logf("event=reconnect_results phase=%s operation=%s attempts=%d success=%d success_pct=%.2f p50=%s p95=%s p99=%s failures=%v",
			phase, operation, samples.attempts, len(successes), 100*float64(len(successes))/float64(samples.attempts),
			percentile(successes, 50), percentile(successes, 95), percentile(successes, 99), samples.failures)
	}
}

func percentile(sorted []time.Duration, p int) string {
	if len(sorted) == 0 {
		return "n/a"
	}
	// Nearest rank keeps the tail observable even for short exploratory runs.
	return sorted[(len(sorted)*p-1)/100].Round(time.Microsecond).String()
}

// Each topology owns a fresh process. All setup and repair calls must succeed,
// so only measured requests can contribute to these cumulative refusal counters.
func reportReconnectLoad(t *testing.T, log *childLog) {
	const summaryTimeout = 75 * time.Second
	offset := len(log.String())
	deadline := time.After(summaryTimeout)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-deadline:
			t.Fatal("no node_load_summary after reconnect wave")
		case <-ticker.C:
			for line := range strings.SplitSeq(log.String()[offset:], "\n") {
				if !strings.Contains(line, "node_load_summary") {
					continue
				}
				var event struct{ Fields map[string]any }
				if json.Unmarshal([]byte(line), &event) != nil || event.Fields["event"] != "node_load_summary" {
					continue
				}
				reportLoadFields(t, event.Fields)
				return
			}
		}
	}
}

func reportLoadFields(t *testing.T, fields map[string]any) {
	// Pool totals and admission_refusals_total overlap these deciding gates.
	var refusals []string
	for _, prefix := range []string{"http_request", "attempt_rate", "control_global", "control_source",
		"sender_global", "sender_source", "receiver_global", "receiver_source", "public_sender", "public_receiver",
		"resident_global", "resident_anonymous_source", "resident_principal", "share_actor"} {
		key := prefix + "_refusals_total"
		count, ok := fields[key].(float64)
		if !ok {
			t.Fatalf("missing %s in node_load_summary, rebuild relay-native", key)
		}
		refusals = append(refusals, fmt.Sprintf("%s=%.0f", prefix, count))
	}
	t.Logf("event=reconnect_refusals %s", strings.Join(refusals, " "))
	var limits []string
	for _, key := range []string{"http_request_limit", "control_anonymous_limit", "control_source_anonymous_limit",
		"sender_anonymous_limit", "sender_source_anonymous_limit", "receiver_anonymous_limit", "receiver_source_anonymous_limit",
		"public_connection_limit", "public_sender_limit", "resident_anonymous_limit", "resident_anonymous_source_limit"} {
		limits = append(limits, fmt.Sprintf("%s=%v", key, fields[key]))
	}
	t.Logf("event=reconnect_limits %s", strings.Join(limits, " "))
}
