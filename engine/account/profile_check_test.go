package account

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
)

func TestProfileCheckOnlyFollowsAnUncertainEdit(t *testing.T) {
	for _, test := range []struct {
		name      string
		email     bool
		wantCalls int
		want      RemoteOutcome
	}{
		{"nickname", false, 2, ""}, {"email", true, 2, ""}, {"different", false, 2, Unconfirmed},
		{"other_account", false, 2, Unconfirmed}, {"rejected", false, 1, Rejected}, {"dns", false, 1, NotSubmitted},
		{"normal", false, 1, ""}, {"check_failed", false, 2, Unconfirmed}, {"check_write_failed", false, 2, Confirmed},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, issued := accountFixture(t)
			selected := cachedRecord(issued)
			selected.PendingEmail = PendingEmail{Address: "target@example.test", Challenge: Challenge{ID: "new", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 60}}
			store := &MemoryStore{record: selected}
			config.Store = store
			if test.name == "check_write_failed" {
				config.Store = fullAccountStore{store}
			}
			if test.name == "other_account" {
				issued = otherAccount(t, config, issued)
			}
			issued.Profile = Profile{Revision: 2, Nickname: Nickname{Value: "Wind"}}
			if test.email {
				issued.Profile.Email = selected.PendingEmail.Address
			}
			calls := 0
			config.Client = newAuthorityClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					want := "/v1/accounts/profile/nickname"
					if test.email {
						want = "/v1/accounts/profile/email/verify"
					}
					if req.URL.Path != want {
						t.Fatalf("unexpected edit endpoint %s", req.URL.Path)
					}
					switch test.name {
					case "normal":
						return accountReply(t, http.StatusOK, issued.Profile), nil
					case "rejected":
						return accountReply(t, http.StatusBadRequest, fault{Kind: "invalid_nickname"}), nil
					case "dns":
						return failAccountDial(req, &net.DNSError{})
					}
					return nil, context.DeadlineExceeded
				}
				if calls != 2 || req.URL.Path != "/v1/accounts/ticket" || req.Header.Get("Authorization") != "Bearer "+selected.Credential.Secret {
					t.Fatalf("unexpected follow-up %s", req.URL.Path)
				}
				if test.name == "different" {
					issued.Profile.Nickname.Value = "someone else"
				}
				if test.name == "check_failed" {
					return nil, errors.New("unavailable")
				}
				return accountReply(t, http.StatusOK, issued), nil
			}))
			service := testService(t, config)
			before, _ := service.Snapshot()
			var err error
			if test.email {
				err = service.ConfirmProfileEmail(t.Context(), before.Account, "new", "code")
			} else {
				err = service.SetNickname(t.Context(), before.Account, " Wind ")
			}
			if calls != test.wantCalls {
				t.Fatalf("requests=%d, want %d", calls, test.wantCalls)
			}
			after, _ := service.Snapshot()
			if test.want == "" {
				if err != nil || after.Profile != issued.Profile {
					t.Fatalf("edit not reconciled: %v", err)
				}
			} else if test.want == Confirmed {
				saved, loadErr := store.Load(t.Context())
				if loadErr != nil || remoteOutcome(err) != Confirmed || after.Profile != issued.Profile || saved.Profile != before.Profile {
					t.Fatalf("confirmed profile must be visible only in memory: %v, load=%v", err, loadErr)
				}
			} else if err == nil || remoteOutcome(err) != test.want || after.Profile != before.Profile {
				t.Fatalf("result=%v expected %s", err, test.want)
			}
			if test.want == Unconfirmed && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("check replaced the original failure")
			}
		})
	}
}

func TestExplicitProfileReviewStaysOnTheOriginalCredential(t *testing.T) {
	config, issued := accountFixture(t)
	ctx := t.Context()
	store := &MemoryStore{record: cachedRecord(issued)}
	config.Store = store
	calls := 0
	config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != ticketPath || req.Header.Get("Authorization") != "Bearer "+issued.Secret {
			t.Fatal("review must only read the selected profile")
		}
		issued.Profile = Profile{Revision: 3, Nickname: Nickname{Value: "Saved"}}
		return accountReply(t, http.StatusOK, issued), nil
	})
	service := testService(t, config)
	selected, _ := service.Snapshot()
	if err := service.RefreshProfile(ctx, selected.Account, "another-device"); !errors.Is(err, ErrSuperseded) || calls != 0 {
		t.Fatalf("stale credential: err=%v requests=%d", err, calls)
	}
	if err := service.RefreshProfile(ctx, selected.Account, selected.Credential); err != nil {
		t.Fatal(err)
	}
	after, _ := service.Snapshot()
	if after.Profile != issued.Profile || calls != 1 {
		t.Fatalf("review did not publish the latest profile: revision=%d requests=%d", after.Profile.Revision, calls)
	}
	if _, err := store.Update(ctx, func(Record) (Record, error) { return Record{}, nil }); err != nil {
		t.Fatal(err)
	}
	if err := service.RefreshProfile(ctx, selected.Account, selected.Credential); !errors.Is(err, ErrSuperseded) || calls != 1 {
		t.Fatalf("lookup after removal started setup: err=%v requests=%d", err, calls)
	}
}
