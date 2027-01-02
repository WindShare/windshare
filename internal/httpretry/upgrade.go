// Package httpretry interprets server cooldowns without choosing a client's
// retry budget or retaining the failed request.
package httpretry

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// UpgradeDelay applies only to capacity refusals during a WebSocket upgrade.
// Protocol refusals after upgrade are scoped to their own operation.
func UpgradeDelay(response *http.Response, now time.Time) time.Duration {
	if response.StatusCode != http.StatusTooManyRequests && response.StatusCode != http.StatusServiceUnavailable {
		return 0
	}
	value := strings.TrimSpace(response.Header.Get("Retry-After"))
	if value != "" && strings.Trim(value, "0123456789") == "" {
		// ParseUint saturates on range overflow. Clamp before converting seconds
		// to nanoseconds so a large valid delay cannot become an immediate retry.
		seconds, _ := strconv.ParseUint(value, 10, 64)
		return time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
	}
	date, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	return max(0, date.Sub(now))
}
