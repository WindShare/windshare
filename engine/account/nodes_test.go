package account

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
)

func loadNodeDiscoveryFixture(t *testing.T) (int64, [32]byte, json.RawMessage) {
	t.Helper()
	data, err := os.ReadFile("../../testdata/network/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Now        int64
		NodeKey    string `json:"node_key"`
		Descriptor json.RawMessage
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	key, err := serviceauthority.PublicKey(fixture.NodeKey)
	if err != nil {
		t.Fatal(err)
	}
	return fixture.Now, key, fixture.Descriptor
}

func TestSignedNodeDiscoveryBindsFullWebSocketEndpointWithoutAppendingTwice(t *testing.T) {
	nowUnix, key, rawDescriptor := loadNodeDiscoveryFixture(t)
	config, _ := accountFixture(t)
	config.Now = func() time.Time { return time.Unix(nowUnix, 0) }
	config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/.well-known/windshare" || request.Header.Get("Authorization") != "" {
			t.Fatal("discovery leaked authority or used a transfer endpoint", request.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(rawDescriptor)))}, nil
	})
	service := testService(t, config)
	descriptor, err := service.nodes.discover(t.Context(), "https://node.example", key)
	if err != nil || descriptor.PublicRelay != serviceauthority.RelayAnonymous {
		t.Fatal(descriptor, err)
	}
	if _, err := service.nodes.discover(t.Context(), "https://node.example/another-base", key); err == nil {
		t.Fatal("node moved its signed endpoint")
	}
	key[0] ^= 1
	if _, err := service.nodes.discover(t.Context(), "https://node.example", key); err == nil {
		t.Fatal("directory-pinned node key was ignored")
	}
}

func TestLoggedInShareSkipsNodeDiscovery(t *testing.T) {
	nowUnix, key, rawDescriptor := loadNodeDiscoveryFixture(t)
	synctest.Test(t, func(t *testing.T) {
		config, initial := accountFixture(t)
		start := time.Now()
		base := time.Unix(nowUnix, 0)
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{record: cachedRecord(initial)}
		config.ResolveNode = func(address string) (Node, bool) {
			if address == "https://node.example" {
				return Node{Key: key}, true
			}
			return Node{}, false
		}
		var requests, discoveries atomic.Int32
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			requests.Add(1)
			if request.URL.Path == "/.well-known/windshare" {
				discoveries.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(rawDescriptor)))}, nil
			}
			return accountReply(t, http.StatusOK, initial), nil
		})
		service := testService(t, config)
		share := service.NewShareAuthorization(t.Context())
		defer share.Close()
		source := share.Source("https://node.example")
		auth := source.ReserveRegistrationAuthorization()
		if auth.State != serviceauthority.AdmissionReady || auth.Bearer != initial.Ticket {
			t.Fatalf("auth=%+v, want ready with cached ticket", auth)
		}
		auth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
		synctest.Wait()
		if got := requests.Load(); got != 0 {
			t.Fatalf("starting a share with a fresh ticket made %d requests", got)
		}

		time.Sleep(2 * RefreshInterval)
		synctest.Wait()
		if got := discoveries.Load(); got != 0 {
			t.Fatalf("logged-in share triggered %d node discoveries, want 0", got)
		}
		if pollers := service.nodes.pollerCount(); pollers != 0 {
			t.Fatalf("node pollers retained %d entries for logged-in share", pollers)
		}
		if policies := service.nodes.policyCount(); policies != 0 {
			t.Fatalf("node policy cache retained %d entries for logged-in share", policies)
		}
	})
}

func TestAutomaticRegistrationDoesNotWaitForNodeDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config, issued := accountFixture(t)
		config.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret}}
		issue := make(chan struct{})
		var registrations, probes atomic.Int32
		config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case registrationPath:
				registrations.Add(1)
				select {
				case <-issue:
					return accountReply(t, http.StatusOK, issued), nil
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case "/.well-known/windshare":
				probes.Add(1)
				<-req.Context().Done()
				return nil, req.Context().Err()
			default:
				t.Errorf("unexpected request %s", req.URL.Path)
				return nil, ErrNotConfigured
			}
		})
		service := testService(t, config)
		share := service.NewShareAuthorization(t.Context())
		defer share.Close()
		source := share.Source("https://node.example")
		source.ReserveRegistrationAuthorization()
		synctest.Wait()
		close(issue)
		synctest.Wait()
		requireBearer(t, source, issued.Ticket)
		if registrations.Load() != 1 || probes.Load() != 1 {
			t.Fatalf("registration requests = %d, probes = %d", registrations.Load(), probes.Load())
		}
	})
}

func TestRegistrationPromptsAllowLateAnonymousAdmission(t *testing.T) {
	_, key, descriptor := loadNodeDiscoveryFixture(t)
	base, issued := accountFixture(t)
	work := Challenge{Mode: workChallenge, ID: "work", Bits: 4, ExpiresAt: uint64(base.Now().Add(authorityChallengeLifetime).Unix())}
	for _, test := range []struct {
		name   string
		record Record
	}{
		{"proof of work", Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: work}}},
		{"email address", registrationWithEmailPrompt(base, issued)},
		{"email code", registrationWithCode(base, issued)},
		{"restart", Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Stage: awaitApplication}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config := base
				config.Store = &MemoryStore{record: test.record}
				config.ResolveNode = func(string) (Node, bool) { return Node{Key: key}, true }
				release := make(chan struct{})
				var probes atomic.Int32
				config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/.well-known/windshare" {
						t.Errorf("share retried registration: %s", req.URL.Path)
						return nil, ErrNotConfigured
					}
					probes.Add(1)
					if req.URL.Host == "slow.example" {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					select {
					case <-release:
						return accountReply(t, http.StatusOK, descriptor), nil
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				})
				service := testService(t, config)
				share := service.NewShareAuthorization(t.Context())
				defer share.Close()
				slow := share.Source("https://slow.example")
				late := share.Source("https://node.example")
				synctest.Wait()

				// A premature user-action result on both routes cancels CLI publication.
				first := slow.ReserveRegistrationAuthorization()
				waiting := late.ReserveRegistrationAuthorization()
				if first.State != serviceauthority.AdmissionPendingSetup || waiting.State != serviceauthority.AdmissionPendingSetup {
					t.Fatalf("before discovery: slow=%s late=%s", first.State.Name(), waiting.State.Name())
				}
				synctest.Wait()
				if probes.Load() != 2 {
					t.Fatalf("concurrent probes = %d, want 2", probes.Load())
				}
				close(release)
				synctest.Wait()
				select {
				case <-waiting.Changed:
				default:
					t.Fatal("anonymous admission did not wake the waiting share")
				}
				auth := late.ReserveRegistrationAuthorization()
				if auth.State != serviceauthority.AdmissionReady || !auth.Anonymous || auth.Bearer != "" {
					t.Fatalf("late anonymous admission: %s", auth.State.Name())
				}
				auth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
			})
		})
	}
}

func TestNodeDiscoveryStopsOnAttributionCommitAndSuppressesUnchangedBroadcasts(t *testing.T) {
	nowUnix, key, rawDescriptor := loadNodeDiscoveryFixture(t)
	synctest.Test(t, func(t *testing.T) {
		config, _ := accountFixture(t)
		start := time.Now()
		base := time.Unix(nowUnix, 0)
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{}
		config.ResolveNode = func(address string) (Node, bool) {
			if address == "https://node.example" {
				return Node{Key: key}, true
			}
			return Node{}, false
		}
		var discoveries atomic.Int32
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/.well-known/windshare" {
				discoveries.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(rawDescriptor)))}, nil
			}
			return accountReply(t, http.StatusTooManyRequests, fault{
				Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
			}), nil
		})
		service := testService(t, config)
		share := service.NewShareAuthorization(t.Context())
		defer share.Close()
		source := share.Source("https://node.example")
		synctest.Wait()
		if got := discoveries.Load(); got != 0 {
			t.Fatalf("Source eagerly triggered %d discoveries before authorization check", got)
		}

		waiting := source.ReserveRegistrationAuthorization()
		if waiting.State != serviceauthority.AdmissionPendingSetup && waiting.State != serviceauthority.AdmissionTemporaryFailure {
			t.Fatalf("initial auth state = %s, want waiting", waiting.State.Name())
		}
		synctest.Wait()
		if got := discoveries.Load(); got != 1 {
			t.Fatalf("initial discoveries=%d, want 1", got)
		}
		select {
		case <-waiting.Changed:
		default:
			t.Fatal("first anonymous policy discovery did not wake waiting share")
		}

		// A steady-state renewal with unchanged effective policy must not broadcast.
		_, unchanged := service.Snapshot()
		time.Sleep(RefreshInterval)
		synctest.Wait()
		if got := discoveries.Load(); got != 2 {
			t.Fatalf("steady-state discoveries=%d, want 2", got)
		}
		select {
		case <-unchanged:
			t.Fatal("unchanged node policy refresh broadcast service.changed")
		default:
		}

		// Once attribution commits, polling stops even while the share remains open.
		auth := source.ReserveRegistrationAuthorization()
		if auth.State != serviceauthority.AdmissionReady || auth.Bearer != "" {
			t.Fatalf("anonymous auth = %+v, want ready without bearer", auth)
		}
		auth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)

		time.Sleep(3 * RefreshInterval)
		synctest.Wait()
		if got := discoveries.Load(); got != 2 {
			t.Fatalf("node discovery continued after attribution committed: %d requests", got)
		}
		if pollers := service.nodes.pollerCount(); pollers != 0 {
			t.Fatalf("node pollers retained %d entries after attribution committed", pollers)
		}
		if policies := service.nodes.policyCount(); policies != 1 {
			t.Fatalf("node policy cache retained %d entries after attribution committed, want 1", policies)
		}
	})
}

func TestNodeDiscoveryStopsWhenLastPendingShareCloses(t *testing.T) {
	nowUnix, key, rawDescriptor := loadNodeDiscoveryFixture(t)
	synctest.Test(t, func(t *testing.T) {
		config, _ := accountFixture(t)
		start := time.Now()
		base := time.Unix(nowUnix, 0)
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{}
		config.ResolveNode = func(address string) (Node, bool) {
			if address == "https://node.example" {
				return Node{Key: key}, true
			}
			return Node{}, false
		}
		var discoveries atomic.Int32
		allowDiscovery := make(chan struct{})
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/.well-known/windshare" {
				discoveries.Add(1)
				select {
				case <-allowDiscovery:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(rawDescriptor)))}, nil
			}
			return accountReply(t, http.StatusTooManyRequests, fault{
				Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
			}), nil
		})
		service := testService(t, config)
		first := service.NewShareAuthorization(t.Context())
		second := service.NewShareAuthorization(t.Context())
		firstSource := first.Source("https://node.example")
		secondSource := second.Source("https://node.example")
		firstSource.ReserveRegistrationAuthorization()
		firstSource.ReserveRegistrationAuthorization()
		secondSource.ReserveRegistrationAuthorization()
		close(allowDiscovery)
		synctest.Wait()
		if got := discoveries.Load(); got != 1 {
			t.Fatalf("initial discoveries=%d, want 1", got)
		}

		first.Close()
		time.Sleep(RefreshInterval)
		synctest.Wait()
		if got := discoveries.Load(); got != 2 {
			t.Fatalf("discoveries with second pending share active=%d, want 2", got)
		}

		second.Close()
		time.Sleep(3 * RefreshInterval)
		synctest.Wait()
		if got := discoveries.Load(); got != 2 {
			t.Fatalf("node discovery continued after last share closed: %d requests", got)
		}
		if pollers := service.nodes.pollerCount(); pollers != 0 {
			t.Fatalf("node pollers retained %d closed entries", pollers)
		}
		if policies := service.nodes.policyCount(); policies != 1 {
			t.Fatalf("node policy cache retained %d valid entries after share close, want 1", policies)
		}
	})
}

func TestConsecutiveAnonymousSharesReuseValidSignedNodePolicy(t *testing.T) {
	nowUnix, key, rawDescriptor := loadNodeDiscoveryFixture(t)
	synctest.Test(t, func(t *testing.T) {
		config, _ := accountFixture(t)
		start := time.Now()
		base := time.Unix(nowUnix, 0)
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{}
		var activeKey atomic.Value
		activeKey.Store(key)
		config.ResolveNode = func(address string) (Node, bool) {
			if address == "https://node.example" {
				return Node{Key: activeKey.Load().([32]byte)}, true
			}
			return Node{}, false
		}
		var discoveries atomic.Int32
		var failDiscovery atomic.Bool
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/.well-known/windshare" {
				discoveries.Add(1)
				if failDiscovery.Load() {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(rawDescriptor)))}, nil
			}
			return accountReply(t, http.StatusTooManyRequests, fault{
				Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
			}), nil
		})
		service := testService(t, config)

		first := service.NewShareAuthorization(t.Context())
		defer first.Close()
		firstSource := first.Source("https://node.example")
		if got := firstSource.ReserveRegistrationAuthorization(); got.State != serviceauthority.AdmissionPendingSetup && got.State != serviceauthority.AdmissionTemporaryFailure {
			t.Fatalf("first share initial auth = %s, want waiting", got.State.Name())
		}
		synctest.Wait()
		if got := discoveries.Load(); got != 1 {
			t.Fatalf("first share discoveries=%d, want 1", got)
		}
		firstAuth := firstSource.ReserveRegistrationAuthorization()
		if firstAuth.State != serviceauthority.AdmissionReady || firstAuth.Bearer != "" {
			t.Fatalf("first share auth = %+v, want anonymous ready", firstAuth)
		}
		firstAuth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
		if pollers := service.nodes.pollerCount(); pollers != 0 {
			t.Fatalf("active pollers after first commit = %d, want 0", pollers)
		}

		// A subsequent anonymous share within the signed descriptor's validity
		// reuses the cached policy immediately even if discovery now fails.
		failDiscovery.Store(true)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		second := service.NewShareAuthorization(t.Context())
		defer second.Close()
		secondSource := second.Source("https://node.example")
		secondAuth := secondSource.ReserveRegistrationAuthorization()
		if secondAuth.State != serviceauthority.AdmissionReady || secondAuth.Bearer != "" {
			t.Fatalf("second share auth = %+v, want immediate anonymous ready from cache", secondAuth)
		}
		secondAuth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
		if got := discoveries.Load(); got != 1 {
			t.Fatalf("second share triggered discovery: got %d requests, want 1", got)
		}
		if pollers := service.nodes.pollerCount(); pollers != 0 {
			t.Fatalf("active pollers after cached hit = %d, want 0", pollers)
		}

		// Directory key rotation invalidates the cached policy even before expiry.
		rotatedKey := key
		rotatedKey[0] ^= 1
		activeKey.Store(rotatedKey)
		rotated := service.NewShareAuthorization(t.Context())
		rotatedSource := rotated.Source("https://node.example")
		if got := rotatedSource.ReserveRegistrationAuthorization(); got.State == serviceauthority.AdmissionReady {
			t.Fatalf("share after key rotation reused stale-key cached policy: %+v", got)
		}
		synctest.Wait()
		if got := discoveries.Load(); got != 2 {
			t.Fatalf("rotated key share discoveries=%d, want 2", got)
		}
		if policies := service.nodes.policyCount(); policies != 0 {
			t.Fatalf("stale-key policy remained cached: %d", policies)
		}
		rotated.Close()
		if pollers := service.nodes.pollerCount(); pollers != 0 {
			t.Fatalf("active pollers after rotated share closed = %d, want 0", pollers)
		}

		// Re-populate with the original key, then advance past the 300s expiry.
		activeKey.Store(key)
		failDiscovery.Store(false)
		refill := service.NewShareAuthorization(t.Context())
		refillSource := refill.Source("https://node.example")
		refillSource.ReserveRegistrationAuthorization()
		synctest.Wait()
		refillAuth := refillSource.ReserveRegistrationAuthorization()
		if refillAuth.State != serviceauthority.AdmissionReady || refillAuth.Bearer != "" {
			t.Fatalf("refill share auth = %+v, want anonymous ready", refillAuth)
		}
		refillAuth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
		refill.Close()
		if got := discoveries.Load(); got != 3 {
			t.Fatalf("refill share discoveries=%d, want 3", got)
		}

		failDiscovery.Store(true)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		expired := service.NewShareAuthorization(t.Context())
		defer expired.Close()
		expiredSource := expired.Source("https://node.example")
		if got := expiredSource.ReserveRegistrationAuthorization(); got.State == serviceauthority.AdmissionReady {
			t.Fatalf("share after signature expiry reused expired policy: %+v", got)
		}
		synctest.Wait()
		if got := discoveries.Load(); got != 4 {
			t.Fatalf("expired policy share discoveries=%d, want 4", got)
		}
		if policies := service.nodes.policyCount(); policies != 0 {
			t.Fatalf("expired policy remained cached: %d", policies)
		}
	})
}

func TestFailedNodeDiscoveryLeavesNoCachedPolicyOrPoller(t *testing.T) {
	nowUnix, key, _ := loadNodeDiscoveryFixture(t)
	synctest.Test(t, func(t *testing.T) {
		config, _ := accountFixture(t)
		start := time.Now()
		base := time.Unix(nowUnix, 0)
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{}
		config.ResolveNode = func(address string) (Node, bool) {
			if address == "https://node.example" {
				return Node{Key: key}, true
			}
			return Node{}, false
		}
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/.well-known/windshare" {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			return accountReply(t, http.StatusTooManyRequests, fault{
				Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
			}), nil
		})
		service := testService(t, config)
		share := service.NewShareAuthorization(t.Context())
		source := share.Source("https://node.example")
		source.ReserveRegistrationAuthorization()
		synctest.Wait()
		share.Close()
		if pollers := service.nodes.pollerCount(); pollers != 0 {
			t.Fatalf("active pollers after failed share closed = %d, want 0", pollers)
		}
		if policies := service.nodes.policyCount(); policies != 0 {
			t.Fatalf("policy cache after failed share closed = %d, want 0", policies)
		}
	})
}

func TestFileStoreLoadIsLockFree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	store := FileStore{Path: path}
	_, initial := accountFixture(t)
	saved := cachedRecord(initial)
	if _, err := store.Update(t.Context(), func(Record) (Record, error) { return saved, nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + ".lock"); err != nil {
		t.Fatal(err)
	}

	loaded, err := store.Load(t.Context())
	if err != nil || loaded.Ticket != saved.Ticket {
		t.Fatalf("load=%+v err=%v", loaded, err)
	}
	if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
		t.Fatalf("lock-free load created lock file: err=%v", err)
	}

	// Load must not block even while another writer holds the exclusive lock.
	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- statefile.WithLock(t.Context(), path, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	loaded, err = store.Load(t.Context())
	close(release)
	if lockErr := <-done; lockErr != nil {
		t.Fatal(lockErr)
	}
	if err != nil || loaded.Ticket != saved.Ticket {
		t.Fatalf("load under active write lock=%+v err=%v", loaded, err)
	}
}

func signTestNodeDescriptor(t *testing.T, public ed25519.PublicKey, private ed25519.PrivateKey, endpoint string, publicRelay serviceauthority.PublicRelay, now time.Time) []byte {
	t.Helper()
	issuedAt := uint64(now.Unix())
	expiresAt := issuedAt + 300
	digest := sha256.Sum256(append([]byte("windshare/node-identity/v1\x00"), public...))
	desc := serviceauthority.Descriptor{
		Version:       2,
		NodeID:        base64.RawURLEncoding.EncodeToString(digest[:]),
		NodeKey:       base64.RawURLEncoding.EncodeToString(public),
		RelayEndpoint: endpoint,
		Platform:      "native",
		IssuedAt:      issuedAt,
		ExpiresAt:     expiresAt,
		PublicRelay:   publicRelay,
	}
	desc.Services.Relay = true
	payload, err := json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(private, append([]byte(serviceauthority.DescriptorDomain), payload...))
	body, err := json.Marshal(map[string]any{
		"version":    2,
		"descriptor": base64.RawURLEncoding.EncodeToString(payload),
		"signature":  base64.RawURLEncoding.EncodeToString(sig),
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestNodePolicyCacheRetainsVerifiedNonAnonymousPolicyUntilExpiryOrKeyRotation(t *testing.T) {
	public, private, err := ed25519.GenerateKey(strings.NewReader(strings.Repeat("k", 64)))
	if err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	copy(key[:], public)

	synctest.Test(t, func(t *testing.T) {
		config, _ := accountFixture(t)
		start := time.Now()
		base := config.Now()
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{}
		var activeKey atomic.Value
		activeKey.Store(key)
		config.ResolveNode = func(address string) (Node, bool) {
			if address == "https://account-only.example" {
				return Node{Key: activeKey.Load().([32]byte)}, true
			}
			return Node{}, false
		}
		var publicRelay atomic.Uint32
		publicRelay.Store(uint32(serviceauthority.RelayAuthenticated))
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/.well-known/windshare" {
				mode := serviceauthority.PublicRelay(publicRelay.Load())
				body := signTestNodeDescriptor(t, public, private, "wss://account-only.example/v2/ws", mode, config.Now())
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}
			return accountReply(t, http.StatusTooManyRequests, fault{
				Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
			}), nil
		})
		service := testService(t, config)
		share := service.NewShareAuthorization(t.Context())
		defer share.Close()
		source := share.Source("https://account-only.example")
		synctest.Wait()

		waiting := source.ReserveRegistrationAuthorization()
		if waiting.State != serviceauthority.AdmissionPendingSetup && waiting.State != serviceauthority.AdmissionTemporaryFailure {
			t.Fatalf("initial state = %s, want waiting", waiting.State.Name())
		}
		synctest.Wait()

		if got := service.nodes.policy("https://account-only.example", Node{Key: key}); got != nodeAnonymousDisallowed {
			t.Fatalf("cached policy = %v, want nodeAnonymousDisallowed", got)
		}
		// Non-anonymous discovery and steady-state renewals must not spuriously wake waiters.
		select {
		case <-waiting.Changed:
			t.Fatal("non-anonymous discovery spuriously woke waiting share")
		default:
		}
		time.Sleep(RefreshInterval)
		synctest.Wait()
		select {
		case <-waiting.Changed:
			t.Fatal("unchanged non-anonymous renewal spuriously woke waiting share")
		default:
		}

		// Transient states (budget_exhausted, unavailable, disabled) must never be cached as account-only.
		for _, transient := range []serviceauthority.PublicRelay{
			serviceauthority.RelayBudgetExhausted,
			serviceauthority.RelayUnavailable,
			serviceauthority.RelayDisabled,
		} {
			publicRelay.Store(uint32(transient))
			time.Sleep(RefreshInterval)
			synctest.Wait()
			if got := service.nodes.policy("https://account-only.example", Node{Key: key}); got != nodeAnonymousUnknown {
				t.Fatalf("transient state %v cached as policy %v, want nodeAnonymousUnknown", transient, got)
			}
		}

		// Flipping the node to anonymous wakes the waiting share on next refresh.
		publicRelay.Store(uint32(serviceauthority.RelayAnonymous))
		time.Sleep(RefreshInterval)
		synctest.Wait()
		select {
		case <-waiting.Changed:
		default:
			t.Fatal("transition to anonymous did not wake waiting share")
		}
		if got := service.nodes.policy("https://account-only.example", Node{Key: key}); got != nodeAnonymousPermitted {
			t.Fatalf("updated policy = %v, want nodeAnonymousPermitted", got)
		}

		// Directory key rotation evicts the cached entry immediately on read.
		rotated := key
		rotated[0] ^= 1
		if got := service.nodes.policy("https://account-only.example", Node{Key: rotated}); got != nodeAnonymousUnknown {
			t.Fatalf("rotated key policy = %v, want nodeAnonymousUnknown", got)
		}
	})
}

func TestInFlightNodeDiscoveryWarmsPolicyCacheAfterAttributionCommit(t *testing.T) {
	euPub, euPriv, err := ed25519.GenerateKey(strings.NewReader(strings.Repeat("e", 64)))
	if err != nil {
		t.Fatal(err)
	}
	cnPub, cnPriv, err := ed25519.GenerateKey(strings.NewReader(strings.Repeat("c", 64)))
	if err != nil {
		t.Fatal(err)
	}
	var euKey, cnKey [32]byte
	copy(euKey[:], euPub)
	copy(cnKey[:], cnPub)

	synctest.Test(t, func(t *testing.T) {
		const (
			euURL = "https://eu1.example"
			cnURL = "https://cn1.example"
		)
		config, _ := accountFixture(t)
		start := time.Now()
		base := config.Now()
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{}
		config.ResolveNode = func(address string) (Node, bool) {
			switch address {
			case euURL:
				return Node{Key: euKey}, true
			case cnURL:
				return Node{Key: cnKey}, true
			default:
				return Node{}, false
			}
		}
		releaseCN := make(chan struct{})
		var cnDiscoveries atomic.Int32
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/.well-known/windshare" {
				return accountReply(t, http.StatusTooManyRequests, fault{
					Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
				}), nil
			}
			if request.URL.Host == "eu1.example" {
				body := signTestNodeDescriptor(t, euPub, euPriv, "wss://eu1.example/v2/ws", serviceauthority.RelayAnonymous, config.Now())
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}
			cnDiscoveries.Add(1)
			select {
			case <-releaseCN:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			body := signTestNodeDescriptor(t, cnPub, cnPriv, "wss://cn1.example/v2/ws", serviceauthority.RelayAuthenticated, config.Now())
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
		})
		service := testService(t, config)

		first := service.NewShareAuthorization(t.Context())
		defer first.Close()
		euFirst := first.Source(euURL)
		cnFirst := first.Source(cnURL)
		euFirst.ReserveRegistrationAuthorization()
		cnFirst.ReserveRegistrationAuthorization()
		synctest.Wait()

		// Fast eu1 commits anonymous attribution while slow cn1 discovery is still in flight.
		euAuth := euFirst.ReserveRegistrationAuthorization()
		if euAuth.State != serviceauthority.AdmissionReady || !euAuth.Anonymous {
			t.Fatalf("eu1 first auth = %+v, want ready anonymous", euAuth)
		}
		euAuth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
		if pollers := service.nodes.pollerCount(); pollers != 0 {
			t.Fatalf("active pollers after attribution commit = %d, want 0", pollers)
		}

		// Once the in-flight cn1 probe completes, it warms the cache without continuing to poll.
		close(releaseCN)
		synctest.Wait()
		if got := service.nodes.policy(cnURL, Node{Key: cnKey}); got != nodeAnonymousDisallowed {
			t.Fatalf("cn1 cached policy = %v, want nodeAnonymousDisallowed", got)
		}
		time.Sleep(3 * RefreshInterval)
		synctest.Wait()
		if got := cnDiscoveries.Load(); got != 1 {
			t.Fatalf("cn1 discoveries after commit = %d, want 1", got)
		}

		// Subsequent anonymous shares skip cn1 from the warmed cache even when cn1
		// queries concurrently while eu1's dial is still in flight.
		second := service.NewShareAuthorization(t.Context())
		defer second.Close()
		euSecond := second.Source(euURL)
		cnSecond := second.Source(cnURL)
		euSecondAuth := euSecond.ReserveRegistrationAuthorization()
		if euSecondAuth.State != serviceauthority.AdmissionReady || !euSecondAuth.Anonymous {
			t.Fatalf("eu1 second auth = %+v, want ready anonymous from cache", euSecondAuth)
		}
		if pending := cnSecond.ReserveRegistrationAuthorization(); pending.State != serviceauthority.AdmissionPendingAttribution {
			t.Fatalf("cn1 concurrent auth = %+v, want pending_attribution", pending)
		}
		synctest.Wait()
		if got := cnDiscoveries.Load(); got != 1 {
			t.Fatalf("cn1 discoveries during concurrent second share = %d, want 1", got)
		}
		euSecondAuth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
		if cnSecond.EligibleForShare() {
			t.Fatal("second anonymous share kept warmed account-only cn1 eligible")
		}
		if got := cnSecond.ReserveRegistrationAuthorization(); got.State != serviceauthority.AdmissionAnonymousDisallowed {
			t.Fatalf("cn1 second auth = %+v, want anonymous_disallowed", got)
		}
		// Post-publication recovery bypasses the cached negative policy so live relays stay authoritative.
		if got := cnSecond.ReserveRecoveryAuthorization(); got.State != serviceauthority.AdmissionReady || !got.Anonymous {
			t.Fatalf("cn1 recovery auth = %+v, want ready anonymous", got)
		}
		// Invalidating a stale positive anonymous entry evicts eu1 while keeping cn1's account-only cache intact.
		euSecond.InvalidateAnonymous()
		cnSecond.InvalidateAnonymous()
		if got := service.nodes.policy(euURL, Node{Key: euKey}); got != nodeAnonymousUnknown {
			t.Fatalf("eu1 policy after InvalidateAnonymous = %v, want unknown", got)
		}
		if got := service.nodes.policy(cnURL, Node{Key: cnKey}); got != nodeAnonymousDisallowed {
			t.Fatalf("cn1 policy after InvalidateAnonymous = %v, want nodeAnonymousDisallowed", got)
		}
	})
}

func TestNodePolicyCacheDeduplicatesOverlappingInFlightDiscovery(t *testing.T) {
	cnPub, cnPriv, err := ed25519.GenerateKey(strings.NewReader(strings.Repeat("d", 64)))
	if err != nil {
		t.Fatal(err)
	}
	var cnKey [32]byte
	copy(cnKey[:], cnPub)

	synctest.Test(t, func(t *testing.T) {
		const cnURL = "https://cn1.example"
		config, _ := accountFixture(t)
		start := time.Now()
		base := config.Now()
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{}
		config.ResolveNode = func(address string) (Node, bool) {
			if address == cnURL {
				return Node{Key: cnKey}, true
			}
			return Node{}, false
		}
		releaseCN := make(chan struct{})
		var cnDiscoveries atomic.Int32
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/.well-known/windshare" {
				return accountReply(t, http.StatusTooManyRequests, fault{
					Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
				}), nil
			}
			cnDiscoveries.Add(1)
			select {
			case <-releaseCN:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			body := signTestNodeDescriptor(t, cnPub, cnPriv, "wss://cn1.example/v2/ws", serviceauthority.RelayAuthenticated, config.Now())
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
		})
		service := testService(t, config)

		first := service.NewShareAuthorization(t.Context())
		first.Source(cnURL).ReserveRegistrationAuthorization()
		synctest.Wait()
		// Close first share while its discovery is still in flight, then start a second share immediately.
		first.Close()
		second := service.NewShareAuthorization(t.Context())
		defer second.Close()
		second.Source(cnURL).ReserveRegistrationAuthorization()
		synctest.Wait()
		if got := cnDiscoveries.Load(); got != 1 {
			t.Fatalf("overlapping discoveries = %d, want 1", got)
		}
		close(releaseCN)
		synctest.Wait()
		if got := cnDiscoveries.Load(); got != 1 {
			t.Fatalf("discoveries after singleflight completion = %d, want 1", got)
		}
		if got := service.nodes.policy(cnURL, Node{Key: cnKey}); got != nodeAnonymousDisallowed {
			t.Fatalf("cn1 cached policy = %v, want nodeAnonymousDisallowed", got)
		}
	})
}

func TestInvalidateAnonymousPreventsStaleInFlightAnonymousWriteBack(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(strings.NewReader(strings.Repeat("e", 64)))
	if err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	copy(key[:], pub)

	synctest.Test(t, func(t *testing.T) {
		const relayURL = "https://flip.example"
		config, _ := accountFixture(t)
		start := time.Now()
		base := config.Now()
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{}
		config.ResolveNode = func(address string) (Node, bool) {
			if address == relayURL {
				return Node{Key: key}, true
			}
			return Node{}, false
		}
		releaseFirst := make(chan struct{})
		var calls atomic.Int32
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/.well-known/windshare" {
				return accountReply(t, http.StatusTooManyRequests, fault{
					Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
				}), nil
			}
			call := calls.Add(1)
			if call == 1 {
				select {
				case <-releaseFirst:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
				// Stale pre-flip descriptor still claims anonymous admission.
				body := signTestNodeDescriptor(t, pub, priv, "wss://flip.example/v2/ws", serviceauthority.RelayAnonymous, config.Now())
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}
			// Fresh discovery after invalidation sees the flipped account-only descriptor.
			body := signTestNodeDescriptor(t, pub, priv, "wss://flip.example/v2/ws", serviceauthority.RelayAuthenticated, config.Now())
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
		})
		service := testService(t, config)

		first := service.NewShareAuthorization(t.Context())
		firstSource := first.Source(relayURL)
		firstSource.ReserveRegistrationAuthorization()
		synctest.Wait()

		// A live startup AccessDenied invalidates anonymous policy while discovery #1 is still in flight.
		firstSource.InvalidateAnonymous()
		first.Close()

		// Completing the stale in-flight discovery must not resurrect RelayAnonymous.
		close(releaseFirst)
		synctest.Wait()
		if got := service.nodes.policy(relayURL, Node{Key: key}); got != nodeAnonymousUnknown {
			t.Fatalf("policy after stale in-flight write-back = %v, want nodeAnonymousUnknown", got)
		}

		// A subsequent share rediscovers and caches the post-flip account-only policy.
		second := service.NewShareAuthorization(t.Context())
		defer second.Close()
		second.Source(relayURL).ReserveRegistrationAuthorization()
		synctest.Wait()
		if got := service.nodes.policy(relayURL, Node{Key: key}); got != nodeAnonymousDisallowed {
			t.Fatalf("policy after fresh rediscovery = %v, want nodeAnonymousDisallowed", got)
		}
	})
}

func TestCachedAccountOnlyPolicySkipsImmediateProbeButRefreshesWhenWaiting(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(strings.NewReader(strings.Repeat("f", 64)))
	if err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	copy(key[:], pub)

	synctest.Test(t, func(t *testing.T) {
		const relayURL = "https://cn-flip.example"
		config, _ := accountFixture(t)
		start := time.Now()
		base := config.Now()
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		config.Store = &MemoryStore{}
		config.ResolveNode = func(address string) (Node, bool) {
			if address == relayURL {
				return Node{Key: key}, true
			}
			return Node{}, false
		}
		var calls atomic.Int32
		config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/.well-known/windshare" {
				return accountReply(t, http.StatusTooManyRequests, fault{
					Kind: "rate_limited", RetryAfter: maxRateLimitSeconds,
				}), nil
			}
			calls.Add(1)
			body := signTestNodeDescriptor(t, pub, priv, "wss://cn-flip.example/v2/ws", serviceauthority.RelayAnonymous, config.Now())
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
		})
		service := testService(t, config)
		// Seed a cached account-only policy valid for longer than RefreshInterval.
		service.nodes.put(relayURL, &nodeState{
			key:         key,
			expires:     config.Now().Add(5 * RefreshInterval),
			publicRelay: serviceauthority.RelayAuthenticated,
			available:   true,
		})

		share := service.NewShareAuthorization(t.Context())
		defer share.Close()
		source := share.Source(relayURL)
		waiting := source.ReserveRegistrationAuthorization()
		if waiting.State != serviceauthority.AdmissionPendingSetup && waiting.State != serviceauthority.AdmissionTemporaryFailure {
			t.Fatalf("initial waiting state = %s, want waiting", waiting.State.Name())
		}
		synctest.Wait()
		if got := calls.Load(); got != 0 {
			t.Fatalf("immediate probes with valid cached account-only policy = %d, want 0", got)
		}

		// After RefreshInterval, a long-waiting share re-probes and observes the flip.
		time.Sleep(RefreshInterval)
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("probes after RefreshInterval = %d, want 1", got)
		}
		select {
		case <-waiting.Changed:
		default:
			t.Fatal("policy flip after RefreshInterval did not wake waiting share")
		}
		if got := source.ReserveRegistrationAuthorization(); got.State != serviceauthority.AdmissionReady || !got.Anonymous {
			t.Fatalf("post-flip auth = %+v, want ready anonymous", got)
		}
	})
}
