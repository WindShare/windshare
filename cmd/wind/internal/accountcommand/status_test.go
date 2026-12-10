package accountcommand

import (
	"math"
	"testing"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account"
)

func TestDescribeAllowance(t *testing.T) {
	t.Parallel()
	resetAt := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	resetSuffix := " · resets " + resetAt.Local().Format("Jan 2 15:04 MST")

	for _, tc := range []struct {
		name     string
		snapshot account.Snapshot
		want     string
	}{
		{
			name: "available default minutes with reset",
			snapshot: account.Snapshot{
				State:                    account.Ready,
				Allowance:                serviceauthority.AllowanceAvailable,
				RemainingBytes:           10 << 30,
				RemainingPrioritySeconds: 600,
				ResetAt:                  resetAt,
			},
			want: "10 GB relay data left · 10m of congestion priority left" + resetSuffix,
		},
		{
			name: "available slightly consumed truncates below full quota",
			snapshot: account.Snapshot{
				State:                    account.Ready,
				Allowance:                serviceauthority.AllowanceAvailable,
				RemainingBytes:           (10 << 30) - 1,
				RemainingPrioritySeconds: 600,
			},
			want: "9.99 GB relay data left · 10m of congestion priority left",
		},
		{
			name: "available fractional gigabytes trim trailing zero",
			snapshot: account.Snapshot{
				State:                    account.Ready,
				Allowance:                serviceauthority.AllowanceAvailable,
				RemainingBytes:           (9 << 30) + (1 << 29),
				RemainingPrioritySeconds: 600,
			},
			want: "9.5 GB relay data left · 10m of congestion priority left",
		},
		{
			name: "available two-decimal gigabytes preserve precision",
			snapshot: account.Snapshot{
				State:                    account.Ready,
				Allowance:                serviceauthority.AllowanceAvailable,
				RemainingBytes:           (9 << 30) + ((45 * (1 << 30)) / 100) + 1,
				RemainingPrioritySeconds: 600,
			},
			want: "9.45 GB relay data left · 10m of congestion priority left",
		},
		{
			name: "available mixed minutes and seconds without reset",
			snapshot: account.Snapshot{
				State:                    account.Ready,
				Allowance:                serviceauthority.AllowanceAvailable,
				RemainingBytes:           5 << 30,
				RemainingPrioritySeconds: 605,
			},
			want: "5 GB relay data left · 10m 5s of congestion priority left",
		},
		{
			name: "priority spent with reset",
			snapshot: account.Snapshot{
				State:          account.Ready,
				Allowance:      serviceauthority.AllowancePrioritySpent,
				RemainingBytes: 5 << 30,
				ResetAt:        resetAt,
			},
			want: "5 GB relay data left · 0s of congestion priority left · standard priority" + resetSuffix,
		},
		{
			name: "spent with reset",
			snapshot: account.Snapshot{
				State:     account.Ready,
				Allowance: serviceauthority.AllowanceSpent,
				ResetAt:   resetAt,
			},
			want: "Daily relay data used up · lowest priority" + resetSuffix,
		},
		{
			name: "stale omits balances and reset",
			snapshot: account.Snapshot{
				State:                    account.Ready,
				Allowance:                serviceauthority.AllowanceStale,
				RemainingBytes:           10_000_000_000,
				RemainingPrioritySeconds: 600,
				ResetAt:                  resetAt,
			},
			want: "Updating relay allowance. Relayed transfers currently have lowest priority.",
		},
		{
			name: "zero allowance fails closed without reset",
			snapshot: account.Snapshot{
				State:                    account.Ready,
				RemainingBytes:           10_000_000_000,
				RemainingPrioritySeconds: 600,
				ResetAt:                  resetAt,
			},
			want: "Relay allowance unavailable.",
		},
		{
			name: "unknown allowance fails closed without reset",
			snapshot: account.Snapshot{
				State:                    account.Ready,
				Allowance:                serviceauthority.Allowance("future_tier"),
				RemainingBytes:           10_000_000_000,
				RemainingPrioritySeconds: 600,
				ResetAt:                  resetAt,
			},
			want: "Relay allowance unavailable.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := Describe(tc.snapshot); got != tc.want {
				t.Fatalf("Describe(%+v) = %q, want %q", tc.snapshot, got, tc.want)
			}
		})
	}
}

func TestFormatPriorityDuration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		seconds uint64
		want    string
	}{
		{0, "0s"},
		{1, "1s"},
		{59, "59s"},
		{60, "1m"},
		{65, "1m 5s"},
		{600, "10m"},
		{605, "10m 5s"},
		{3599, "59m 59s"},
		{3600, "1h"},
		{3605, "1h 5s"},
		{3660, "1h 1m"},
		{3665, "1h 1m 5s"},
		{86400, "24h"},
		{math.MaxUint64, "5124095576030431h 15s"},
	} {
		if got := formatPriorityDuration(tc.seconds); got != tc.want {
			t.Errorf("formatPriorityDuration(%d) = %q, want %q", tc.seconds, got, tc.want)
		}
	}
}
