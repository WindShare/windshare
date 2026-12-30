package relayset

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/nodedirectory"
)

func TestPlannedSenderRetriesIndependentlyAcrossSources(t *testing.T) {
	const (
		peer     = "https://peer.example"
		official = "https://official0.example"
		soon     = 30 * time.Second
	)
	for _, tc := range []struct {
		name                                 string
		officials                            int
		directoryDelay, peerDelay, extension time.Duration
		wantURL                              string
		wantDelay                            time.Duration
	}{
		{"community first", 1, time.Hour, soon, 0, peer, soon},
		{"full directory wave", relayplan.MaximumNetworkCandidates, time.Hour, soon, 0, peer, soon},
		{"official first", 1, soon, time.Hour, 0, official, soon},
		{"community only locally cooled", 1, time.Hour, 0, 0, peer, 0},
		{"another share extends community deadline", 1, time.Minute, soon, time.Hour, official, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				input := relayplan.Input{Now: start, Community: []relayplan.Candidate{{URL: peer, Source: relayplan.Community, Verified: true}}}
				observe := func(url string, delay time.Duration) string {
					ep, err := networkendpoint.NormalizeRelay(url)
					if err != nil {
						t.Fatal(err)
					}
					fact := relayplan.Observation{Identity: ep.IdentityURL, At: start, CooldownUntil: start.Add(2 * time.Minute)}
					if delay > 0 {
						fact.ServerRetryAt = start.Add(delay)
					}
					input.Observations = append(input.Observations, fact)
					return ep.IdentityURL
				}
				peerID := observe(peer, tc.peerDelay)
				for i := range tc.officials {
					url := fmt.Sprintf("https://official%d.example", i)
					input.Directory.Nodes = append(input.Directory.Nodes, nodedirectory.Node{Relay: url, Roles: []string{"relay"}, Status: nodedirectory.Active})
					observe(url, tc.directoryDelay)
				}
				plan, err := relayplan.Build(input)
				if err != nil {
					t.Fatal(err)
				}
				admissions := NewNetworkAdmissions(plan, nil, func(identity string) time.Time {
					// A sibling share extends the deadline while this registration sleeps.
					if identity == peerID && tc.extension > 0 && time.Now().After(start) {
						return start.Add(tc.extension)
					}
					return time.Time{}
				})
				set := startPlannedAdmissionSender(t, t.Context(), plan, admissions, func(_ context.Context, url string) (SenderConnection, error) {
					if elapsed := time.Since(start); elapsed < tc.wantDelay || url != tc.wantURL {
						t.Errorf("unexpected dial of %s at %v", url, elapsed)
					}
					return blockingTestConnection(), nil
				}, nil)
				if err := set.WaitReady(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got, delay := set.ReadyRelayURL(), time.Since(start); got != tc.wantURL || delay != tc.wantDelay {
					t.Fatalf("first ready %s at %v, want %s at %v", got, delay, tc.wantURL, tc.wantDelay)
				}
			})
		})
	}
}
