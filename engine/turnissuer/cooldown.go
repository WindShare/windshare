package turnissuer

import (
	"encoding/json"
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

func (r *Resolver) deferService(id string, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cooldowns[id].Before(until) {
		r.cooldowns[id] = until
	}
}

type availability struct {
	sources    []source
	unknown    map[string]bool
	configured bool
	recheckAt  time.Time
}

// Only a full request can substitute a different service. Do not duplicate a
// sibling attempt, start speculative probes or consume unrelated capacity.
func (v availability) replacements(request turngrant.IssueRequest, issued []outcome) []source {
	if len(request.ServiceIDs) != 0 || v.recheckAt.IsZero() {
		return nil
	}
	places := 0
	for _, item := range issued {
		if item.limited {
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

func (r *Resolver) availability(request turngrant.IssueRequest) availability {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.options.Now()
	view := availability{unknown: make(map[string]bool)}
	var pending []source
	for _, s := range r.sources {
		if s.origin != "" {
			enabled, known := r.known[s.ID]
			if !known {
				view.unknown[s.ID] = true
				pending = append(pending, s)
				view.configured = true
				continue
			}
			if !enabled {
				continue
			}
		}
		view.configured = true
		// An issuance quota cannot withdraw a credential already held by this session.
		if until := r.cooldowns[s.ID]; now.Before(until) && !request.Reusable[s.ID] {
			relevant := (request.Mode == p.TURNAll || s.EffectiveRole() != relayconfig.RoleFallback) &&
				(len(request.ServiceIDs) == 0 || slices.Contains(request.ServiceIDs, s.ID))
			if relevant && (view.recheckAt.IsZero() || until.Before(view.recheckAt)) {
				view.recheckAt = until
			}
			continue
		}
		view.sources = append(view.sources, s)
	}
	view.sources = append(view.sources, pending...)
	return view
}
