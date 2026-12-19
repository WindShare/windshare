package peerset

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/turnsession"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/turnissuer"
)

// Counting receiver requests alone misses a second issuer piggybacking on a
// legitimate recheck. Keep the resolver, sender and both wire codecs real.
type issuerScenario struct {
	origin                                 time.Time
	recoverA, recoverB, parallelB, healthy bool
	mu                                     sync.Mutex
	a, b                                   []int
	healthyCalls                           int
}

func (s *issuerScenario) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sec := int(time.Since(s.origin) / time.Second)
	code, body := http.StatusOK, `{"urls":["turn:local"],"username":"fixture","password":"fixture","ttl_seconds":1800}`
	switch req.URL.Host {
	case "a.example":
		s.a = append(s.a, sec)
		if !s.recoverA || len(s.a) == 1 {
			code, body = http.StatusTooManyRequests, `{"retry_after_ms":60000}`
		} else if len(s.a) == 2 {
			code, body = http.StatusServiceUnavailable, ""
		}
	case "b.example", "rtc.live.cloudflare.com":
		s.b = append(s.b, sec)
		if !s.recoverB || len(s.b) <= 4 {
			code, body = http.StatusServiceUnavailable, ""
		}
	case "healthy.example":
		s.healthyCalls++
	default:
		return nil, http.ErrNotSupported
	}
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func (s *issuerScenario) sender(t *testing.T) *turnsession.Sender {
	var profiles []relayprofile.Candidate
	var selected []relayprofile.Registration
	managed := func(host string) {
		profile := relayprofile.Candidate{PublicURL: "https://" + host, AccessKey: "fixture", ManagedTurn: true}
		profiles = append(profiles, profile)
		selected = append(selected, profile.Registration())
	}
	managed("a.example")
	var manual []relayconfig.TURNService
	if s.parallelB {
		manual = []relayconfig.TURNService{{ID: "b", Kind: relayconfig.TURNCloudflare, Role: relayconfig.RoleParallel, KeyID: "fixture", APIToken: "fixture"}}
	} else {
		managed("b.example")
	}
	if s.healthy {
		managed("healthy.example")
	}
	sources, err := turnissuer.SelectSources(manual, selected, profiles)
	if err != nil {
		t.Fatal(err)
	}
	resolver := sources.Open(t.Context(), turnissuer.Options{HTTP: &http.Client{Transport: s}})
	t.Cleanup(resolver.Close)
	sender := turnsession.NewSender(turngrant.Trace{}, resolver, time.Now)
	t.Cleanup(sender.Close)
	return sender
}

func (f *turnFixture) stalledTransfer(sender *turnsession.Sender, seconds int) []int {
	var started []int
	for sec := 0; sec <= seconds; sec++ {
		if sec > 0 {
			time.Sleep(time.Second)
		}
		elapsed := time.Since(f.origin)
		f.step(elapsed, turnPressure(0))
		if len(f.runtime.requests) == 0 {
			continue
		}
		request := receive(f.t, f.runtime.requests)
		body, err := p.EncodeTURNDemand(request)
		if err != nil {
			f.t.Fatal(err)
		}
		if err := sender.Handle(f.t.Context(), body, f.runtime.handler); err != nil {
			f.t.Fatal(err)
		}
		synctest.Wait()
		f.step(elapsed, turnPressure(0))
		for len(f.attempts) > 0 {
			started = append(started, sec)
			f.admit(<-f.attempts)
		}
	}
	return started
}

func TestFullDemandIsolatesIssuerFailures(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		scenario             *issuerScenario
		wantA, wantB, starts []int
	}{
		{"repeated quota refusal", &issuerScenario{}, []int{3, 63, 123, 183}, []int{3, 5, 15, 45}, nil},
		{"transient failure after quota", &issuerScenario{recoverA: true}, []int{3, 63, 65}, []int{3, 5, 15, 45}, []int{65}},
		{"mixed roles", &issuerScenario{recoverA: true, parallelB: true}, []int{3, 63, 65}, []int{0, 2, 12, 42}, []int{65}},
		{"retained healthy lane", &issuerScenario{recoverA: true, healthy: true}, []int{3, 63, 65}, []int{3, 5, 15, 45}, []int{3, 65}},
		{"independent late probe", &issuerScenario{recoverB: true}, []int{3, 63, 123, 183, 243, 303, 363}, []int{3, 5, 15, 45, 345}, []int{345}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newTURNFixture(t)
				s := tc.scenario
				s.origin = f.origin
				duration := 190
				if s.recoverB {
					duration = 370
				}
				started := f.stalledTransfer(s.sender(t), duration)
				if !slices.Equal(s.a, tc.wantA) || !slices.Equal(s.b, tc.wantB) {
					t.Errorf("issuer calls (seconds): A=%v B=%v, want A=%v B=%v", s.a, s.b, tc.wantA, tc.wantB)
				}
				if !slices.Equal(started, tc.starts) || s.healthyCalls > 1 {
					t.Errorf("starts %v, want %v, healthy issuer calls %d", started, tc.starts, s.healthyCalls)
				}
			})
		})
	}
}
