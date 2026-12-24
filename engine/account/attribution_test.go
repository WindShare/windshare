package account

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/serviceauthority"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestAnonymousAttributionWaitsForEveryRegistrationOutcome(t *testing.T) {
	const unsent = serviceauthority.RegistrationNotSent
	const ambiguous = serviceauthority.RegistrationMayHaveBeenSent
	for _, test := range []struct {
		name          string
		first, second serviceauthority.RegistrationDelivery
		wantAccount   bool
	}{
		{name: "both unsent", first: unsent, second: unsent, wantAccount: true},
		{name: "first may have registered", first: ambiguous, second: unsent},
		{name: "second may have registered", first: unsent, second: ambiguous},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, ticket := accountFixture(t)
			service := testService(t, config)
			share := service.NewShareAuthorization(t.Context())
			defer share.Close()
			pending, resolved := share.Attribution()
			if pending != serviceauthority.ShareAttributionPending || resolved == nil {
				t.Fatal("missing pending attribution")
			}
			for _, address := range []string{"primary", "secondary"} {
				service.nodes.put(address, &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayAnonymous, available: true, expires: config.Now().Add(time.Hour)})
			}
			first := reserveBearer(t, &Source{share: share, address: "primary"}, "")
			if err := service.install(t.Context(), Record{}, ticket, sessionLogin); err != nil {
				t.Fatal(err)
			}
			second := reserveBearer(t, &Source{share: share, address: "secondary"}, "")
			backup := &Source{share: share, address: "account-only"}
			wait := backup.ReserveRegistrationAuthorization()
			if wait.State != serviceauthority.AdmissionPendingAttribution || wait.Reservation != nil {
				t.Fatalf("account-only node acquired authorization during anonymous registration: %s", wait.State.Name())
			}

			first.Reservation.Finish(test.first)
			if test.first == unsent {
				first.Reservation.Finish(unsent)
				select {
				case <-wait.Changed:
					t.Fatal("an anonymous registration was still in flight")
				default:
				}
			}
			second.Reservation.Finish(test.second)
			select {
			case <-wait.Changed:
			default:
				t.Fatal("resolving attribution did not wake the backup")
			}
			wantBearer := ""
			if test.wantAccount {
				wantBearer = ticket.Ticket
			}
			requireBearer(t, backup, wantBearer)
			select {
			case <-resolved:
			default:
				t.Fatal("missing attribution notification")
			}
			identity, changed := share.Attribution()
			want := serviceauthority.ShareAttributionAnonymous
			if test.wantAccount {
				want = serviceauthority.ShareAttributionAccount
			}
			if changed != nil || identity != want {
				t.Fatalf("final attribution = %v, want %v", identity, want)
			}
		})
	}
}

func TestFirstShareUsesNewTicketAfterAnonymousUpgradeFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	config, ticket := accountFixture(t)
	service := testService(t, config)

	upgrade := make(chan struct{}, 1)
	failUpgrade := make(chan struct{})
	anonymous := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			select {
			case upgrade <- struct{}{}:
			default:
			}
		}
		select {
		case <-failUpgrade:
			http.NotFound(w, r)
		case <-ctx.Done():
		}
	}))
	t.Cleanup(anonymous.Close)
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveTestAccountRegistration(t, ctx, w, r, ticket.Ticket)
	}))
	t.Cleanup(backup.Close)

	service.nodes.put(anonymous.URL, &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayAnonymous, available: true, expires: config.Now().Add(time.Hour)})
	share := service.NewShareAuthorization(ctx)
	defer share.Close()
	registration := testRegistrationConfig(t)
	admissions := relayset.NewNetworkAdmissions(relayplan.Plan{Network: []relayplan.Candidate{
		{URL: anonymous.URL}, {URL: backup.URL},
	}}, nil, nil)
	waiting := make(chan struct{}, 1)
	set, err := relayset.NewSender(ctx, []string{anonymous.URL, backup.URL}, func(_ context.Context, address string) (relayset.SenderEndpoint, error) {
		candidate := registration
		candidate.Candidate = relayset.Candidate{PublicURL: address, Authorization: &Source{share: share, address: address}}
		candidate.Attempts = admissions.Control(address)
		candidate.ObserveAttempt = func(attempt relayset.Attempt) {
			if address == backup.URL && attempt.State == relayset.AttemptAuthorization &&
				attempt.Authorization == relayset.AuthorizationPendingAttribution {
				select {
				case waiting <- struct{}{}:
				default:
				}
			}
		}
		return relayset.NewSenderLifecycle(candidate)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer set.StopRecovery()
	for _, stage := range []<-chan struct{}{upgrade, waiting} {
		select {
		case <-stage:
		case <-ctx.Done():
			t.Fatalf("anonymous upgrade or waiting account fallback was not reached: %v", ctx.Err())
		}
	}
	if err := service.install(ctx, Record{}, ticket, sessionLogin); err != nil {
		t.Fatal(err)
	}
	close(failUpgrade)
	if err := set.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	if set.ReadyRelayURL() != backup.URL {
		t.Fatal("the account relay did not publish the original share")
	}
}

func TestFirstShareUsesNewTicketAfterStaleAnonymousAccessDenied(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	config, ticket := accountFixture(t)
	service := testService(t, config)

	dialedAnon := make(chan struct{}, 1)
	releaseDeny := make(chan struct{})
	var staleAnonAuthDials atomic.Int32
	staleAnon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			select {
			case dialedAnon <- struct{}{}:
			default:
			}
			select {
			case <-releaseDeny:
			case <-ctx.Done():
				return
			}
		} else {
			staleAnonAuthDials.Add(1)
		}
		serveTestAccountRegistration(t, ctx, w, r, ticket.Ticket)
	}))
	t.Cleanup(staleAnon.Close)
	accountOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveTestAccountRegistration(t, ctx, w, r, ticket.Ticket)
	}))
	t.Cleanup(accountOnly.Close)

	service.nodes.put(staleAnon.URL, &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayAnonymous, available: true, expires: config.Now().Add(time.Hour)})
	service.nodes.put(accountOnly.URL, &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayAuthenticated, available: true, expires: config.Now().Add(time.Hour)})
	share := service.NewShareAuthorization(ctx)
	defer share.Close()
	registration := testRegistrationConfig(t)
	waiting := make(chan struct{}, 1)
	set, err := relayset.NewSender(ctx, []string{staleAnon.URL, accountOnly.URL}, func(_ context.Context, address string) (relayset.SenderEndpoint, error) {
		candidate := registration
		candidate.Candidate = relayset.Candidate{PublicURL: address, Authorization: &Source{share: share, address: address}}
		candidate.ObserveAttempt = func(attempt relayset.Attempt) {
			if address == accountOnly.URL && attempt.State == relayset.AttemptAuthorization &&
				attempt.Authorization == relayset.AuthorizationPendingAttribution {
				select {
				case waiting <- struct{}{}:
				default:
				}
			}
		}
		return relayset.NewSenderLifecycle(candidate)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer set.StopRecovery()
	for _, stage := range []<-chan struct{}{dialedAnon, waiting} {
		select {
		case <-stage:
		case <-ctx.Done():
			t.Fatalf("stale anonymous dial or pending-attribution wait not reached: %v", ctx.Err())
		}
	}
	if err := service.install(ctx, Record{}, ticket, sessionLogin); err != nil {
		t.Fatal(err)
	}
	close(releaseDeny)
	if err := set.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady() = %v, want account registration to succeed after stale anonymous refusal", err)
	}
	if got := service.nodes.policy(staleAnon.URL, Node{Key: [32]byte{1}}); got != nodeAnonymousUnknown {
		t.Fatalf("stale anonymous cache policy = %v, want evicted (nodeAnonymousUnknown)", got)
	}
	// Both relays must join the account-bound share rather than retiring staleAnon.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		status := set.Status()
		if status.Availability.Available == 2 && status.Availability.Total == 2 && status.Availability.Terminal == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if status := set.Status(); status.Availability.Available != 2 || status.Availability.Total != 2 || status.Availability.Terminal != 0 {
		t.Fatalf("status = %+v, want Available=2 Total=2 Terminal=0 (staleAnon must reauthorize with account ticket)", status)
	}
	if staleAnonAuthDials.Load() == 0 {
		t.Fatal("staleAnon never retried with the installed account ticket")
	}
}

func TestSoleRelayReauthorizesAfterStaleAnonymousAccessDenied(t *testing.T) {
	t.Run("waits for account setup instead of failing and succeeds when ticket arrives", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		config, ticket := accountFixture(t)
		service := testService(t, config)

		var anonDials, authDials atomic.Int32
		relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				anonDials.Add(1)
			} else {
				authDials.Add(1)
			}
			serveTestAccountRegistration(t, ctx, w, r, ticket.Ticket)
		}))
		t.Cleanup(relay.Close)

		service.nodes.put(relay.URL, &nodeState{
			key:         [32]byte{1},
			publicRelay: serviceauthority.RelayAnonymous,
			available:   true,
			expires:     config.Now().Add(time.Hour),
		})
		share := service.NewShareAuthorization(ctx)
		defer share.Close()
		waitingSetup := make(chan struct{}, 1)
		registration := testRegistrationConfig(t)
		set, err := relayset.NewSender(ctx, []string{relay.URL}, func(_ context.Context, address string) (relayset.SenderEndpoint, error) {
			candidate := registration
			candidate.Candidate = relayset.Candidate{PublicURL: address, Authorization: &Source{share: share, address: address}}
			candidate.ObserveAttempt = func(attempt relayset.Attempt) {
				if attempt.State == relayset.AttemptAuthorization &&
					(attempt.Authorization == relayset.AuthorizationPendingSetup || attempt.Authorization == relayset.AuthorizationTemporaryFailure) {
					select {
					case waitingSetup <- struct{}{}:
					default:
					}
				}
			}
			return relayset.NewSenderLifecycle(candidate)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()

		select {
		case <-waitingSetup:
		case <-ctx.Done():
			t.Fatalf("sole relay did not enter account-setup wait after stale anonymous refusal: %v", ctx.Err())
		}
		current, err := service.load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.install(ctx, current, ticket, sessionLogin); err != nil {
			t.Fatal(err)
		}
		if err := set.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady() = %v, want success after ticket installation", err)
		}
		if anonDials.Load() != 1 || authDials.Load() != 1 {
			t.Fatalf("dials anon=%d auth=%d, want 1 and 1", anonDials.Load(), authDials.Load())
		}
	})

	t.Run("does not loop anonymously when discovery still serves stale RelayAnonymous", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		pub, priv, err := ed25519.GenerateKey(strings.NewReader(strings.Repeat("a", 64)))
		if err != nil {
			t.Fatal(err)
		}
		var nodeKey [32]byte
		copy(nodeKey[:], pub)

		config, ticket := accountFixture(t)
		var relayURL string
		var anonDials, discoveries atomic.Int32
		relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				anonDials.Add(1)
			}
			serveTestAccountRegistration(t, ctx, w, r, ticket.Ticket)
		}))
		t.Cleanup(relay.Close)
		relayURL = relay.URL
		endpoint, err := v2.NormalizeRelayEndpoint(relayURL)
		if err != nil {
			t.Fatal(err)
		}
		config.ResolveNode = func(address string) (Node, bool) {
			if address == relayURL {
				return Node{Key: nodeKey}, true
			}
			return Node{}, false
		}
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/.well-known/windshare" {
				discoveries.Add(1)
				body := signTestNodeDescriptor(t, pub, priv, endpoint.IdentityURL, serviceauthority.RelayAnonymous, config.Now())
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}
			return accountReply(t, http.StatusTooManyRequests, fault{
				Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
			}), nil
		})
		service := testService(t, config)
		service.nodes.put(relayURL, &nodeState{
			key:         nodeKey,
			publicRelay: serviceauthority.RelayAnonymous,
			available:   true,
			expires:     config.Now().Add(time.Hour),
		})

		share := service.NewShareAuthorization(ctx)
		defer share.Close()
		source := share.Source(relayURL)
		waiting := make(chan struct{}, 1)
		registration := testRegistrationConfig(t)
		set, err := relayset.NewSender(ctx, []string{relayURL}, func(_ context.Context, address string) (relayset.SenderEndpoint, error) {
			candidate := registration
			candidate.Candidate = relayset.Candidate{PublicURL: address, Authorization: source}
			candidate.ObserveAttempt = func(attempt relayset.Attempt) {
				if attempt.State == relayset.AttemptAuthorization &&
					(attempt.Authorization == relayset.AuthorizationPendingSetup || attempt.Authorization == relayset.AuthorizationTemporaryFailure) {
					select {
					case waiting <- struct{}{}:
					default:
					}
				}
			}
			return relayset.NewSenderLifecycle(candidate)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()

		select {
		case <-waiting:
		case <-ctx.Done():
			t.Fatalf("relay did not settle into waiting authorization: %v", ctx.Err())
		}
		if anonDials.Load() != 1 {
			t.Fatalf("anonymous dials = %d, want 1 (must not loop on stale descriptor)", anonDials.Load())
		}
		if discoveries.Load() != 0 {
			t.Fatalf("discoveries after per-share refusal = %d, want 0", discoveries.Load())
		}
		current, err := service.load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.install(ctx, current, ticket, sessionLogin); err != nil {
			t.Fatal(err)
		}
		if err := set.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady() = %v, want account registration to succeed", err)
		}
	})
}

func TestStaleAnonymousSiblingRetiresCleanlyOnAnonymousCommitAndSurvivesRollback(t *testing.T) {
	t.Run("sibling commits anonymous -> stale relay ineligible at freeze and never redials", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		config, ticket := accountFixture(t)
		service := testService(t, config)

		r0Dialed := make(chan struct{}, 1)
		releaseR0 := make(chan struct{})
		r0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case r0Dialed <- struct{}{}:
			default:
			}
			select {
			case <-releaseR0:
			case <-ctx.Done():
				return
			}
			serveTestAnonymousRegistration(t, ctx, w, r)
		}))
		t.Cleanup(r0.Close)

		var r1Dials atomic.Int32
		r1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r1Dials.Add(1)
			serveTestAccountRegistration(t, ctx, w, r, ticket.Ticket)
		}))
		t.Cleanup(r1.Close)

		for _, addr := range []string{r0.URL, r1.URL} {
			service.nodes.put(addr, &nodeState{
				key:         [32]byte{1},
				publicRelay: serviceauthority.RelayAnonymous,
				available:   true,
				expires:     config.Now().Add(time.Hour),
			})
		}
		share := service.NewShareAuthorization(ctx)
		defer share.Close()
		sources := map[string]*Source{
			r0.URL: {share: share, address: r0.URL},
			r1.URL: {share: share, address: r1.URL},
		}
		r1PendingAttribution := make(chan struct{}, 1)
		registration := testRegistrationConfig(t)
		set, err := relayset.NewSender(ctx, []string{r0.URL, r1.URL}, func(_ context.Context, address string) (relayset.SenderEndpoint, error) {
			candidate := registration
			candidate.Candidate = relayset.Candidate{PublicURL: address, Authorization: sources[address]}
			candidate.ObserveAttempt = func(attempt relayset.Attempt) {
				if address == r1.URL && attempt.State == relayset.AttemptAuthorization &&
					attempt.Authorization == relayset.AuthorizationPendingAttribution {
					select {
					case r1PendingAttribution <- struct{}{}:
					default:
					}
				}
			}
			return relayset.NewSenderLifecycle(candidate)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()

		for _, stage := range []<-chan struct{}{r0Dialed, r1PendingAttribution} {
			select {
			case <-stage:
			case <-ctx.Done():
				t.Fatalf("did not reach r0 in-flight + r1 pending attribution: %v", ctx.Err())
			}
		}
		// While attribution is still pending, r1 remains eligible for a potential account share.
		if !sources[r1.URL].EligibleForShare() {
			t.Fatal("r1 marked ineligible before attribution committed")
		}

		close(releaseR0)
		if err := set.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady() = %v, want r0 anonymous readiness", err)
		}
		if sources[r1.URL].EligibleForShare() {
			t.Fatal("r1 remained eligible for share after r0 committed anonymous")
		}
		frozen := set.FreezeRegistrations(func(url string) bool {
			return sources[url].EligibleForShare()
		})
		if !slices.Equal(frozen.Candidates, []string{r0.URL}) {
			t.Fatalf("frozen candidates = %v, want [%s]", frozen.Candidates, r0.URL)
		}
		if status := set.Status(); status.Availability.Available != 1 || status.Availability.Total != 1 || status.Availability.Terminal != 0 {
			t.Fatalf("status after freeze = %+v, want Available=1 Total=1 Terminal=0", status)
		}
		if got := sources[r1.URL].ReserveRegistrationAuthorization(); got.State != serviceauthority.AdmissionAnonymousDisallowed {
			t.Fatalf("r1 authorization after anonymous commit = %+v, want anonymous_disallowed", got)
		}
		if r1Dials.Load() != 1 {
			t.Fatalf("r1 dials = %d, want 1 (must not redial anonymously)", r1Dials.Load())
		}
		// Per-share refusal must stay scoped to this share so a later share can
		// use r1 anonymously if its policy switches back.
		service.nodes.put(r1.URL, &nodeState{
			key:         [32]byte{1},
			publicRelay: serviceauthority.RelayAnonymous,
			available:   true,
			expires:     config.Now().Add(time.Hour),
		})
		laterShare := service.NewShareAuthorization(ctx)
		defer laterShare.Close()
		laterAuth := (&Source{share: laterShare, address: r1.URL}).ReserveRegistrationAuthorization()
		if laterAuth.State != serviceauthority.AdmissionReady || !laterAuth.Anonymous {
			t.Fatalf("later share authorization on r1 = %+v, want ready anonymous", laterAuth)
		}
		laterAuth.Reservation.Finish(serviceauthority.RegistrationNotSent)
	})

	t.Run("sibling rolls back unsent -> stale relay wakes and succeeds with account ticket", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		config, ticket := accountFixture(t)
		service := testService(t, config)

		r0Dialed := make(chan struct{}, 1)
		releaseR0 := make(chan struct{})
		r0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				select {
				case r0Dialed <- struct{}{}:
				default:
				}
				select {
				case <-releaseR0:
				case <-ctx.Done():
					return
				}
			}
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		t.Cleanup(r0.Close)

		r1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveTestAccountRegistration(t, ctx, w, r, ticket.Ticket)
		}))
		t.Cleanup(r1.Close)

		for _, addr := range []string{r0.URL, r1.URL} {
			service.nodes.put(addr, &nodeState{
				key:         [32]byte{1},
				publicRelay: serviceauthority.RelayAnonymous,
				available:   true,
				expires:     config.Now().Add(time.Hour),
			})
		}
		share := service.NewShareAuthorization(ctx)
		defer share.Close()
		r1PendingAttribution := make(chan struct{}, 1)
		registration := testRegistrationConfig(t)
		set, err := relayset.NewSender(ctx, []string{r0.URL, r1.URL}, func(_ context.Context, address string) (relayset.SenderEndpoint, error) {
			candidate := registration
			candidate.Candidate = relayset.Candidate{PublicURL: address, Authorization: &Source{share: share, address: address}}
			candidate.ObserveAttempt = func(attempt relayset.Attempt) {
				if address == r1.URL && attempt.State == relayset.AttemptAuthorization &&
					attempt.Authorization == relayset.AuthorizationPendingAttribution {
					select {
					case r1PendingAttribution <- struct{}{}:
					default:
					}
				}
			}
			return relayset.NewSenderLifecycle(candidate)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()

		for _, stage := range []<-chan struct{}{r0Dialed, r1PendingAttribution} {
			select {
			case <-stage:
			case <-ctx.Done():
				t.Fatalf("did not reach r0 in-flight + r1 pending attribution: %v", ctx.Err())
			}
		}
		current, err := service.load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.install(ctx, current, ticket, sessionLogin); err != nil {
			t.Fatal(err)
		}
		close(releaseR0)
		if err := set.WaitReady(ctx); err != nil {
			t.Fatalf("WaitReady() = %v, want r1 to succeed with account ticket after r0 rolled back", err)
		}
		if set.ReadyRelayURL() != r1.URL {
			t.Fatalf("ReadyRelayURL() = %q, want %q", set.ReadyRelayURL(), r1.URL)
		}
	})
}

func TestAccountReservationNotSentReleasesTentativeCredential(t *testing.T) {
	config, first := accountFixture(t)
	second := otherAccount(t, config, first)
	service := testService(t, config)

	// Share created before any account exists has no pre-bound credential.
	unbound := service.NewShareAuthorization(t.Context())
	defer unbound.Close()
	if err := service.install(t.Context(), Record{}, first, sessionLogin); err != nil {
		t.Fatal(err)
	}
	// Share created after login explicitly owns the pre-bound credential.
	prebound := service.NewShareAuthorization(t.Context())
	defer prebound.Close()

	firstAttempt := reserveBearer(t, &Source{share: unbound, address: "primary"}, first.Ticket)
	secondAttempt := reserveBearer(t, &Source{share: unbound, address: "secondary"}, first.Ticket)
	firstAttempt.Reservation.Finish(serviceauthority.RegistrationNotSent)
	service.mu.Lock()
	stillRetained := unbound.credential != nil
	service.mu.Unlock()
	if !stillRetained {
		t.Fatal("released tentative credential while another attempt was still in flight")
	}
	secondAttempt.Reservation.Finish(serviceauthority.RegistrationNotSent)
	service.mu.Lock()
	releasedAfterAllNotSent := unbound.credential == nil
	service.mu.Unlock()
	if !releasedAfterAllNotSent {
		t.Fatal("tentative credential stayed retained after all unsent reservations rolled back")
	}

	// Pre-bound shares keep their selected credential across unsent attempts.
	preboundAttempt := reserveBearer(t, &Source{share: prebound, address: "primary"}, first.Ticket)
	preboundAttempt.Reservation.Finish(serviceauthority.RegistrationNotSent)
	service.mu.Lock()
	preboundKept := prebound.credential != nil
	service.mu.Unlock()
	if !preboundKept {
		t.Fatal("pre-bound share lost its selected credential on unsent attempt")
	}

	if err := service.install(t.Context(), cachedRecord(first), second, sessionLogin); err != nil {
		t.Fatal(err)
	}
	requireBearer(t, &Source{share: unbound, address: "primary"}, second.Ticket)
	requireBearer(t, &Source{share: prebound, address: "primary"}, first.Ticket)
}

func TestAnonymousShareExcludesKnownAccountOnlyRelayWithoutDialing(t *testing.T) {
	config, ticket := accountFixture(t)
	service := testService(t, config)
	service.nodes.put("anonymous-node", &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayAnonymous, available: true, expires: config.Now().Add(time.Hour)})
	service.nodes.put("account-only", &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayAuthenticated, available: true, expires: config.Now().Add(time.Hour)})
	service.nodes.put("budget-exhausted", &nodeState{key: [32]byte{1}, publicRelay: serviceauthority.RelayBudgetExhausted, available: true, expires: config.Now().Add(time.Hour)})

	share := service.NewShareAuthorization(t.Context())
	defer share.Close()
	anonSource := &Source{share: share, address: "anonymous-node"}
	accountOnlySource := &Source{share: share, address: "account-only"}
	budgetSource := &Source{share: share, address: "budget-exhausted"}
	unknownSource := &Source{share: share, address: "uncached-node"}

	// Before attribution commits, account-only nodes remain eligible (the share could still bind an account).
	if !accountOnlySource.EligibleForShare() {
		t.Fatal("account-only relay marked ineligible before attribution committed")
	}

	reserved := anonSource.ReserveRegistrationAuthorization()
	if reserved.State != serviceauthority.AdmissionReady || reserved.Bearer != "" || !reserved.Anonymous {
		t.Fatalf("anonymous reservation = %+v, want ready anonymous", reserved)
	}
	reserved.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)

	if accountOnlySource.EligibleForShare() {
		t.Fatal("known account-only relay stayed eligible after anonymous commit")
	}
	if !anonSource.EligibleForShare() || !unknownSource.EligibleForShare() || !budgetSource.EligibleForShare() {
		t.Fatal("anonymous, uncached, or transiently budget-exhausted relay wrongly excluded after anonymous commit")
	}

	excluded := accountOnlySource.ReserveRegistrationAuthorization()
	if excluded.State != serviceauthority.AdmissionAnonymousDisallowed || excluded.Bearer != "" || excluded.Anonymous {
		t.Fatalf("account-only relay authorization = %+v, want anonymous_disallowed", excluded)
	}
	// Transiently budget-exhausted and uncached nodes stay retryable on already-anonymous shares.
	for _, candidate := range []*Source{budgetSource, unknownSource} {
		fallback := candidate.ReserveRegistrationAuthorization()
		if fallback.State != serviceauthority.AdmissionReady || fallback.Bearer != "" || !fallback.Anonymous {
			t.Fatalf("%s after anonymous commit = %+v, want ready anonymous", candidate.address, fallback)
		}
	}

	// Account-bound shares must never set Anonymous=true and keep account-only nodes eligible.
	if err := service.install(t.Context(), Record{}, ticket, sessionLogin); err != nil {
		t.Fatal(err)
	}
	accountShare := service.NewShareAuthorization(t.Context())
	defer accountShare.Close()
	accountAuth := (&Source{share: accountShare, address: "account-only"}).ReserveRegistrationAuthorization()
	if accountAuth.State != serviceauthority.AdmissionReady || accountAuth.Bearer != ticket.Ticket || accountAuth.Anonymous {
		t.Fatalf("account authorization = %+v, want ready non-anonymous ticket", accountAuth)
	}
}

func testRegistrationConfig(t *testing.T) relayset.SenderLifecycleConfig {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	capability, err := link.NewSenderAuthenticated(make([]byte, link.ReadSecretBytes), public, nil)
	if err != nil {
		t.Fatal(err)
	}
	rawID, err := base64.RawURLEncoding.DecodeString(capability.ShareID)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, token := []byte("test publication"), v2.ResumeToken{1}
	fresh, err := relayv2.NewFreshRegisterInit(v2.ShareID(rawID), v2.ShareInstance{1}, v2.PKHash(capability.PKHash), descriptor, token)
	if err != nil {
		t.Fatal(err)
	}
	return relayset.SenderLifecycleConfig{Fresh: fresh, PrivateKey: private, Descriptor: descriptor, ResumeToken: token}
}

func serveTestAccountRegistration(t *testing.T, ctx context.Context, w http.ResponseWriter, r *http.Request, ticket string) {
	t.Helper()
	serveTestRegistration(t, ctx, w, r, "Bearer "+ticket)
}

func serveTestAnonymousRegistration(t *testing.T, ctx context.Context, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	serveTestRegistration(t, ctx, w, r, "")
}

func serveTestRegistration(t *testing.T, ctx context.Context, w http.ResponseWriter, r *http.Request, requiredAuth string) {
	t.Helper()
	socket, err := websocket.Accept(w, r, nil)
	if err != nil {
		t.Error(err)
		return
	}
	defer socket.CloseNow()
	_, encoded, err := socket.Read(ctx)
	if err != nil {
		return
	}
	init, err := v2.ParseDeliveryRegisterInit(encoded)
	if err != nil {
		t.Error(err)
		return
	}
	if requiredAuth != "" && r.Header.Get("Authorization") != requiredAuth {
		denied, _ := (v2.ErrorFrame{Code: v2.ErrorAccessDenied}).MarshalBinary()
		_ = socket.Write(ctx, websocket.MessageBinary, denied)
		return
	}

	challenge, _ := (v2.Challenge{
		Purpose: v2.ChallengeRegister, ID: v2.ChallengeID{1}, Nonce: v2.ChallengeNonce{1},
		ExpiresAtUnixSeconds: uint64(time.Now().Add(time.Minute).Unix()),
	}).MarshalBinary()
	if err := socket.Write(ctx, websocket.MessageBinary, challenge); err != nil {
		return
	}
	for range 2 {
		if _, _, err := socket.Read(ctx); err != nil {
			return
		}
	}
	registered, _ := (v2.Registered{
		ShareID: init.Registration.ShareID, ShareInstance: init.Registration.ShareInstance,
		DescriptorDigest: init.Registration.DescriptorDigest,
	}).MarshalBinary()
	if err := socket.Write(ctx, websocket.MessageBinary, registered); err == nil {
		<-ctx.Done()
	}
}
