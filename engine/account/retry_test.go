package account

import (
	"math"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
)

func TestRateLimitAdviceIsSeparateFromSchedulerBackoff(t *testing.T) {
	for _, test := range []struct {
		seconds, advice uint64
		wait            time.Duration
	}{
		{0, 0, MaximumRetry},
		{10, 10, MaximumRetry},
		{600, 600, 10 * time.Minute},
		{7200, 7200, maxRateLimitSeconds * time.Second},
		{math.MaxUint64, 0, maxRateLimitSeconds * time.Second},
	} {
		err := Rejected.failure(&fault{Kind: "rate_limited", RetryAfter: test.seconds})
		issue := DescribeFailure(err)
		fields := diagnostics.Fields{}
		issue.AddDiagnosticFields(fields)
		if issue.RetryAfterSeconds != test.advice || fields["retry_after_seconds"].Uint() != test.advice ||
			rateLimitDelay(MaximumRetry, err) != test.wait {
			t.Errorf("authority wait %d: issue=%+v fields=%v delay=%s", test.seconds, issue, fields, rateLimitDelay(MaximumRetry, err))
		}
	}
	other := DescribeFailure(&fault{Kind: "nickname_cooldown", RetryAfter: 45})
	if other.Code != FailureNicknameCooldown || other.RetryAfterSeconds != 0 {
		t.Fatalf("nickname policy inherited a request limit: %+v", other)
	}
}

func TestRefreshWaitSurvivesChangingRateLimitAdvice(t *testing.T) {
	config, initial := accountFixture(t)
	synctest.Test(t, func(t *testing.T) {
		issuedAt, start := config.Now(), time.Now()
		config.Now = func() time.Time { return issuedAt.Add(time.Since(start)) }
		record := cachedRecord(initial)
		record.Ticket = ""
		config.Store = &MemoryStore{record: record}
		var requests atomic.Int32
		config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
			return accountReply(t, http.StatusTooManyRequests, fault{
				Kind: "rate_limited", RetryAfter: uint64(46 - requests.Add(1)),
			}), nil
		})
		service := testService(t, config)
		closeView := service.ObserveAccount()
		synctest.Wait()
		status, _ := service.Snapshot()
		if status.Recovery != WaitForRetry || status.Failure.RetryAfterSeconds != 45 || status.RetryAt.Sub(config.Now()) != 45*time.Second {
			t.Fatalf("missing scheduled limit: %+v", status)
		}
		time.Sleep(time.Second)
		_, err := service.RefreshOnce(t.Context())
		after, _ := service.Snapshot()
		receipt := ResolveCommandFailure(err, after)
		if receipt.Recovery != WaitForRetry || receipt.RetryAfterSeconds != 44 || !after.Equal(status) || requests.Load() != 2 {
			t.Fatalf("explicit refresh lost or replaced the scheduled retry: %+v %+v", receipt, after)
		}
		after.Failure = receipt.Failure
		if after.Equal(status) {
			t.Fatal("snapshot equality ignored a changed wait")
		}
		closeView()
		synctest.Wait()
		idle, _ := service.Snapshot()
		if idle.Recovery != RetryLater || ResolveCommandFailure(err, idle).Recovery != RetryLater {
			t.Fatal("promised a retry without an active observer")
		}
	})
}

func TestBackgroundRenewalDistinguishesRevocationFromAccountBlock(t *testing.T) {
	config, issued := accountFixture(t)
	replacement := otherAccount(t, config, issued)
	for _, reason := range []string{denialCredentialRevoked, denialAccountBlocked} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := config
				issuedAt, start := config.Now(), time.Now()
				cfg.Now = func() time.Time { return issuedAt.Add(time.Since(start)) }
				record := cachedRecord(issued)
				record.Ticket = ""
				cfg.Store = &MemoryStore{record: record}
				var requests atomic.Int32
				cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
					if requests.Add(1) == 1 {
						return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: reason}), nil
					}
					if reason == denialCredentialRevoked {
						return accountReply(t, http.StatusOK, replacement), nil
					}
					return accountReply(t, http.StatusOK, issued), nil
				})
				service := testService(t, cfg)
				defer service.ObserveAccount()()
				synctest.Wait()
				status, _ := service.Snapshot()
				if status.State != Denied || status.Failure.Code != denialCode(reason) || status.Recovery == WaitForRetry {
					t.Fatalf("unexpected refusal: %+v", status)
				}
				time.Sleep(MaximumRetry)
				synctest.Wait()
				if reason == denialCredentialRevoked {
					if requests.Load() != 1 || !status.RetryAt.IsZero() {
						t.Fatalf("revoked device renewed: requests=%d retry=%s", requests.Load(), status.RetryAt)
					}
					next := cachedRecord(replacement)
					next.Ticket = ""
					if _, err := cfg.Store.Update(t.Context(), func(Record) (Record, error) { return next, nil }); err != nil {
						t.Fatal(err)
					}
					time.Sleep(PollInterval)
					synctest.Wait()
				}
				after, _ := service.Snapshot()
				if requests.Load() != 2 || after.State != Ready || (after.Credential != status.Credential) != (reason == denialCredentialRevoked) {
					t.Fatalf("renewal did not recover: requests=%d status=%+v", requests.Load(), after)
				}
			})
		})
	}
}
