package turnissuer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
	"github.com/windshare/windshare/engine/relayconfig"
)

type rateLimit struct{ until time.Time }

func (rateLimit) Error() string { return "TURN issuer rate limited" }

// The managed endpoint gives millisecond precision at a UTC window boundary.
// Other HTTP issuers can supply a delta or date in Retry-After.
func retryDeadline(now time.Time, header string, body []byte) time.Time {
	const maxWait = p.MaxTURNRecheckMS * time.Millisecond
	var refusal struct {
		RetryMS uint64 `json:"retry_after_ms"`
	}
	if json.Unmarshal(body, &refusal) == nil && refusal.RetryMS > 0 {
		return now.Add(time.Duration(min(refusal.RetryMS, p.MaxTURNRecheckMS)) * time.Millisecond)
	}
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil && seconds > 0 {
		return now.Add(time.Duration(min(seconds, p.MaxTURNRecheckMS/1000)) * time.Second)
	}
	if date, err := http.ParseTime(header); err == nil && date.After(now) {
		return now.Add(min(date.Sub(now), maxWait))
	}
	return time.Time{}
}

type cooldown struct {
	until    time.Time
	checking chan struct{}
}

// On reopening, only the first session tests the shared quota. Waiters learn
// the admission decision, never the credential of the session that got through.
func (r *Resolver) issueWhenAvailable(ctx context.Context, target source, trace turngrant.Trace) (turngrant.Credential, error) {
	id := target.ID
	for {
		r.mu.Lock()
		window := r.cooldowns[id]
		if window != nil {
			if r.options.Now().Before(window.until) {
				until := window.until
				r.mu.Unlock()
				return turngrant.Credential{}, rateLimit{until}
			}
			if done := window.checking; done != nil {
				r.mu.Unlock()
				select {
				case <-ctx.Done():
					return turngrant.Credential{}, ctx.Err()
				case <-done:
					continue
				}
			}
			window.checking = make(chan struct{})
		}
		r.mu.Unlock()
		credential, err := r.issue(ctx, target, trace)
		r.mu.Lock()
		if window != nil {
			close(window.checking)
			if r.cooldowns[id] == window {
				delete(r.cooldowns, id)
			}
		}
		if limit, ok := errors.AsType[rateLimit](err); ok {
			if existing := r.cooldowns[id]; existing == nil || existing.until.Before(limit.until) {
				r.cooldowns[id] = &cooldown{until: limit.until}
			}
		}
		r.mu.Unlock()
		return credential, err
	}
}

type availability struct {
	sources    []source
	unknown    map[string]bool
	configured bool
	recheck    turngrant.Recheck
}

// Only a full request can substitute a different service. Do not duplicate a
// sibling attempt, start speculative probes or consume unrelated capacity.
func (v availability) replacements(request turngrant.IssueRequest, issued []outcome) []source {
	if len(request.ServiceIDs) != 0 || v.recheck == (turngrant.Recheck{}) {
		return nil
	}
	places := 0
	for _, item := range issued {
		if item.unfilled() {
			places++
		}
	}
	if places == 0 {
		return nil
	}
	candidates := activeServices(v.sources, v.unknown, request)
	candidates = slices.DeleteFunc(candidates, func(s source) bool {
		return v.unknown[s.ID] || slices.ContainsFunc(issued, func(i outcome) bool { return i.target.ID == s.ID })
	})
	return candidates[:min(places, len(candidates))]
}

func (v *availability) deferIssuer(request turngrant.IssueRequest, s source, until time.Time, slowProbe bool) {
	if len(request.ServiceIDs) != 0 && !slices.Contains(request.ServiceIDs, s.ID) {
		return
	}
	fallback := s.EffectiveRole() == relayconfig.RoleFallback
	if fallback && request.Mode != p.TURNAll {
		return
	}
	deadline := &v.recheck.Parallel
	if fallback || slowProbe {
		deadline = &v.recheck.Fallback
	}
	if deadline.IsZero() || until.Before(*deadline) {
		*deadline = until
	}
}

func (r *Resolver) availability(request turngrant.IssueRequest, now time.Time) availability {
	r.mu.Lock()
	defer r.mu.Unlock()
	view := availability{unknown: make(map[string]bool)}
	var pending []source
	for _, s := range r.sources {
		enabled, known := r.known[s.ID]
		if s.origin != "" && known && !enabled {
			continue
		}
		view.configured = true
		// Both gates constrain a new issuance. Neither can withdraw a usable
		// credential or make a different service eligible for an early retry.
		if !request.CanReuse(s.ID) {
			until, slow := request.Retries.Deferred(s.ID, request.Mode, now)
			if window := r.cooldowns[s.ID]; window != nil && now.Before(window.until) && until.Before(window.until) {
				until = window.until
			}
			if !until.IsZero() {
				view.deferIssuer(request, s, until, slow)
				continue
			}
		}
		if s.origin != "" && !known {
			view.unknown[s.ID] = true
			pending = append(pending, s)
			continue
		}
		view.sources = append(view.sources, s)
	}
	view.sources = append(view.sources, pending...)
	return view
}
