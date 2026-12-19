package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"syscall"
	"testing"
)

func checkSubmittedChallenge(t *testing.T, req *http.Request, want Challenge) {
	t.Helper()
	var input struct{ Challenge string }
	if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Challenge != want.ID {
		t.Fatal("verification must stay bound to the last locally confirmed delivery")
	}
}

func TestFailedResendLeavesDeliveredChallengeUsable(t *testing.T) {
	for _, failure := range []struct {
		kind   string
		status int
		code   FailureCode
	}{
		{"email_recipient_rejected", http.StatusBadRequest, FailureEmailRecipientRejected},
		{"email_delivery_unavailable", http.StatusServiceUnavailable, FailureEmailDeliveryUnavailable},
		{"email_delivery_timeout", http.StatusGatewayTimeout, FailureEmailDeliveryTimeout},
	} {
		for _, mode := range []string{"registration", "profile"} {
			t.Run(failure.kind+"/"+mode, func(t *testing.T) {
				config, issued := accountFixture(t)
				challenge := Challenge{ID: "delivered", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 120}
				const address = "target@example.test"
				initial := Record{Issuer: base64.RawURLEncoding.EncodeToString(config.Root[:]), SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: challenge}}
				if mode == "profile" {
					initial = cachedRecord(issued)
					initial.PendingEmail = PendingEmail{Address: address, Challenge: challenge}
				}
				config.Store = &MemoryStore{record: initial}
				calls := 0
				config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
					calls++
					switch request.URL.Path {
					case "/v1/accounts/email", "/v1/accounts/profile/email":
						return accountReply(t, failure.status, fault{Kind: failure.kind}), nil
					}
					checkSubmittedChallenge(t, request, challenge)
					if mode == "profile" {
						return accountReply(t, http.StatusOK, Profile{Revision: 2, Email: address}), nil
					}
					return accountReply(t, http.StatusOK, issued), nil
				})
				service := testService(t, config)
				start, _ := service.Snapshot()
				var sendErr, verifyErr error
				if mode == "profile" {
					sendErr = service.RequestProfileEmail(t.Context(), start.Account, address)
					checkRefusedDeliveryAdvice(t, service, sendErr)
					verifyErr = service.ConfirmProfileEmail(t.Context(), start.Account, challenge.ID, "code")
				} else {
					_, sendErr = service.RequestEmail(t.Context(), address)
					checkRefusedDeliveryAdvice(t, service, sendErr)
					verifyErr = service.VerifyEmailCodeForDelivery(t.Context(), start.RegistrationCodeRevision, "code")
				}
				if DescribeFailure(sendErr).Code != failure.code || verifyErr != nil || calls != 2 {
					t.Fatalf("resend=%v verify=%v requests=%d", sendErr, verifyErr, calls)
				}
			})
		}
	}
}

func checkRefusedDeliveryAdvice(t *testing.T, service *Service, err error) {
	t.Helper()
	current, _ := service.Snapshot()
	receipt := ResolveCommandFailure(err, current)
	if receipt.Attempt.Outcome != Rejected || receipt.Recovery != EnterEmailCode {
		t.Fatalf("refused send lost previous delivery: %+v", receipt)
	}
}

func TestResendRefusalAfterLostReplyCannotRestoreReplacedCode(t *testing.T) {
	for _, tc := range []struct {
		send, verify Operation
		status       int
		kind         string
		code         FailureCode
	}{
		{CommandEmail, CommandVerify, http.StatusGatewayTimeout, "email_delivery_timeout", FailureEmailDeliveryTimeout},
		{CommandRequestProfileEmail, CommandConfirmProfileEmail, http.StatusServiceUnavailable, "email_delivery_unavailable", FailureEmailDeliveryUnavailable},
	} {
		t.Run(string(tc.send), func(t *testing.T) {
			cfg, issued := accountFixture(t)
			original := profileDelivery(cfg, "original", 1)
			owner := deliveryOwner(cfg, issued, tc.send)
			cfg.Store = &MemoryStore{record: deliveredMail(tc.send, original).apply(owner)}
			requests := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				switch requests {
				case 1:
					// The authority committed the replacement, but its ID never reached this device.
					return nil, context.DeadlineExceeded
				case 2:
					return accountReply(t, tc.status, fault{Kind: tc.kind}), nil
				default:
					checkSubmittedChallenge(t, req, original.Challenge)
					if tc.verify == CommandVerify {
						prompt := Challenge{Mode: emailChallenge, ExpiresAt: original.Challenge.ExpiresAt}
						return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: prompt}), nil
					}
					return accountReply(t, http.StatusBadRequest, fault{Kind: "email_code_rejected"}), nil
				}
			})
			service := testService(t, cfg)
			check := func(op Operation, outcome RemoteOutcome, code FailureCode, advice RecoveryAction, count int) {
				t.Helper()
				err := retryDelivery(t.Context(), service, op, original)
				current, _ := service.Snapshot()
				got := ResolveCommandFailure(err, current)
				if got.Attempt != (Attempt{op, outcome}) || got.Code != code || got.Recovery != advice || requests != count {
					t.Fatalf("step %d: %+v, requests=%d", count, got, requests)
				}
			}
			check(tc.send, Unconfirmed, FailureUnreachable, CheckDelivery, 1)
			if tc.send == CommandEmail {
				// One-shot commands share only the saved challenge.
				service = testService(t, cfg)
			}
			check(tc.send, Rejected, tc.code, EnterEmailCode, 2)
			check(tc.verify, Rejected, FailureEmailCodeRejected, RequestEmailCode, 3)
		})
	}
}

func TestRegistrationUnavailableDoesNotPromptForUndeliverableMail(t *testing.T) {
	for _, submitted := range []bool{false, true} {
		cfg, issued := accountFixture(t)
		initial := Record{SetupSecret: issued.Secret}
		if submitted {
			initial = registrationWithCode(cfg, issued)
		}
		cfg.Store = &MemoryStore{record: initial}
		cfg.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/v1/accounts" {
				t.Fatalf("unexpected request %v", request.URL.Path)
			}
			return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
		})
		s := testService(t, cfg)
		var err error
		if submitted {
			err = s.VerifyLatestEmailCode(t.Context(), "expired")
		} else {
			err = s.Register(t.Context())
		}
		current, _ := s.Snapshot()
		receipt := ResolveCommandFailure(err, current)
		if current.EmailCodePending || current.State != RegistrationPaused || receipt.Code != FailureRegistrationUnavailable ||
			receipt.Recovery != RetryLater || receipt.Attempt.Outcome != Rejected {
			t.Fatalf("submitted=%t state=%s pending=%v receipt=%+v", submitted, current.State, current.EmailCodePending, receipt)
		}
	}
}

func TestIssuedRegistrationRecoversWithoutReusingEmailProof(t *testing.T) {
	for _, mode := range []string{"retry in app", "resume after restart"} {
		t.Run(mode, func(t *testing.T) {
			config, issued := accountFixture(t)
			challenge := Challenge{ID: "delivered", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 120}
			initial := Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: challenge}}
			store := &toggleWriteStore{Store: &MemoryStore{record: initial}, full: true}
			config.Store = store
			calls := 0
			config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				var input struct {
					Secret              string `json:"client_secret"`
					Challenge, Solution string
				}
				if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
					t.Fatal(err)
				}
				if calls == 1 {
					if request.URL.Path != "/v1/accounts" || input.Secret != initial.SetupSecret || input.Challenge != challenge.ID || input.Solution != "code" {
						t.Fatal("expected the original verification")
					}
				} else {
					if input.Solution != "" || input.Challenge != "" {
						t.Fatal("recovery repeated verification")
					}
					if mode == "resume after restart" {
						if request.URL.Path != ticketPath || request.Header.Get("Authorization") != "Bearer "+initial.SetupSecret {
							t.Fatal("resume must only look up the original issuance")
						}
					} else if request.URL.Path != "/v1/accounts" || input.Secret != initial.SetupSecret {
						t.Fatal("retry did not preserve the original setup identity")
					}
				}
				issued.Secret = ""
				return accountReply(t, http.StatusOK, issued), nil
			})
			service := testService(t, config)
			err := service.VerifyLatestEmailCode(t.Context(), "code")
			if reloadErr := service.ReloadSelection(t.Context()); reloadErr != nil {
				t.Fatal(reloadErr)
			}
			status, _ := service.Snapshot()
			receipt := ResolveCommandFailure(err, status)
			if receipt.Attempt != (Attempt{Operation: CommandVerify, Outcome: Confirmed}) || receipt.Recovery != ResumeRegistration || receipt.Storage.Kind != StorageFull {
				t.Fatalf("lost confirmed issuance: %+v", receipt)
			}
			if status.EmailCodePending || status.State != RegistrationRequired || status.Recovery != ResumeRegistration || status.Account != "" || calls != 1 {
				t.Fatalf("invalid progress after failed commit: %s, requests=%d", status.State, calls)
			}
			store.full = false
			if mode == "resume after restart" {
				service = testService(t, config)
				err = service.ResumeRegistration(t.Context())
			} else {
				err = service.Register(t.Context())
			}
			if err != nil || calls != 2 {
				t.Fatalf("recovery: %v, calls=%d", err, calls)
			}
			saved, err := store.Load(t.Context())
			if err != nil || saved.Registration != nil || saved.SetupSecret != "" || saved.Credential == nil ||
				saved.Credential.Secret != initial.SetupSecret || saved.Credential.ID != issued.Credential {
				t.Fatal("issued credential was not durably installed")
			}
		})
	}
}

func TestResumeBeforeIssuancePreservesDeliveredCode(t *testing.T) {
	config, issued := accountFixture(t)
	proof := &RegistrationStep{Challenge: Challenge{ID: "live", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 120}}
	config.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret, Registration: proof}}
	config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != ticketPath {
			t.Fatal("resume started a new registration")
		}
		return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentials}), nil
	})
	service := testService(t, config)
	err := service.ResumeRegistration(t.Context())
	status, _ := service.Snapshot()
	if got := ResolveCommandFailure(err, status); got.Recovery != EnterEmailCode || got.Attempt.Outcome != Rejected {
		t.Fatalf("unissued setup: %+v", got)
	}
	current, err := config.Store.Load(t.Context())
	if err != nil || current.Denial != "" || current.Registration == nil || *current.Registration != *proof {
		t.Fatal("resume disrupted a live verification")
	}
}

func TestUnsavedProfileResendRequiresExplicitRecoveryAfterRestart(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	original := previousDevice(issued)
	original.PendingEmail = profileDelivery(cfg, "original", 1)
	replacement := profileDelivery(cfg, "replacement", 2)
	replacement.Address = original.PendingEmail.Address
	store := &toggleWriteStore{Store: &MemoryStore{record: original}, full: true}
	cfg.Store = store
	var deliveries, attempts int
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/accounts/profile/email":
			deliveries++
			return accountReply(t, http.StatusOK, replacement), nil
		case "/v1/accounts/profile/email/verify":
			attempts++
			return accountReply(t, http.StatusBadRequest, fault{Kind: "email_code_rejected"}), nil
		default:
			t.Fatalf("unexpected request %s", req.URL.Path)
			return nil, nil
		}
	})
	s := testService(t, cfg)
	before, _ := s.Snapshot()
	err := s.RequestProfileEmail(ctx, before.Account, replacement.Address)
	pending, _ := s.Snapshot()
	if !errors.Is(err, syscall.ENOSPC) || pending.PendingEmail != replacement {
		t.Fatalf("replacement lost before restart: %v", err)
	}
	s.Close()

	// A new process cannot infer a missed delivery from the saved revision.
	// Only an explicit attempt may consult the authority about the saved code.
	store.full = false
	reopened := testService(t, cfg)
	if err := reopened.install(ctx, original, issued, sessionLogin); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 || attempts != 0 {
		t.Fatal("restart or login replayed the email workflow")
	}
	err = reopened.ConfirmProfileEmail(ctx, before.Account, original.PendingEmail.Challenge.ID, "old")
	after, _ := reopened.Snapshot()
	receipt := ResolveCommandFailure(err, after)
	if receipt.Code != FailureEmailCodeRejected || receipt.Recovery != RequestEmailCode || after.PendingEmail != (PendingEmail{}) {
		t.Fatalf("stale delivery remained actionable: %+v", receipt)
	}
	if deliveries != 1 || attempts > 1 {
		t.Fatalf("unexpected replay: deliveries=%d attempts=%d", deliveries, attempts)
	}
}

func TestTerminalProfileRefusalRetiresOnlyTheSubmittedDelivery(t *testing.T) {
	for _, mode := range []string{"saved", "full", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			config, issued := accountFixture(t)
			original := cachedRecord(issued)
			original.PendingEmail = PendingEmail{Address: "target@example.test", Challenge: Challenge{ID: "submitted", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 120}}
			store := &toggleWriteStore{Store: &MemoryStore{record: original}, full: mode == "full"}
			config.Store = store
			calls := 0
			config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				if request.URL.Path != "/v1/accounts/profile/email/verify" {
					t.Fatal("unexpected follow-up request")
				}
				if mode == "replaced" {
					_, err := store.Update(t.Context(), func(record Record) (Record, error) {
						record.PendingEmail.Challenge.ID = "later"
						record.PendingEmail.Challenge.DeliveryRevision++
						return record, nil
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				return accountReply(t, http.StatusBadRequest, fault{Kind: "email_code_rejected"}), nil
			})
			service := testService(t, config)
			before, _ := service.Snapshot()
			err := service.ConfirmProfileEmail(t.Context(), before.Account, "submitted", "expired")
			if reloadErr := service.ReloadSelection(t.Context()); reloadErr != nil {
				t.Fatal(reloadErr)
			}
			after, _ := service.Snapshot()
			receipt := ResolveCommandFailure(err, after)
			if receipt.Code != FailureEmailCodeRejected || receipt.Attempt.Outcome != Rejected || errors.Is(err, syscall.ENOSPC) != store.full {
				t.Fatalf("lost refusal or storage cause: %+v", receipt)
			}
			if mode == "replaced" {
				if after.PendingEmail.Challenge.ID != "later" || !errors.Is(err, errSetupChanged) || receipt.Recovery != EnterEmailCode {
					t.Fatal("late refusal erased a new delivery")
				}
			} else if after.PendingEmail != (PendingEmail{}) || receipt.Recovery != RequestEmailCode {
				t.Fatal("retired challenge remained available")
			}
			if mode == "saved" {
				if restarted, _ := testService(t, config).Snapshot(); restarted.PendingEmail != (PendingEmail{}) {
					t.Fatal("retired challenge returned on restart")
				}
			}
			wantCode, wantRecovery := FailureEmailCodeRejected, RequestEmailCode
			if mode == "replaced" {
				wantCode, wantRecovery = FailureSetupChanged, EnterEmailCode
			}
			retryErr := service.ConfirmProfileEmail(t.Context(), before.Account, "submitted", "again")
			current, _ := service.Snapshot()
			retry := ResolveCommandFailure(retryErr, current)
			if retry.Code != wantCode || retry.Recovery != wantRecovery || retry.Attempt.Outcome != NotSubmitted || calls != 1 {
				t.Fatalf("retired form: %+v, calls=%d", retry, calls)
			}
			if after.Account != before.Account || after.State != Ready || after.Profile != before.Profile {
				t.Fatal("unsuccessful profile edit changed authorization")
			}
		})
	}
}
