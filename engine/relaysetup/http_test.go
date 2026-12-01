package relaysetup

import (
	"io"
	"math"
	"testing"
	"time"
)

type interruptedBody struct{}

func (interruptedBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestRetryDelayBoundsBeforeDurationConversion(t *testing.T) {
	for _, test := range []struct {
		milliseconds int64
		expected     time.Duration
	}{
		{math.MaxInt64, maximumRetry},
		{math.MinInt64, time.Second},
		{5000, 5 * time.Second},
	} {
		if got := (&apiFailure{RetryMS: test.milliseconds}).delay(); got != test.expected {
			t.Fatalf("retry %d = %s; expected %s", test.milliseconds, got, test.expected)
		}
	}
}

func TestAPIFailureErrorIsAUserFacingSentenceWithoutOperationPrefix(t *testing.T) {
	for _, test := range []struct {
		code, expected string
	}{
		{codeTemporarilyUnavailable, "relay is unreachable or temporarily unavailable"},
		{"invalid_request", "relay reported invalid_request"},
		{"slow_down", "relay reported slow_down"},
	} {
		if got := (&apiFailure{ErrorCode: test.code}).Error(); got != test.expected {
			t.Fatalf("Error() for %q = %q; expected %q", test.code, got, test.expected)
		}
	}
}
