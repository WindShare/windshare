package account

import (
	"errors"
	"net/http"
	"syscall"
	"testing"
)

func profileDelivery(cfg Config, id string, revision uint64) PendingEmail {
	return PendingEmail{Address: id + "@example.test", Challenge: Challenge{
		ID: id, DeliveryRevision: revision, Mode: emailChallenge, ExpiresAt: uint64(cfg.Now().Unix()) + 120,
	}}
}

// The fixture ticket represents the new credential. The outgoing device
// only needs a saved selection to initiate the profile command.
func previousDevice(issued session) Record {
	previous := cachedRecord(issued)
	previous.Credential.ID[0] ^= 1
	previous.Ticket = ""
	return previous
}

func TestProfileDeliverySurvivesDeviceChange(t *testing.T) {
	for _, action := range []string{"login", "reload and refresh", "other account"} {
		for _, change := range []string{"replacement", "retirement"} {
			t.Run(action+"/"+change, func(t *testing.T) {
				cfg, issued := accountFixture(t)
				ctx := t.Context()
				initial := previousDevice(issued)
				initial.PendingEmail = profileDelivery(cfg, "first", 1)
				latest := profileDelivery(cfg, "second", 2)
				store := &toggleWriteStore{Store: &MemoryStore{record: initial}, full: true}
				counted := &selectionCountingStore{Store: store}
				cfg.Store = counted
				calls := 0
				cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					switch r.URL.Path {
					case "/v1/accounts/profile/email":
						return accountReply(t, http.StatusOK, latest), nil
					case "/v1/accounts/profile/email/verify":
						return accountReply(t, http.StatusBadRequest, fault{Kind: "email_code_rejected"}), nil
					case ticketPath:
						return accountReply(t, http.StatusOK, issued), nil
					default:
						t.Fatalf("unexpected request %s", r.URL.Path)
						return nil, nil
					}
				})
				s := testService(t, cfg)
				before, _ := s.Snapshot()
				var err error
				want, retired := latest, uint64(0)
				if change == "retirement" {
					err = s.ConfirmProfileEmail(ctx, before.Account, initial.PendingEmail.Challenge.ID, "expired")
					want, retired = PendingEmail{}, initial.PendingEmail.Challenge.DeliveryRevision
				} else {
					err = s.RequestProfileEmail(ctx, before.Account, latest.Address)
				}
				if !errors.Is(err, syscall.ENOSPC) {
					t.Fatal(err)
				}
				store.full = false
				counted.reads, counted.updates = 0, 0
				wantReads, wantCalls := 0, 1
				if action == "reload and refresh" {
					wantReads, wantCalls = 2, 2
					if err := testService(t, cfg).install(ctx, initial, issued, sessionLogin); err != nil {
						t.Fatal(err)
					}
					counted.reads, counted.updates = 0, 0
					if err := s.ReloadSelection(ctx); err != nil {
						t.Fatal(err)
					}
					if reloaded, _ := s.Snapshot(); reloaded.PendingEmail != want {
						t.Fatal("external login restored an obsolete delivery")
					}
					if _, err := s.RefreshOnce(ctx); err != nil {
						t.Fatal(err)
					}
				} else {
					if action == "other account" {
						issued = otherAccount(t, cfg, issued)
						want, retired = PendingEmail{}, 0
					}
					if err := s.install(ctx, initial, issued, sessionLogin); err != nil {
						t.Fatal(err)
					}
				}
				after, _ := s.Snapshot()
				saved, err := store.Load(ctx)
				if err != nil || after.PendingEmail != want || saved.PendingEmail != want || saved.RetiredDeliveryRevision != retired ||
					saved.Credential == nil || saved.Credential.ID != issued.Credential || after.Credential == before.Credential {
					t.Fatalf("got delivery %d, stored %d retired %d, want %d retired %d: %v", after.PendingEmail.Challenge.DeliveryRevision,
						saved.PendingEmail.Challenge.DeliveryRevision, saved.RetiredDeliveryRevision, want.Challenge.DeliveryRevision, retired, err)
				}
				if counted.reads != wantReads || counted.updates != 1 || calls != wantCalls {
					t.Fatalf("unexpected I/O: reads=%d updates=%d calls=%d", counted.reads, counted.updates, calls)
				}
			})
		}
	}
}

func TestProfileDeliveryRacesLogin(t *testing.T) {
	for _, mode := range []string{"same account", "newer delivery", "already retired", "other account"} {
		t.Run(mode, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			initial := previousDevice(issued)
			initial.PendingEmail = profileDelivery(cfg, "old", 1)
			incoming := profileDelivery(cfg, "incoming", 2)
			cfg.Store = &MemoryStore{record: initial}
			other := testService(t, cfg)
			want := incoming
			var retired uint64
			var wantErr error
			switch mode {
			case "newer delivery":
				want, wantErr = profileDelivery(cfg, "later", 3), errSetupChanged
			case "already retired":
				want, retired, wantErr = PendingEmail{}, incoming.Challenge.DeliveryRevision, errSetupChanged
			case "other account":
				issued = otherAccount(t, cfg, issued)
				want, wantErr = PendingEmail{}, ErrSuperseded
			}
			cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v1/accounts/profile/email" {
					t.Fatalf("unexpected request %s", r.URL.Path)
				}
				if err := other.install(ctx, initial, issued, sessionLogin); err != nil {
					t.Fatal(err)
				}
				if wantErr == errSetupChanged {
					if _, err := cfg.Store.Update(ctx, func(r Record) (Record, error) {
						r.PendingEmail, r.RetiredDeliveryRevision = want, retired
						return r, nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				return accountReply(t, http.StatusOK, incoming), nil
			})
			s := testService(t, cfg)
			before, _ := s.Snapshot()
			err := s.RequestProfileEmail(ctx, before.Account, incoming.Address)
			if !errors.Is(err, wantErr) {
				t.Fatalf("delivery result: got %v want %v", err, wantErr)
			}
			after, _ := s.Snapshot()
			saved, err := cfg.Store.Load(ctx)
			if err != nil || saved.Credential == nil || saved.Credential.ID != issued.Credential || saved.Ticket != issued.Ticket ||
				saved.PendingEmail != want || saved.RetiredDeliveryRevision != retired || after.PendingEmail != want || after.Credential == before.Credential {
				t.Fatal("late delivery displaced the selected device or ignored the latest delivery")
			}
		})
	}
}

func TestProfileConfirmationRacesLogin(t *testing.T) {
	for _, mode := range []string{"consumed", "later delivery", "later profile", "other account"} {
		t.Run(mode, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			initial := previousDevice(issued)
			initial.PendingEmail = profileDelivery(cfg, "submitted", 1)
			cfg.Store = &MemoryStore{record: initial}
			other := testService(t, cfg)
			confirmed := Profile{Revision: 2, Email: initial.PendingEmail.Address}
			wantProfile, wantRetired := confirmed, initial.PendingEmail.Challenge.DeliveryRevision
			var wantPending PendingEmail
			var wantErr error
			switch mode {
			case "later delivery":
				wantPending, wantRetired = profileDelivery(cfg, "later", 2), 0
			case "later profile":
				issued.Profile = Profile{Revision: 3, Email: "latest@example.test"}
				wantProfile = issued.Profile
			case "other account":
				issued = otherAccount(t, cfg, issued)
				wantProfile, wantRetired, wantErr = issued.Profile, 0, ErrSuperseded
			}
			calls := 0
			cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Path != "/v1/accounts/profile/email/verify" {
					t.Fatalf("unexpected request %s", r.URL.Path)
				}
				if err := other.install(ctx, initial, issued, sessionLogin); err != nil {
					t.Fatal(err)
				}
				if mode == "later delivery" {
					if _, err := cfg.Store.Update(ctx, func(r Record) (Record, error) {
						r.PendingEmail = wantPending
						return r, nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				return accountReply(t, http.StatusOK, confirmed), nil
			})
			s := testService(t, cfg)
			before, _ := s.Snapshot()
			err := s.ConfirmProfileEmail(ctx, before.Account, initial.PendingEmail.Challenge.ID, "code")
			if !errors.Is(err, wantErr) || calls != 1 {
				t.Fatalf("confirmation: requests=%d got %v want %v", calls, err, wantErr)
			}
			after, _ := s.Snapshot()
			saved, err := cfg.Store.Load(ctx)
			if err != nil || saved.Credential == nil || saved.Credential.ID != issued.Credential || saved.Ticket != issued.Ticket ||
				saved.Profile != wantProfile || saved.PendingEmail != wantPending || saved.RetiredDeliveryRevision != wantRetired ||
				after.Profile != wantProfile || after.PendingEmail != wantPending || after.ProfileReview != (ProfileReview{}) {
				t.Fatal("confirmation displaced the new device, a later profile or delivery, or left the submitted code active")
			}
		})
	}
}

func TestProfileCheckpointCannotAuthorizeAnOldDevice(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	initial := previousDevice(issued)
	cfg.Store = &MemoryStore{record: initial}
	s := testService(t, cfg)
	pending := profileDelivery(cfg, "in-memory", 2)
	s.retainVerification(ctx, initial, verification{pending: pending})
	// Another process changes the device between the initial read and
	// checkpoint. The delivery is account-wide, the request is device-bound.
	if err := testService(t, cfg).install(ctx, initial, issued, sessionLogin); err != nil {
		t.Fatal(err)
	}
	initial.PendingEmail = pending
	if err := s.prepareVerification(ctx, initial, pending.Challenge); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("stale submission: %v", err)
	}
	after, _ := s.Snapshot()
	saved, err := cfg.Store.Load(ctx)
	if err != nil || saved.Credential == nil || saved.Credential.ID != issued.Credential || saved.PendingEmail != pending || after.PendingEmail != pending {
		t.Fatal("checkpoint lost the active delivery or replaced the selected device")
	}
}
