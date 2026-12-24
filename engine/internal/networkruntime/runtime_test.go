package networkruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func fixtureDirectory(t *testing.T) networkdirectory.Config {
	t.Helper()
	return fixtureDirectoryEntry(t, "valid")
}

func fixtureDirectoryEntry(t *testing.T, name string) networkdirectory.Config {
	t.Helper()
	data, err := os.ReadFile("../../../testdata/network/directory.json")
	if err != nil {
		t.Fatal(err)
	}
	type entry struct {
		Name     string
		Envelope json.RawMessage
	}
	var fixture struct {
		Now     time.Time
		Roots   []struct{ ID, Key string }
		Entries []entry
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	key, _ := base64.RawURLEncoding.DecodeString(fixture.Roots[0].Key)
	index := slices.IndexFunc(fixture.Entries, func(e entry) bool { return e.Name == name })
	if index < 0 {
		t.Fatalf("unknown directory fixture %q", name)
	}
	return networkdirectory.Config{
		Network:  "test",
		Roots:    []nodedirectory.Root{{ID: fixture.Roots[0].ID, Key: ed25519.PublicKey(key)}},
		Embedded: fixture.Entries[index].Envelope,
		Now:      func() time.Time { return fixture.Now },
	}
}

func fixtureRuntime(t *testing.T) *Runtime {
	t.Helper()
	return fixtureRuntimeWithDirectory(t, fixtureDirectory(t))
}

func fixtureRuntimeWithDirectory(t *testing.T, config networkdirectory.Config) *Runtime {
	t.Helper()
	r, err := New(nil, config.Now, "", diagnostics.Sink{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.directory, err = networkdirectory.New(config)
	if err != nil {
		t.Fatal(err)
	}
	r.config.LinkHost, r.config.BackupEntry = "https://front.example", "https://backup.example"
	t.Cleanup(r.Close)
	return r
}

func TestShareAndReceiveUseFirstSnapshotWhileOtherAliasesArePending(t *testing.T) {
	config := fixtureDirectory(t)
	snapshot := config.Embedded
	config.Embedded = nil
	config.Mirrors = []string{"https://one.example/network", "https://two.example/network"}
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		calls := 0
		config.Fetch = func(req *http.Request) ([]byte, error) {
			calls++
			if calls == 1 {
				<-release
				return snapshot, nil
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		directory, err := networkdirectory.New(config)
		if err != nil {
			t.Fatal(err)
		}
		defer directory.Close()
		synctest.Wait()
		r := &Runtime{directory: directory}
		done := make(chan error, 1)
		go func() {
			plan, err := r.bootstrap(t.Context(), community.Scope{}, relayconfig.Config{}, false, func() (relayplan.Plan, error) {
				var plan relayplan.Plan
				if _, usable := directory.Snapshot(); usable {
					plan.Network = []relayplan.Candidate{{URL: "https://jp1.example"}}
				}
				return plan, nil
			})
			if err == nil && len(plan.Network) == 0 {
				err = errors.New("no usable nodes")
			}
			done <- err
		}()
		var receivers []<-chan string
		for _, aliases := range [][]string{{"jp1"}, {"jp1", "unknown"}} {
			capability := link.Link{ShareID: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, v2.ShareIDBytes)), NodeAliases: aliases}
			known, discovery, err := r.Resolve(capability)
			if err != nil || len(known) != 0 || discovery == nil {
				t.Fatalf("cold resolve returned %v, %v", known, err)
			}
			dialed := make(chan string, 2)
			receiver, err := relayset.NewReceiver(t.Context(), relayset.ReceiverConfig{
				Receiver: liveshare.ReceiverConfig{Capability: capability}, Discovery: discovery,
				Dial: func(ctx context.Context, cfg relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
					dialed <- cfg.RelayBaseURL
					<-ctx.Done()
					return nil, ctx.Err()
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer receiver.Close()
			receivers = append(receivers, dialed)
		}
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("concurrent consumers started %d reads", calls)
		}
		start := time.Now()
		close(release)
		synctest.Wait()
		if calls != 2 || !start.Equal(time.Now()) {
			t.Fatalf("expected second mirror still pending, reads=%d elapsed=%s", calls, time.Since(start))
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("sharing waited for an unrelated alias")
		}
		for i, dialed := range receivers {
			if len(dialed) != 1 || <-dialed != "https://jp1.example" {
				t.Fatalf("receiver %d did not dial the first available endpoint exactly once", i)
			}
		}
	})
}

func TestPartialDirectoryOutagePacesAliasReadsAcrossReceiverRetries(t *testing.T) {
	config := fixtureDirectory(t)
	synctest.Test(t, func(t *testing.T) {
		started, now := time.Now(), config.Now()
		config.Now = func() time.Time { return now.Add(time.Since(started)) }
		config.Mirrors = []string{"https://one.example/network", "https://two.example/network"}
		config.Order = func(int) []int { return []int{0, 1} }
		var reads []time.Duration
		config.Fetch = func(req *http.Request) ([]byte, error) {
			reads = append(reads, time.Since(started))
			if req.URL.Host == "two.example" {
				return nil, errors.New("offline")
			}
			return config.Embedded, nil
		}
		directory, err := networkdirectory.New(config)
		if err != nil {
			t.Fatal(err)
		}
		defer directory.Close()
		synctest.Wait()
		reads = nil // Exclude the independent startup read.
		runtime := &Runtime{directory: directory}
		capability := link.Link{
			ShareID:     base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, v2.ShareIDBytes)),
			NodeAliases: []string{"unknown"},
		}
		_, discovery, err := runtime.Resolve(capability)
		if err != nil {
			t.Fatal(err)
		}
		recovery, err := relayset.NewReceiverRecovery(relayset.ReceiverRecoveryOptions{
			Jitter: func(delay time.Duration) time.Duration { return delay },
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = recovery.Join(t.Context(), relayset.ReceiverConfig{
			Receiver: liveshare.ReceiverConfig{Capability: capability}, Discovery: discovery,
		})
		if !errors.Is(err, relayset.ErrReceiverUnavailable) || time.Since(started) != relayset.ReceiverInitialWait {
			t.Fatalf("join ended after %v: %v", time.Since(started), err)
		}
		// A newly published node should get another chance after one second,
		// without every fast relay retry starting a new round of mirror reads.
		if len(reads) < 4 || len(reads) > 6 || reads[2] != time.Second {
			t.Fatalf("mirror reads during one join window: %v", reads)
		}
	})
}

func TestPlanningPreservesExplicitIntentAndFrontendAuthority(t *testing.T) {
	r := fixtureRuntime(t)
	candidate := relayprofile.Candidate{PublicURL: "https://own.example"}
	for _, test := range []struct {
		intent relayprofile.Intent
		count  int
	}{
		{relayprofile.Plan([]relayprofile.Candidate{candidate}), 2},
		{relayprofile.OnlyConfigured([]relayprofile.Candidate{candidate}), 1},
		{relayprofile.UseExplicit([]relayprofile.Candidate{candidate}), 1},
	} {
		selected, err := r.Plan(context.Background(), test.intent, "https://explicit.example")
		if err != nil || len(selected.Relays) != test.count || selected.Frontend != "https://explicit.example" || selected.AlternateFrontend != "" {
			t.Fatal(selected, err)
		}
	}
	if selected, err := r.Plan(context.Background(), relayprofile.Plan(nil), ""); err != nil || selected.Frontend != r.config.LinkHost || selected.AlternateFrontend != r.config.BackupEntry {
		t.Fatalf("default built-in frontend = (%q, %q), err = %v", selected.Frontend, selected.AlternateFrontend, err)
	}
	backupReady := false
	r.httpTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		status := http.StatusServiceUnavailable
		if req.URL.String() == r.config.BackupEntry && backupReady {
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})
	r.checkFrontends()
	if got := r.frontend(""); got.primary != r.config.LinkHost || got.alternate != r.config.BackupEntry {
		t.Fatal("unverified backup selected", got)
	}
	backupReady = true
	r.checkFrontends()
	if got := r.frontend(""); got.primary != r.config.BackupEntry || got.alternate != r.config.LinkHost {
		t.Fatal(got)
	}
	if selected, err := r.Plan(context.Background(), relayprofile.Plan(nil), ""); err != nil || selected.Frontend != r.config.BackupEntry || selected.AlternateFrontend != r.config.LinkHost {
		t.Fatalf("fallback built-in frontend = (%q, %q), err = %v", selected.Frontend, selected.AlternateFrontend, err)
	}
	r.config.BackupEntry = "https://FRONT.example/"
	backupReady = false
	r.checkFrontends()
	if got := r.frontend(""); got.primary != r.config.LinkHost || got.alternate != "" {
		t.Fatalf("equivalent backup host exposed duplicate alternate: %+v", got)
	}
	r.config.BackupEntry = ""
	if got := r.frontend(""); got.primary != r.config.LinkHost || got.alternate != "" {
		t.Fatalf("missing backup host exposed alternate: %+v", got)
	}
	if _, err := r.Plan(context.Background(), relayprofile.OnlyConfigured(nil), ""); !errors.Is(err, relayprofile.ErrCandidatesRequired) || errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if _, err := r.Plan(context.Background(), relayprofile.UseExplicit([]relayprofile.Candidate{{PublicURL: "bad"}}), ""); err == nil {
		t.Fatal("invalid explicit relay")
	}
	if _, err := r.Plan(context.Background(), relayprofile.Plan(nil), "invalid"); err == nil {
		t.Fatal("invalid explicit frontend")
	}
}

func TestPublicationKeepsPendingHintsAndOmitsRejectedRegistrations(t *testing.T) {
	selection := Selection{useAliases: true, Plan: relayplan.Plan{
		Configured: []relayplan.Candidate{{URL: "ready"}, {URL: "rejected"}, {URL: "pending"}},
		Network:    []relayplan.Candidate{{URL: "failed-node", Alias: "one"}, {URL: "pending-node", Alias: "two"}},
		Standby:    []relayplan.Candidate{{URL: "standby", Alias: "three"}, {URL: "dormant", Alias: "four"}},
	}}
	capability := link.Link{Relays: []string{"ready", "rejected", "pending", "failed-node", "pending-node"}}
	selection.PublishRelayHints(&capability, []string{"ready", "pending", "pending-node", "standby"})
	if !slices.Equal(capability.Relays, []string{"ready", "pending"}) || !slices.Equal(capability.NodeAliases, []string{"two", "three"}) {
		t.Fatal(capability.Relays, capability.NodeAliases)
	}
	selection.useAliases = false
	custom := link.Link{Relays: []string{"ready", "pending-node"}}
	selection.PublishRelayHints(&custom, []string{"ready", "pending-node"})
	if !slices.Contains(custom.Relays, "pending-node") || len(custom.NodeAliases) != 0 {
		t.Fatal("custom frontend lost the explicit network endpoint", custom)
	}
}

func TestAliasResolutionReturnsKnownPathsBeforeRefresh(t *testing.T) {
	r := fixtureRuntime(t)
	known, expand, err := r.Resolve(link.Link{Relays: []string{"https://own.example"}, NodeAliases: []string{"jp1", "unknown"}})
	if err != nil || len(known) != 2 || expand == nil {
		t.Fatal(known, err)
	}
	if _, pending := expand(); pending == nil || !errors.Is(pending.Cause, ErrUnavailable) || pending.Refresh != nil {
		t.Fatalf("unconfigured mirrors must not poll: %+v", pending)
	}
	known, expand, err = r.Resolve(link.Link{Relays: []string{"https://jp1.example"}, NodeAliases: []string{"jp1"}})
	if err != nil || len(known) != 1 || expand != nil {
		t.Fatal(known, err)
	}
	if _, _, err := r.Resolve(link.Link{NodeAliases: []string{"BAD"}}); err == nil {
		t.Fatal("invalid alias")
	}
	if _, _, err := r.Resolve(link.Link{NodeAliases: make([]string, 9)}); err == nil {
		t.Fatal("unbounded aliases")
	}
	if _, err := uniqueEndpoints([]string{"https://a.example", "invalid"}); err == nil {
		t.Fatal("invalid endpoint")
	}
}

func TestVerifiedAliasesRequireMatchingEndpointInUsableSnapshot(t *testing.T) {
	r := fixtureRuntime(t)
	if got := r.VerifiedAliases([]string{"https://other.example", "https://jp1.example/other"}); len(got) != 0 {
		t.Fatalf("unrelated endpoint matched: %v", got)
	}
	if got := r.VerifiedAliases([]string{"https://JP1.example:443/?access=private"}); !slices.Equal(got, []string{"jp1"}) {
		t.Fatalf("aliases for normalized endpoint: %v", got)
	}
}

func TestLibraryRuntimeHasNoImplicitInfrastructure(t *testing.T) {
	r, err := New(nil, time.Now, "", diagnostics.Sink{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Plan(context.Background(), relayprofile.Plan(nil), ""); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if failure := r.Unavailability(); failure == nil || failure.Reason != networkdirectory.Unprovisioned {
		t.Fatal("unprovisioned runtime was reported as an outage", failure)
	}
	if _, _, err := r.Resolve(link.Link{NodeAliases: []string{"jp1"}}); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	known, expand, err := r.Resolve(link.Link{Relays: []string{"https://explicit.example"}, NodeAliases: []string{"jp1"}})
	if err != nil || len(known) != 1 || expand == nil {
		t.Fatal(known, err)
	}
	if _, pending := expand(); pending == nil || !errors.Is(pending.Cause, ErrUnavailable) || pending.Refresh != nil {
		t.Fatalf("unprovisioned discovery = %+v", pending)
	}
}

type brokenCache struct {
	networkdirectory.MemoryCache
	err error
}

func (c *brokenCache) Load(context.Context) (networkdirectory.Record, error) {
	return networkdirectory.Record{}, c.err
}

func TestUnreadableTrustStatePreservesExplicitRelays(t *testing.T) {
	cause := errors.New("trust state unavailable")
	r, err := New(&networkconfig.Config{Directory: networkdirectory.Config{
		Network: "test", Cache: &brokenCache{err: cause},
	}}, time.Now, "", diagnostics.Sink{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	candidate := relayprofile.Candidate{PublicURL: "https://own.example"}
	for _, intent := range []relayprofile.Intent{relayprofile.Plan([]relayprofile.Candidate{candidate}), relayprofile.UseExplicit([]relayprofile.Candidate{candidate})} {
		selected, err := r.Plan(context.Background(), intent, "https://front.example")
		if err != nil || len(selected.Relays) != 1 || selected.Relays[0] != candidate.Registration() {
			t.Fatal(selected, err)
		}
	}
	if _, err := r.Plan(context.Background(), relayprofile.Plan(nil), ""); !errors.Is(err, ErrUnavailable) || !errors.Is(err, cause) {
		t.Fatal("directory must fail closed without resetting trust", err)
	}
	if failure := r.Unavailability(); failure == nil || failure.Reason != networkdirectory.TrustStateUnreadable || !failure.RetryAt.IsZero() {
		t.Fatal("local trust failure was reported as a temporary outage", failure)
	}
}

func TestEngineDiagnosticsCaptureFrontendHealthAndDirectoryInitFailure(t *testing.T) {
	var slogOutput bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&slogOutput, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	linkServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer linkServer.Close()
	backupServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backupServer.Close()

	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	scope := diagnostics.Scope{EngineID: "engine-net"}
	cause := errors.New("corrupt trust store")
	r, err := New(&networkconfig.Config{
		Directory:   networkdirectory.Config{Network: "test", Cache: &brokenCache{err: cause}},
		LinkHost:    linkServer.URL,
		BackupEntry: backupServer.URL,
	}, time.Now, "", stream.Sink().Bind(scope), nil)
	if err != nil {
		t.Fatal(err)
	}
	var sawInitFailure, sawFrontendHealth bool
	deadline := time.After(5 * time.Second)
	for !(sawInitFailure && sawFrontendHealth) {
		select {
		case record := <-stream.Records():
			if record.Scope() != scope {
				t.Fatalf("unexpected scope: %+v", record.Scope())
			}
			switch record.Name() {
			case "network_directory_initialization_failed":
				if record.Payload().Get("reason").Text() == string(networkdirectory.TrustStateUnreadable) &&
					record.Payload().Get("network").Text() == "test" {
					sawInitFailure = true
				}
			case "network_frontend_health":
				if record.Payload().Get("link_host").Text() == linkServer.URL &&
					!record.Payload().Get("reachable").Bool() &&
					record.Payload().Get("backup_entry").Text() == backupServer.URL &&
					record.Payload().Get("backup_reachable").Bool() &&
					record.Payload().Get("network_generation").Uint() >= 1 {
					sawFrontendHealth = true
				}
			}
		case <-deadline:
			r.Close()
			t.Fatalf("timed out waiting for engine diagnostics: init=%t frontend=%t", sawInitFailure, sawFrontendHealth)
		}
	}
	r.Close()
	stream.Close()
	if slogOutput.Len() != 0 {
		t.Fatalf("networkruntime bypassed diagnostics sink via slog: %s", slogOutput.String())
	}
}

func TestEngineDiagnosticsCaptureAccountIssuanceWithoutSlog(t *testing.T) {
	var slogOutput bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&slogOutput, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	data, err := os.ReadFile("../../../testdata/network/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Now     int64
		Root    string
		Session map[string]any
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	root, err := serviceauthority.PublicKey(fixture.Root)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Secret string `json:"client_secret"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply := make(map[string]any, len(fixture.Session))
		maps.Copy(reply, fixture.Session)
		if body.Secret != "" {
			reply["credential_secret"] = body.Secret
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()

	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	scope := diagnostics.Scope{EngineID: "engine-acct"}
	r, err := New(&networkconfig.Config{
		Directory: networkdirectory.Config{Network: "test"},
		Authority: &account.Config{
			URL:   server.URL,
			Root:  root,
			Store: &account.MemoryStore{},
		},
	}, func() time.Time { return time.Unix(fixture.Now, 0) }, "", stream.Sink().Bind(scope), nil)
	if err != nil {
		t.Fatal(err)
	}
	if outcome, err := r.Accounts().RefreshOnce(t.Context()); err != nil || outcome != account.RefreshSucceeded {
		r.Close()
		t.Fatalf("refresh = %s, %v", outcome, err)
	}
	r.Close()
	stream.Close()

	var sawState, sawIssued bool
	for record := range stream.Records() {
		if record.Scope() != scope {
			t.Fatalf("unexpected scope: %+v", record.Scope())
		}
		switch record.Name() {
		case "account_state_changed":
			sawState = true
		case "account_ticket_issued":
			sawIssued = true
		}
	}
	if !sawState || !sawIssued {
		t.Fatalf("missing account diagnostics in engine stream: state=%t issued=%t", sawState, sawIssued)
	}
	if slogOutput.Len() != 0 {
		t.Fatalf("networkruntime account service bypassed diagnostics sink via slog: %s", slogOutput.String())
	}
}

type fakeNetworkSource struct {
	mu    sync.Mutex
	state networkstate.State
}

func (s *fakeNetworkSource) Snapshot(context.Context) (networkstate.State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, nil
}

func (s *fakeNetworkSource) setIP(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = networkstate.State{Addresses: []networkstate.Address{{IP: netip.MustParseAddr(ip), InterfaceIndex: 1}}}
}

func TestNetworkChangeResetsDirectoryBackoffForExplicitAliasResolve(t *testing.T) {
	data, err := os.ReadFile("../../../testdata/network/directory.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Now     time.Time
		Roots   []struct{ ID, Key string }
		Entries []struct{ Envelope json.RawMessage }
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	key, _ := base64.RawURLEncoding.DecodeString(fixture.Roots[0].Key)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		now := func() time.Time { return fixture.Now.Add(time.Since(start)) }

		source := &fakeNetworkSource{}
		source.setIP("192.0.2.1")
		watcher := networkstate.NewWatcher(networkstate.WatcherConfig{
			Source:   source,
			Debounce: networkstate.DefaultDebounce,
			Interval: time.Hour,
			Now:      now,
		})
		defer watcher.Close()

		var online atomic.Bool
		release := make(chan struct{})
		r, err := New(&networkconfig.Config{
			Directory: networkdirectory.Config{
				Network: "test",
				Roots:   []nodedirectory.Root{{ID: fixture.Roots[0].ID, Key: ed25519.PublicKey(key)}},
				Mirrors: []string{"https://mirror.example/directory"},
				Fetch: func(req *http.Request) ([]byte, error) {
					if !online.Load() {
						// Hold the startup offline pass open so the explicit alias resolve
						// joins it instead of racing the 30s failure cooldown.
						select {
						case <-release:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
						return nil, errors.New("offline")
					}
					return fixture.Entries[0].Envelope, nil
				},
			},
		}, now, "", diagnostics.Sink{}, watcher)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		synctest.Wait()

		// Seed failure backoff via an explicit alias refresh while offline.
		_, expand, err := r.Resolve(link.Link{NodeAliases: []string{"jp1"}})
		if err != nil || expand == nil {
			t.Fatalf("Resolve = (expand=%t, err=%v)", expand != nil, err)
		}
		var unavailable *networkdirectory.UnavailableError
		_, pending := expand()
		if pending == nil || pending.Refresh == nil {
			t.Fatalf("expected refreshable alias, got %+v", pending)
		}
		refreshErr := make(chan error, 1)
		go func() { refreshErr <- pending.Refresh(t.Context(), nil) }()
		synctest.Wait()
		close(release)
		if err := <-refreshErr; !errors.As(err, &unavailable) || unavailable.RetryAt.IsZero() {
			t.Fatalf("expected offline cooldown error, got %v", err)
		}
		synctest.Wait()
		_, pending = expand()
		if pending == nil || pending.Refresh != nil || pending.Schedule != relayset.ScheduleDiscovery(networkdirectory.ExplicitRetryCooldown) {
			t.Fatalf("missing cooldown for existing lookup: %+v", pending)
		}

		// Initial baseline observation must not reset directory backoff.
		if _, err := watcher.Snapshot(t.Context()); err != nil {
			t.Fatal(err)
		}
		if r.directory.RetryAt().IsZero() {
			t.Fatal("initial network poll unexpectedly cleared directory backoff")
		}

		// Switching networks after debounce clears directory backoff via the shared watcher.
		online.Store(true)
		source.setIP("192.0.2.2")
		_, _, _ = watcher.Step(t.Context())
		time.Sleep(networkstate.DefaultDebounce)
		_, _, _ = watcher.Step(t.Context())
		synctest.Wait()
		if !r.directory.RetryAt().IsZero() {
			t.Fatal("network change did not clear directory backoff")
		}

		select {
		case <-pending.Changed:
		default:
			t.Fatal("network change did not wake pending discovery")
		}
		known, pending := expand()
		if pending != nil {
			if err := pending.Refresh(t.Context(), nil); err != nil {
				t.Fatalf("alias expand after network change failed: %v", err)
			}
			known, pending = expand()
		}
		if pending != nil {
			t.Fatalf("alias still pending after recovery: %+v", pending)
		}
		if !slices.Equal(known, []string{"https://jp1.example"}) {
			t.Fatalf("resolved endpoints = %v, want [https://jp1.example]", known)
		}
	})
}
