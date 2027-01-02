package httpretry

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestUpgradeDelay(t *testing.T) {
	now := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{
		{" 30 ", 30 * time.Second}, {"0", 0}, {"-1", 0}, {"+1", 0}, {"1.5", 0}, {"", 0},
		{strings.Repeat("9", 90), time.Duration(math.MaxInt64/int64(time.Second)) * time.Second},
		{strings.Repeat("9", 90) + "x", 0},
		{now.Add(45 * time.Second).Format(http.TimeFormat), 45 * time.Second},
		{now.Add(-time.Second).Format(http.TimeFormat), 0},
	} {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			resp := &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {tc.header}}}
			if got := UpgradeDelay(resp, now); got != tc.want {
				t.Errorf("%d %q = %v, want %v", status, tc.header, got, tc.want)
			}
		}
	}
	denied := &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Retry-After": {"30"}}}
	if delay := UpgradeDelay(denied, now); delay != 0 {
		t.Fatalf("access refusal imposed a cooldown of %v", delay)
	}
}
