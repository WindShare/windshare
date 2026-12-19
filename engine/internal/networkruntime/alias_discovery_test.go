package networkruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine/networkdirectory"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func aliasRevisions(t *testing.T, now time.Time) (networkdirectory.Config, [][]byte) {
	t.Helper()
	root := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	online := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
	key := base64.RawURLEncoding.EncodeToString(online.Public().(ed25519.PublicKey))
	config := networkdirectory.Config{
		Network: "test", Roots: []nodedirectory.Root{{ID: "root", Key: root.Public().(ed25519.PublicKey)}},
		Mirrors: []string{"https://one.example", "https://two.example"},
		Order:   func(int) []int { return []int{0, 1} },
	}
	cert, err := nodedirectory.Certify(nodedirectory.Certificate{
		Format: 1, Network: config.Network, Generation: 1, Key: key,
		NotBefore: now.Add(-time.Hour), ExpiresAt: now.Add(24 * time.Hour),
	}, "root", root)
	if err != nil {
		t.Fatal(err)
	}
	var nodes []nodedirectory.Node
	for _, alias := range []string{"a", "b"} {
		nodes = append(nodes, nodedirectory.Node{
			Alias: alias, NodeKey: key, Relay: "https://" + alias + ".example", Roles: []string{"relay"},
			Zone: "global", Region: "jp", Provider: "provider", Operator: "operator", CapacityMbps: 50, Status: nodedirectory.Active,
		})
	}
	var revisions [][]byte
	for count := 0; count <= len(nodes); count++ {
		data, err := nodedirectory.Sign(nodedirectory.Payload{
			Format: 1, Network: config.Network, Generation: 1, Serial: uint64(count + 1),
			IssuedAt: now, ExpiresAt: now.Add(time.Hour), Nodes: nodes[:count],
		}, cert, online, config.Roots)
		if err != nil {
			t.Fatal(err)
		}
		revisions = append(revisions, data)
	}
	return config, revisions
}

func TestJoinDiscoversAliasesWhileFirstRelayStalls(t *testing.T) {
	const slow = 1200 * time.Millisecond
	const fast = 100 * time.Millisecond
	for _, tc := range []struct {
		name         string
		cached       int
		seedBackoff  bool
		firstLatency time.Duration
		wantReads    []time.Duration
		wantB        time.Duration
	}{
		{"deadline during read", 0, true, slow, []time.Duration{0, slow}, slow + fast},
		{"new revision before deadline", 0, true, fast, []time.Duration{0, fast}, fast + fast},
		{"known route during backoff", 1, true, 0, []time.Duration{time.Second, time.Second}, time.Second + fast},
		{"first search incomplete", 1, false, 0, []time.Duration{0, 0, time.Second, time.Second}, time.Second + fast},
		{"fully cached", 2, false, 0, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				config, revisions := aliasRevisions(t, start)
				var reads []time.Duration
				joining := false
				config.Fetch = func(req *http.Request) ([]byte, error) {
					if joining {
						reads = append(reads, time.Since(start))
					}
					if req.URL.Host == "one.example" {
						if !joining {
							return revisions[tc.cached], nil
						}
						time.Sleep(tc.firstLatency)
						return revisions[1], nil
					}
					if !joining || !tc.seedBackoff && time.Since(start) < time.Second {
						return nil, errors.New("mirror offline")
					}
					time.Sleep(fast)
					return revisions[2], nil
				}
				directory, err := networkdirectory.New(config)
				if err != nil {
					t.Fatal(err)
				}
				defer directory.Close()
				synctest.Wait()
				if tc.seedBackoff {
					if err := directory.RefreshAliases(t.Context(), []string{"b"}, nil); err != nil {
						t.Fatal(err)
					}
					if retry := directory.LookupAliases([]string{"b"}).RetryAfter; retry != time.Second {
						t.Fatalf("initial backoff = %v", retry)
					}
				}
				joining = true
				r := &Runtime{directory: directory}
				capability := link.Link{
					ShareID:     base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, v2.ShareIDBytes)),
					NodeAliases: []string{"a", "b"},
				}
				known, discovery, err := r.Resolve(capability)
				if err != nil {
					t.Fatal(err)
				}
				capability.Relays = known
				recovery, err := relayset.NewReceiverRecovery(relayset.ReceiverRecoveryOptions{})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var a, b []time.Duration
				done := make(chan error, 1)
				go func() {
					_, err := recovery.Join(ctx, relayset.ReceiverConfig{
						Receiver: liveshare.ReceiverConfig{Capability: capability}, Discovery: discovery,
						Dial: func(ctx context.Context, cfg relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
							switch cfg.RelayBaseURL {
							case "https://a.example":
								a = append(a, time.Since(start))
							case "https://b.example":
								b = append(b, time.Since(start))
							default:
								t.Errorf("unexpected dial %s", cfg.RelayBaseURL)
							}
							<-ctx.Done()
							return nil, ctx.Err()
						},
					})
					done <- err
				}()
				// Both dials stay pending so neither can advance the recovery wave.
				time.Sleep(tc.wantB)
				synctest.Wait()
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				synctest.Wait()
				if !slices.Equal(a, []time.Duration{tc.firstLatency}) || !slices.Equal(b, []time.Duration{tc.wantB}) || !slices.Equal(reads, tc.wantReads) {
					t.Fatalf("A=%v B=%v reads=%v, want A=%v B=%v reads=%v", a, b, reads, tc.firstLatency, tc.wantB, tc.wantReads)
				}
			})
		})
	}
}

func TestJoinResumesAliasSearchOnNewestNetwork(t *testing.T) {
	for _, oldResolves := range []bool{false, true} {
		name := "stale miss"
		if oldResolves {
			name = "late hit"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config, revisions := aliasRevisions(t, time.Now())
				config.Mirrors = config.Mirrors[:1]
				config.Order = func(int) []int { return []int{0} }
				release := make(chan struct{})
				reads := 0
				config.Fetch = func(req *http.Request) ([]byte, error) {
					reads++
					switch reads {
					case 1:
						return revisions[1], nil // independent startup
					case 2:
						select {
						case <-release:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
						if !oldResolves {
							return revisions[1], nil
						}
					}
					return revisions[2], nil
				}
				dir, err := networkdirectory.New(config)
				if err != nil {
					t.Fatal(err)
				}
				defer dir.Close()
				synctest.Wait()
				r := &Runtime{directory: dir}
				const clients = 2
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				results := make(chan error, clients)
				dials := make(chan string, clients*2)
				for range clients {
					capability := link.Link{ShareID: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, v2.ShareIDBytes)), NodeAliases: []string{"a", "b"}}
					known, discovery, err := r.Resolve(capability)
					if err != nil {
						t.Fatal(err)
					}
					capability.Relays = known
					recovery, err := relayset.NewReceiverRecovery(relayset.ReceiverRecoveryOptions{})
					if err != nil {
						t.Fatal(err)
					}
					go func() {
						_, err := recovery.Join(ctx, relayset.ReceiverConfig{
							Receiver: liveshare.ReceiverConfig{Capability: capability}, Discovery: discovery,
							Dial: func(ctx context.Context, c relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
								dials <- c.RelayBaseURL
								<-ctx.Done()
								return nil, ctx.Err()
							},
						})
						results <- err
					}()
				}
				synctest.Wait()
				if reads != 2 || len(dials) != clients {
					t.Fatalf("initial reads=%d dials=%d", reads, len(dials))
				}
				for range clients {
					if got := <-dials; got != "https://a.example" {
						t.Fatal(got)
					}
				}
				dir.NetworkChanged()
				dir.NetworkChanged()
				synctest.Wait()
				if reads != 2 {
					t.Fatalf("competing passes on network change: %d", reads)
				}
				close(release)
				synctest.Wait()
				wantReads := 3
				if oldResolves {
					wantReads = 2
				}
				if reads != wantReads || len(dials) != clients {
					t.Fatalf("reads=%d B dials=%d", reads, len(dials))
				}
				for range clients {
					if got := <-dials; got != "https://b.example" {
						t.Fatal(got)
					}
				}
				dir.NetworkChanged()
				synctest.Wait()
				cancel()
				for range clients {
					if err := <-results; !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				}
				if reads != wantReads {
					t.Fatalf("resolved link started another read: %d", reads)
				}
			})
		})
	}
}

func TestAliasCooldownPreservesLookupCause(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mirrorErr error
		want      error
	}{
		{"directory offline", errors.New("mirror offline"), ErrUnavailable},
		{"alias missing", nil, ErrAliasUnresolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config, revisions := aliasRevisions(t, time.Now())
				reads := 0
				config.Fetch = func(*http.Request) ([]byte, error) {
					reads++
					if tc.mirrorErr != nil {
						return nil, tc.mirrorErr
					}
					return revisions[0], nil
				}
				dir, err := networkdirectory.New(config)
				if err != nil {
					t.Fatal(err)
				}
				defer dir.Close()
				synctest.Wait()
				r := &Runtime{directory: dir}
				capability := link.Link{
					ShareID:     base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, v2.ShareIDBytes)),
					NodeAliases: []string{"b"},
				}
				// An unavailable directory cools down at startup. A healthy
				// one records a miss only after a targeted search.
				if err := dir.RefreshAliases(t.Context(), capability.NodeAliases, nil); !errors.Is(err, tc.mirrorErr) {
					t.Fatalf("seeding cooldown: %v", err)
				}
				before := reads
				_, discover, err := r.Resolve(capability)
				if err != nil {
					t.Fatal(err)
				}
				recovery, err := relayset.NewReceiverRecovery(relayset.ReceiverRecoveryOptions{})
				if err != nil {
					t.Fatal(err)
				}
				_, err = recovery.Join(t.Context(), relayset.ReceiverConfig{
					Receiver: liveshare.ReceiverConfig{Capability: capability}, Discovery: discover,
				})
				if !errors.Is(err, relayset.ErrReceiverUnavailable) || !errors.Is(err, tc.want) || reads != before {
					t.Fatalf("join during cooldown: err=%v extra reads=%d", err, reads-before)
				}
			})
		})
	}
}

func TestDiscoveryRechecksAliasCooldownAfterSharedPass(t *testing.T) {
	for _, tc := range []struct {
		name      string
		replacing bool
		expire    bool
	}{
		{name: "new revision during join"},
		{name: "new revision during replacement", replacing: true},
		{name: "incomplete search cooldown elapsed", expire: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config, revisions := aliasRevisions(t, time.Now())
				published := false
				var reads []string
				config.Fetch = func(req *http.Request) ([]byte, error) {
					host := req.URL.Host
					if !published {
						if tc.expire && host == "two.example" {
							return nil, errors.New("mirror offline")
						}
						return revisions[0], nil
					}
					reads = append(reads, host)
					if host == "one.example" {
						return revisions[1], nil
					}
					return revisions[2], nil
				}
				dir, err := networkdirectory.New(config)
				if err != nil {
					t.Fatal(err)
				}
				defer dir.Close()
				synctest.Wait()
				r := &Runtime{directory: dir}
				capability := link.Link{
					ShareID:     base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, v2.ShareIDBytes)),
					NodeAliases: []string{"b"},
				}
				_, discover, err := r.Resolve(capability)
				if err != nil {
					t.Fatal(err)
				}
				recovery, err := relayset.NewReceiverRecovery(relayset.ReceiverRecoveryOptions{})
				if err != nil {
					t.Fatal(err)
				}
				open := recovery.Join
				if tc.replacing {
					open = recovery.Replace
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				resume := make(chan struct{})
				done := make(chan error, 1)
				var dials []string
				go func() {
					first := true
					_, err := open(ctx, relayset.ReceiverConfig{
						Receiver: liveshare.ReceiverConfig{Capability: capability},
						Discovery: func() ([]string, *relayset.PendingDiscovery) {
							// Pause the receiver after its miss, before it can observe
							// either the retry deadline or the next change subscription.
							if !first {
								select {
								case <-resume:
								case <-ctx.Done():
								}
							}
							first = false
							return discover()
						},
						Dial: func(ctx context.Context, c relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
							dials = append(dials, c.RelayBaseURL)
							<-ctx.Done()
							return nil, ctx.Err()
						},
					})
					done <- err
				}()
				synctest.Wait()
				cooldown := dir.LookupAliases(capability.NodeAliases).RetryAfter
				if cooldown <= 0 {
					t.Fatal("first search did not record a cooldown")
				}
				published = true
				if tc.expire {
					time.Sleep(cooldown)
				} else {
					if err := dir.RefreshAliases(ctx, []string{"a"}, nil); err != nil {
						t.Fatal(err)
					}
					// RefreshAliases returns once commit resolves A, before the
					// background pass clears directory.refreshing via finishIfIdle.
					synctest.Wait()
				}
				// A's search stops at the first mirror. Only another pass for B
				// can reach the second one, with no further event to wake it.
				reads = nil
				close(resume)
				synctest.Wait()
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				if !slices.Equal(reads, []string{"one.example", "two.example"}) || !slices.Equal(dials, []string{"https://b.example"}) {
					t.Fatalf("after cooldown invalidation: mirrors=%v dials=%v", reads, dials)
				}
			})
		})
	}
}
