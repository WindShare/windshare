package account

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

func TestShareAuthorizationDuringUncertainProfileEdit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cached bool
		delay  time.Duration
	}{
		{"cached ticket", true, outcomeCheckTimeout / 2},
		{"previous profile", false, outcomeCheckTimeout / 2},
		{"renewal outlives check", false, outcomeCheckTimeout + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, issued := accountFixture(t)
			synctest.Test(t, func(t *testing.T) {
				stream, streamErr := diagnostics.NewStream(64, nil)
				if streamErr != nil {
					t.Fatal(streamErr)
				}
				config.Diagnostics = stream.Sink()
				issued.Profile = Profile{Revision: 1, Nickname: Nickname{Value: "Original"}}
				record := cachedRecord(issued)
				record.Profile = issued.Profile
				if !tc.cached {
					record.Ticket = ""
				}
				config.Store = &MemoryStore{record: record}
				var edits, requests atomic.Int32
				config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/v1/accounts/profile/nickname":
						edits.Add(1)
						return nil, context.DeadlineExceeded
					case ticketPath:
						requests.Add(1)
						select {
						case <-req.Context().Done():
							return nil, req.Context().Err()
						case <-time.After(tc.delay):
							return accountReply(t, http.StatusOK, issued), nil
						}
					default:
						t.Errorf("unexpected request: %s", req.URL.Path)
						return nil, context.Canceled
					}
				})
				s := testService(t, config)
				before, _ := s.Snapshot()
				start := time.Now()
				done := make(chan error, 1)
				ctx := WithOperationID(t.Context(), "edit-1")
				go func() { done <- s.SetNickname(ctx, before.Account, "New") }()
				synctest.Wait()
				// The share can arrive after the outcome check has already started.
				if requests.Load() != 1 {
					t.Fatal("missing profile lookup")
				}
				shareStart := time.Now()
				share := s.NewShareAuthorization(t.Context())
				defer share.Close()
				source := share.Source("primary")
				if tc.cached {
					requireBearer(t, source, issued.Ticket)
					if elapsed := time.Since(shareStart); elapsed != 0 {
						t.Fatalf("cached share waited %v for profile recovery", elapsed)
					}
				} else if auth := source.ReserveRegistrationAuthorization(); auth.State != serviceauthority.AdmissionExpired {
					t.Fatalf("unexpected initial authorization: %s", auth.State.Name())
				}
				err := <-done
				if !errors.Is(err, context.DeadlineExceeded) || remoteOutcome(err) != Unconfirmed || time.Since(start) != min(tc.delay, outcomeCheckTimeout) {
					t.Fatalf("edit lost its outcome or timeout: %v after %v", err, time.Since(start))
				}
				time.Sleep(tc.delay - time.Since(start))
				synctest.Wait()
				if edits.Load() != 1 || requests.Load() != 1 {
					t.Fatalf("profile edits=%d ticket lookups=%d, want one each", edits.Load(), requests.Load())
				}
				requireBearer(t, source, issued.Ticket)
				after, _ := s.Snapshot()
				if after.State != Ready || after.Profile != before.Profile || ResolveCommandFailure(err, after).Recovery != CheckChange {
					t.Fatalf("renewal changed the unresolved edit: state=%s profile=%v", after.State, after.Profile)
				}
				var reused bool
				for _, event := range drainDiagnostics(stream) {
					if event.Name() == "account_refresh_reused_profile_lookup" {
						p := event.Payload()
						reused = p.Get("reused").Bool() && p.Get("operation_id").Text() == "edit-1"
					}
				}
				if reused != (tc.delay > outcomeCheckTimeout) {
					t.Fatalf("unexpected renewal handoff: reused=%v", reused)
				}
			})
		})
	}
}

func TestProfileCheckRenewsOnlyVerifiedTicketsForTheSelectedDevice(t *testing.T) {
	for _, name := range []string{"valid", "invalid ticket", "other account"} {
		t.Run(name, func(t *testing.T) {
			config, issued := accountFixture(t)
			record := cachedRecord(issued)
			record.Ticket = ""
			record.Profile = Profile{Revision: 3, Nickname: Nickname{Value: "Current"}}
			config.Store = &MemoryStore{record: record}
			reply := issued
			switch name {
			case "invalid ticket":
				reply.Ticket = "invalid"
			case "other account":
				reply = otherAccount(t, config, issued)
			}
			reply.Profile = Profile{Revision: 2, Nickname: Nickname{Value: "Old"}}
			config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == ticketPath {
					return accountReply(t, http.StatusOK, reply), nil
				}
				return nil, context.DeadlineExceeded
			})
			s := testService(t, config)
			before, _ := s.Snapshot()
			err := s.SetNickname(t.Context(), before.Account, "New")
			saved, loadErr := config.Store.Load(t.Context())
			if loadErr != nil || remoteOutcome(err) != Unconfirmed || !record.sameDevice(saved) || saved.Profile != record.Profile {
				t.Fatalf("unexpected reconciliation: edit=%v load=%v revision=%d", err, loadErr, saved.Profile.Revision)
			}
			if name == "valid" && saved.Ticket != issued.Ticket || name != "valid" && saved.Ticket != "" {
				t.Fatal("unexpected ticket persisted")
			}
		})
	}
}

func TestUnneededProfileLookupStopsWithCheck(t *testing.T) {
	for _, scenario := range []string{"idle", "share closed", "caller cancelled", "selection changed"} {
		t.Run(scenario, func(t *testing.T) {
			config, issued := accountFixture(t)
			replacement := otherAccount(t, config, issued)
			synctest.Test(t, func(t *testing.T) {
				record := cachedRecord(issued)
				record.Ticket = ""
				config.Store = &MemoryStore{record: record}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var calls atomic.Int32
				stopped := make(chan struct{})
				config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1/accounts/profile/nickname" {
						return nil, context.DeadlineExceeded
					}
					if req.URL.Path != ticketPath || calls.Add(1) != 1 {
						t.Errorf("unexpected additional request: %s", req.URL.Path)
						return nil, context.Canceled
					}
					<-req.Context().Done()
					close(stopped)
					return nil, req.Context().Err()
				})
				s := testService(t, config)
				before, _ := s.Snapshot()
				start := time.Now()
				done := make(chan error, 1)
				go func() { done <- s.SetNickname(ctx, before.Account, "New") }()
				synctest.Wait()
				want := outcomeCheckTimeout
				switch scenario {
				case "share closed":
					share := s.NewShareAuthorization(t.Context())
					share.Source("primary")
					share.Close()
				case "caller cancelled":
					cancel()
					want = 0
				case "selection changed":
					defer s.ObserveAccount()()
					_, err := config.Store.Update(t.Context(), func(Record) (Record, error) {
						return cachedRecord(replacement), nil
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				err := <-done
				synctest.Wait()
				if remoteOutcome(err) != Unconfirmed || time.Since(start) != want {
					t.Fatalf("unexpected command result after %v: %v", time.Since(start), err)
				}
				select {
				case <-stopped:
				default:
					t.Fatal("lookup outlived its last consumer")
				}
				if scenario == "selection changed" {
					after, _ := s.Snapshot()
					if before.Account == after.Account || after.State != Ready {
						t.Fatalf("another login inherited a pending renewal: %s", after.State)
					}
				}
			})
		})
	}
}

func TestProfileLookupRefusalDrivesShareRenewal(t *testing.T) {
	config, issued := accountFixture(t)
	synctest.Test(t, func(t *testing.T) {
		record := cachedRecord(issued)
		record.Ticket = ""
		config.Store = &MemoryStore{record: record}
		var calls atomic.Int32
		var s *Service
		var share *ShareAuthorization
		config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1/accounts/profile/nickname" {
				share = s.NewShareAuthorization(t.Context())
				share.Source("primary")
				return nil, context.DeadlineExceeded
			}
			calls.Add(1)
			return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentialRevoked}), nil
		})
		s = testService(t, config)
		before, _ := s.Snapshot()
		err := s.SetNickname(t.Context(), before.Account, "New")
		defer share.Close()
		synctest.Wait()
		after, _ := s.Snapshot()
		if remoteOutcome(err) != Unconfirmed || after.State != Denied || after.Failure.Code != FailureCredentialRevoked || calls.Load() != 1 {
			t.Fatalf("edit=%v renewal=%s refusal=%s calls=%d", err, after.State, after.Failure.Code, calls.Load())
		}
	})
}
