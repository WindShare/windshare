package account

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
)

type clientFunc func(*http.Request) (*http.Response, error)

func (call clientFunc) Do(request *http.Request) (*http.Response, error) { return call(request) }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func accountFixture(t *testing.T) (Config, session) {
	t.Helper()
	data, err := os.ReadFile("../../testdata/network/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Now     int64
		Root    string
		Session session
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	root, err := serviceauthority.PublicKey(fixture.Root)
	if err != nil {
		t.Fatal(err)
	}
	return Config{URL: "https://api.example", Root: root, Store: &MemoryStore{}, Now: func() time.Time { return time.Unix(fixture.Now, 0) },
		ResolveNode: func(string) (Node, bool) { return Node{Key: [32]byte{1}}, true }}, fixture.Session
}
func cachedRecord(response session) Record {
	return Record{Credential: &Credential{Account: response.Account, ID: response.Credential, Secret: response.Secret},
		Certificate: response.Certificate, Ticket: response.Ticket, Entitlement: response.Entitlement}
}
func testService(t *testing.T, config Config) *Service {
	t.Helper()
	service, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	return service
}

func TestCachedTicketDoesNotWaitForAuthorityAndBlockedAccountNeverBecomesAnonymous(t *testing.T) {
	config, response := accountFixture(t)
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("authorization performed network I/O")
		return nil, nil
	})
	_, err := config.Store.Update(t.Context(), func(Record) (Record, error) { return cachedRecord(response), nil })
	if err != nil {
		t.Fatal(err)
	}
	service := testService(t, config)
	share := service.NewShareAuthorization(t.Context())
	defer share.Close()
	source := &Source{share: share, address: "https://node.example"}
	requireBearer(t, source, response.Ticket)
	service.mu.Lock()
	service.nodes.put(source.address, &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayAnonymous, available: true, expires: config.Now().Add(time.Hour)})
	service.rememberDenialLocked(service.record, "account_blocked")
	service.mu.Unlock()
	if authorization := source.ReserveRegistrationAuthorization(); authorization.State != serviceauthority.AdmissionDenied || authorization.Bearer != "" {
		t.Fatal("blocked account fell back to anonymous")
	}
	service.mu.Lock()
	service.issuedLocked(cachedRecord(response))
	service.mu.Unlock()
	service.config.ResolveNode = func(string) (Node, bool) { return Node{}, false }
	if source.ReserveRegistrationAuthorization().State != serviceauthority.AdmissionDenied {
		t.Fatal("ticket sent to removed official node")
	}
}

func TestAnonymousAdmissionDuringSetupRequiresFreshSignedNodePolicy(t *testing.T) {
	config, _ := accountFixture(t)
	service := testService(t, config)
	share := service.NewShareAuthorization(t.Context())
	defer share.Close()
	source := &Source{share: share, address: "https://node.example"}
	if source.ReserveRegistrationAuthorization().State != serviceauthority.AdmissionPendingSetup {
		t.Fatal("unknown anonymous policy was assumed")
	}
	service.transition(t.Context(), Record{}, RegistrationRequired, Failure{}, time.Time{})
	if got := source.ReserveRegistrationAuthorization().State; got != serviceauthority.AdmissionUserActionRequired {
		t.Fatalf("manual registration authorization = %v", got)
	}
	service.transition(t.Context(), Record{}, Pending, Failure{}, time.Time{})
	service.nodes.put(source.address, &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayAnonymous, available: true, expires: config.Now()})
	if source.ReserveRegistrationAuthorization().State != serviceauthority.AdmissionPendingSetup {
		t.Fatal("expired policy permitted anonymous admission")
	}
	service.nodes.put(source.address, &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayAnonymous, available: true, expires: config.Now().Add(time.Minute)})
	requireBearer(t, source, "")
}

func TestRegistrationRetriesReusePersistedEntropyAndRefreshKeepsCredential(t *testing.T) {
	config, response := accountFixture(t)
	calls := 0
	var entropy string
	config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		var saved Record
		_, err := config.Store.Update(t.Context(), func(value Record) (Record, error) { saved = value; return value, nil })
		if err != nil {
			t.Fatal(err)
		}
		if calls <= 2 {
			if saved.SetupSecret == "" {
				t.Fatal("setup entropy was not durable before HTTP")
			}
			if calls == 1 {
				entropy = saved.SetupSecret
				return nil, errors.New("response lost")
			}
			if saved.SetupSecret != entropy {
				t.Fatal("retry created a new principal")
			}
		} else if request.Header.Get("Authorization") != "Bearer "+entropy {
			t.Fatal("refresh did not use the persistent credential")
		}
		response.Secret = entropy
		data, _ := json.Marshal(response)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})
	service := testService(t, config)
	if _, err := service.RefreshOnce(t.Context()); err == nil {
		t.Fatal("expected response loss")
	}
	if outcome, err := service.RefreshOnce(t.Context()); err != nil || outcome != RefreshSucceeded {
		t.Fatalf("account refresh: %s, %v", outcome, err)
	}
	if outcome, err := service.RefreshOnce(t.Context()); err != nil || outcome != RefreshSucceeded {
		t.Fatalf("account refresh: %s, %v", outcome, err)
	}
	if calls != 3 || service.record.Credential.ID != response.Credential || service.record.SetupSecret != "" {
		t.Fatal("credential changed")
	}
}

func TestCLIAndDesktopConcurrentSetupShareOneDurableRegistration(t *testing.T) {
	config, _ := accountFixture(t)
	config.Store = FileStore{Path: filepath.Join(t.TempDir(), "account.json")}
	first, second := testService(t, config), testService(t, config)
	var records [2]Record
	var failures [2]error
	var workers sync.WaitGroup
	for i, service := range []*Service{first, second} {
		workers.Go(func() { records[i], failures[i] = service.initialize(t.Context()) })
	}
	workers.Wait()
	if failures[0] != nil || failures[1] != nil || records[0].SetupSecret == "" || records[0].SetupSecret != records[1].SetupSecret {
		t.Fatal(records, failures)
	}
}

func TestProofOfWorkAndCancellation(t *testing.T) {
	config, _ := accountFixture(t)
	service := testService(t, config)
	solution, err := service.solve(t.Context(), Challenge{ID: "test", Mode: "proof_of_work", Bits: 8, ExpiresAt: uint64(config.Now().Unix()) + 900})
	if err != nil || solution == "" {
		t.Fatal(solution, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := service.solve(ctx, Challenge{ID: "test", Mode: workChallenge, Bits: 32, ExpiresAt: uint64(config.Now().Unix()) + 900}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestUnissuedEntitlementOmitsResetAndValidityTimestamps(t *testing.T) {
	config, _ := accountFixture(t)
	service := testService(t, config)
	snapshot, _ := service.Snapshot()
	if !snapshot.ResetAt.IsZero() || !snapshot.ValidUntil.IsZero() || !snapshot.TicketExpires.IsZero() || !snapshot.RetryAt.IsZero() {
		t.Fatalf("unissued snapshot fabricated timestamps: %+v", snapshot)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, field := range []string{"reset_at", "valid_until", "ticket_expires", "retry_at", "1970-01-0"} {
		if strings.Contains(text, field) {
			t.Fatalf("unissued snapshot JSON emitted %q: %s", field, text)
		}
	}
}

func TestStaleEntitlementOmitsRemainingBytesAndResetTime(t *testing.T) {
	config, response := accountFixture(t)
	var nowUnix atomic.Int64
	nowUnix.Store(config.Now().Unix())
	config.Now = func() time.Time { return time.Unix(nowUnix.Load(), 0).UTC() }
	if _, err := config.Store.Update(t.Context(), func(Record) (Record, error) {
		return cachedRecord(response), nil
	}); err != nil {
		t.Fatal(err)
	}
	service := testService(t, config)
	wantReset := response.Entitlement.ResetAt()

	fresh, _ := service.Snapshot()
	if fresh.State != Ready || fresh.Allowance != serviceauthority.AllowanceAvailable ||
		fresh.RemainingBytes != response.Entitlement.RemainingBytes || fresh.RemainingPrioritySeconds != response.Entitlement.RemainingPrioritySeconds || !fresh.ResetAt.Equal(wantReset) {
		t.Fatalf("fresh snapshot lost allowance details: %+v", fresh)
	}

	service.mu.Lock()
	service.record.Entitlement.RemainingPrioritySeconds = 0
	service.mu.Unlock()
	standard, _ := service.Snapshot()
	if standard.Allowance != serviceauthority.AllowancePrioritySpent || standard.RemainingBytes != fresh.RemainingBytes || standard.RemainingPrioritySeconds != 0 || !standard.ResetAt.Equal(wantReset) {
		t.Fatalf("priority-spent balance or reset changed: %+v", standard)
	}

	service.mu.Lock()
	service.record.Entitlement.RemainingBytes = 0
	service.mu.Unlock()
	spent, _ := service.Snapshot()
	if spent.State != Ready || spent.Allowance != serviceauthority.AllowanceSpent ||
		spent.RemainingBytes != 0 || !spent.ResetAt.Equal(wantReset) {
		t.Fatalf("spent snapshot should preserve reset time: %+v", spent)
	}

	service.mu.Lock()
	service.record.Entitlement.RemainingBytes = response.Entitlement.RemainingBytes
	service.record.Entitlement.RemainingPrioritySeconds = response.Entitlement.RemainingPrioritySeconds
	service.mu.Unlock()
	nowUnix.Store(int64(response.Entitlement.ValidUntil))
	expiredWindow, _ := service.Snapshot()
	if expiredWindow.State != Ready || expiredWindow.Allowance != serviceauthority.AllowanceStale ||
		expiredWindow.RemainingBytes != 0 || expiredWindow.RemainingPrioritySeconds != 0 || !expiredWindow.ResetAt.IsZero() {
		t.Fatalf("expired entitlement window leaked stale allowance: %+v", expiredWindow)
	}
	if encoded, err := json.Marshal(expiredWindow); err != nil || strings.Contains(string(encoded), "reset_at") {
		t.Fatalf("stale snapshot JSON emitted reset_at: err=%v json=%s", err, encoded)
	}

	// Simulate crossing UTC midnight while the 12-hour ticket remains valid.
	service.mu.Lock()
	service.record.Entitlement.Day = response.Entitlement.Day - 1
	service.record.Entitlement.ValidUntil = uint64(nowUnix.Load()) + 60
	service.mu.Unlock()
	pastMidnight, _ := service.Snapshot()
	if pastMidnight.State != Ready || pastMidnight.Allowance != serviceauthority.AllowanceStale ||
		pastMidnight.RemainingBytes != 0 || !pastMidnight.ResetAt.IsZero() {
		t.Fatalf("post-midnight stale snapshot leaked past reset time: %+v", pastMidnight)
	}
	if encoded, err := json.Marshal(pastMidnight); err != nil || strings.Contains(string(encoded), "reset_at") {
		t.Fatalf("post-midnight stale snapshot JSON emitted reset_at: err=%v json=%s", err, encoded)
	}
}

func TestSnapshotEqualCoversAllSerializedFields(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	base := Snapshot{
		Active:                   true,
		State:                    Ready,
		EmailCodePending:         true,
		Account:                  "acc-1",
		Credential:               "cred-1",
		Username:                 "alice",
		Profile:                  Profile{Revision: 1, Nickname: Nickname{Value: "Alice", NextChangeAt: 10}, Email: "a@example.com"},
		PendingEmail:             PendingEmail{Address: "b@example.com", Challenge: Challenge{ID: "ch-1", Mode: "code", Bits: 8, ExpiresAt: 20}},
		Allowance:                serviceauthority.AllowanceAvailable,
		RemainingBytes:           1024,
		RemainingPrioritySeconds: 300,
		ResetAt:                  now,
		ValidUntil:               now.Add(time.Hour),
		TicketExpires:            now.Add(2 * time.Hour),
		RetryAt:                  now.Add(3 * time.Hour),
		RegistrationPermille:     500,
		Failure:                  Failure{Code: FailureDenied},
		StorageErr:               errors.New("first"),
	}
	sameWire := base
	sameWire.StorageErr = errors.New("different non-serialized error")
	sameWire.PolicyReason = "local policy detail"
	sameWire.Failure.Storage.Path = "private.account.json"
	if !base.Equal(sameWire) {
		t.Fatal("Snapshot.Equal should ignore local-only details")
	}

	// Verify every JSON-serialized field affects Snapshot.Equal so future
	// struct additions cannot silently drift from equality comparison.
	snapshotType := reflect.TypeFor[Snapshot]()
	mutations := map[string]func(*Snapshot){
		"Selection":                func(s *Snapshot) { s.Selection = SelectionUnknown },
		"Active":                   func(s *Snapshot) { s.Active = !s.Active },
		"State":                    func(s *Snapshot) { s.State = Denied },
		"EmailCodePending":         func(s *Snapshot) { s.EmailCodePending = !s.EmailCodePending },
		"RegistrationCodeRevision": func(s *Snapshot) { s.RegistrationCodeRevision++ },
		"Account":                  func(s *Snapshot) { s.Account = "acc-2" },
		"Credential":               func(s *Snapshot) { s.Credential = "cred-2" },
		"Username":                 func(s *Snapshot) { s.Username = "bob" },
		"Profile":                  func(s *Snapshot) { s.Profile.Revision++ },
		"ProfileReview":            func(s *Snapshot) { s.ProfileReview.Nickname = true },
		"PendingEmail":             func(s *Snapshot) { s.PendingEmail.Address = "c@example.com" },
		"Allowance":                func(s *Snapshot) { s.Allowance = serviceauthority.AllowanceSpent },
		"RemainingBytes":           func(s *Snapshot) { s.RemainingBytes++ },
		"RemainingPrioritySeconds": func(s *Snapshot) { s.RemainingPrioritySeconds++ },
		"ResetAt":                  func(s *Snapshot) { s.ResetAt = s.ResetAt.Add(time.Second) },
		"ValidUntil":               func(s *Snapshot) { s.ValidUntil = s.ValidUntil.Add(time.Second) },
		"TicketExpires":            func(s *Snapshot) { s.TicketExpires = s.TicketExpires.Add(time.Second) },
		"RetryAt":                  func(s *Snapshot) { s.RetryAt = s.RetryAt.Add(time.Second) },
		"RegistrationPermille":     func(s *Snapshot) { s.RegistrationPermille++ },
		"Recovery":                 func(s *Snapshot) { s.Recovery = SignInAgain },
		"Failure":                  func(s *Snapshot) { s.Failure = Failure{Code: FailureStorage} },
	}
	for field := range snapshotType.Fields() {
		if field.Tag.Get("json") == "-" {
			continue
		}
		mutate, ok := mutations[field.Name]
		if !ok {
			t.Fatalf("serialized Snapshot field %q missing from TestSnapshotEqualCoversAllSerializedFields", field.Name)
		}
		changed := base
		mutate(&changed)
		if base.Equal(changed) {
			t.Fatalf("Snapshot.Equal ignored change to field %q", field.Name)
		}
	}
}
