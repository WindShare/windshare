// Package turnissuer resolves the immutable TURN configuration selected by a share.
package turnissuer

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	d "github.com/windshare/windshare/core/diagnostics"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
	"github.com/windshare/windshare/engine/relayconfig"
)

const issueTimeout = 5 * time.Second
const discoveryTimeout = 3 * time.Second

type Options struct {
	HTTP   *http.Client
	Now    func() time.Time
	Random io.Reader
	Trace  turngrant.Trace
}

type Resolver struct {
	options     Options
	sources     []source
	lifetime    context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	randomMu    sync.Mutex
	known       map[string]bool
	cooldowns   map[string]*cooldown
	discovering map[string]chan struct{}
	probes      sync.WaitGroup
}

func (sources Sources) Open(owner context.Context, options Options) *Resolver {
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Random == nil {
		options.Random = rand.Reader
	}
	var client http.Client
	if options.HTTP != nil {
		client = *options.HTTP
	} else {
		client.Transport = proxyroute.DefaultTransport()
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	options.HTTP = &client
	ctx, cancel := context.WithCancel(owner)
	r := &Resolver{
		options: options, sources: sources.ordered, lifetime: ctx, cancel: cancel,
		known: make(map[string]bool), cooldowns: make(map[string]*cooldown),
		discovering: make(map[string]chan struct{}),
	}
	for _, s := range r.sources {
		if s.advertised {
			r.known[s.ID] = true
		}
	}
	for _, s := range r.sources {
		if s.origin != "" && !s.advertised {
			r.discover(s)
		}
	}
	return r
}

func (r *Resolver) Close() {
	r.mu.Lock()
	r.cancel()
	r.mu.Unlock()
	r.probes.Wait()
}

// A probe belongs to the share. An issuing session can abandon its wait while
// other sessions still need the same endpoint's result.
func (r *Resolver) discover(s source) <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, known := r.known[s.ID]; known || r.lifetime.Err() != nil {
		return nil
	}
	if done := r.discovering[s.ID]; done != nil {
		return done
	}
	done := make(chan struct{})
	r.discovering[s.ID] = done
	r.probes.Go(func() {
		ctx, cancel := context.WithTimeout(r.lifetime, discoveryTimeout)
		defer cancel()
		var capability struct {
			Managed bool `json:"managed_turn"`
		}
		err := r.request(ctx, http.MethodGet, s.origin+"/.well-known/windshare", "", nil, &capability)
		if err == nil {
			r.options.Trace.Event("turn_capability_discovered", s.ID, d.Fields{"enabled": d.Bool(capability.Managed)})
		} else if !errors.Is(ctx.Err(), context.Canceled) {
			traceIssuerFailure(r.options.Trace, "turn_capability_failed", s, err)
		}
		r.mu.Lock()
		if err == nil {
			r.known[s.ID] = capability.Managed
		}
		delete(r.discovering, s.ID)
		close(done)
		r.mu.Unlock()
	})
	return done
}

type outcome struct {
	target     source
	retained   bool
	credential turngrant.Credential
}

func (o outcome) unfilled() bool {
	return !o.retained && o.credential.ServiceID == ""
}

func (r *Resolver) Issue(ctx context.Context, request turngrant.IssueRequest) turngrant.IssueResult {
	ctx, cancel := context.WithTimeout(ctx, issueTimeout)
	defer cancel()
	// A sibling can take longer than a short retry delay. Keep the selection
	// cutoff stable so an elapsed deadline still reaches the receiver.
	started := r.options.Now()
	view := r.availability(request, started)
	available, unknown := view.sources, view.unknown
	targets := activeServices(available, unknown, request)
	ready := readyTargets(request, targets, unknown)
	issued := make([]outcome, p.MaxGrantsPerMessage)
	count := 0
	var wg sync.WaitGroup
	issue := func(target source, needsProbe bool) {
		slot := &issued[count]
		count++
		if request.CanReuse(target.ID) {
			*slot = outcome{target: target, retained: true}
			return
		}
		wg.Go(func() {
			*slot = r.issueSelected(ctx, request, target, needsProbe)
		})
	}
	for _, target := range ready {
		issue(target, unknown[target.ID])
	}
	missingFallback := false
	if len(ready) < len(targets) {
		for _, probe := range r.probeUnknown(available, unknown) {
			if !r.awaitProbe(ctx, request, probe.target, probe.done) {
				continue
			}
			issue(probe.target, false)
			if count == len(targets) {
				break
			}
		}
		if count == len(ready) && !unknown[targets[count].ID] {
			// The last confirmed parallel service remains usable if no fallback was found.
			issue(targets[count], false)
			missingFallback = true
		}
	}
	wg.Wait()
	view = r.availability(request, started)
	// Fill newly vacant places once within the original request deadline.
	if replacements := view.replacements(request, issued[:count]); len(replacements) > 0 && ctx.Err() == nil {
		count = len(slices.DeleteFunc(issued[:count], outcome.unfilled))
		for _, target := range replacements {
			issue(target, false)
		}
		wg.Wait()
		view = r.availability(request, started)
	}
	return summarizeIssuance(request, issued[:count], view, missingFallback)
}

func (r *Resolver) issueSelected(ctx context.Context, request turngrant.IssueRequest, target source, needsProbe bool) outcome {
	if needsProbe && !r.awaitProbe(ctx, request, target, r.discover(target)) {
		return outcome{target: target}
	}
	fetch := func() (turngrant.Credential, error) {
		return r.fetchCredential(ctx, request, target)
	}
	var credential turngrant.Credential
	var err error
	if request.Session != nil {
		credential, err = request.Session.Acquire(ctx, target.ID, fetch)
	} else {
		credential, err = fetch()
	}
	if limit, ok := errors.AsType[*turngrant.QuotaDenied](err); ok && limit != nil && !limit.Until.IsZero() {
		request.Trace.Event("turn_issuer_limited", target.ID, d.Fields{"kind": d.Text(target.Kind), "retry_after_ms": d.Millis(limit.Until.Sub(r.options.Now()))})
	} else if err != nil {
		traceIssuerFailure(request.Trace, "turn_grant_failed", target, err)
	} else {
		return outcome{target: target, credential: credential}
	}
	return outcome{target: target}
}

func traceIssuerFailure(trace turngrant.Trace, event string, target source, err error) {
	fields := d.Fields{"kind": d.Text(target.Kind), "role": d.Text(target.EffectiveRole())}
	if proxy, ok := errors.AsType[*proxyroute.Failure](err); ok {
		proxy.AddDiagnosticFields(fields)
	} else {
		fields["reason"] = d.Text("issuer_unavailable")
	}
	trace.Event(event, target.ID, fields)
}

func summarizeIssuance(request turngrant.IssueRequest, issued []outcome, view availability, missingFallback bool) turngrant.IssueResult {
	available, unknown := view.sources, view.unknown
	result := turngrant.IssueResult{Recheck: view.recheck}
	result.HasFallback = slices.ContainsFunc(available, func(s source) bool { return !unknown[s.ID] && s.EffectiveRole() == relayconfig.RoleFallback })
	// A transient discovery failure leaves the fourth parallel grant usable.
	// A receiver that still has room can retry the missing fallback role.
	retry := missingFallback && (len(unknown) != 0 || result.HasFallback)
	for _, item := range issued {
		switch {
		case item.retained:
			result.Retained = append(result.Retained, item.target.ID)
		case item.credential.ServiceID != "":
			result.Credentials = append(result.Credentials, item.credential)
		case slices.ContainsFunc(available, func(s source) bool { return s.ID == item.target.ID }):
			// Discovery and managed issuance can permanently disable a target.
			// Only services still eligible warrant another request.
			retry = true
		}
	}
	// A disabled managed endpoint can uncover a previously unselected service.
	// Return its cached grant immediately, or issue it on the next bounded request.
	for _, s := range activeServices(available, unknown, request) {
		if slices.ContainsFunc(issued, func(item outcome) bool { return item.target.ID == s.ID }) {
			continue
		}
		if request.CanReuse(s.ID) && len(result.Retained)+len(result.Credentials) < p.MaxGrantsPerMessage {
			result.Retained = append(result.Retained, s.ID)
		} else {
			retry = true
		}
	}
	switch {
	case retry:
		result.Status = p.TURNRetryStatus(len(result.Retained) + len(result.Credentials))
	case len(result.Credentials)+len(result.Retained) > 0:
		result.Status = p.TURNOK
	case !view.configured:
		result.Status = p.TURNUnconfigured
	case len(unknown) > 0 && len(unknown) == len(available):
		result.Status = p.TURNRetryLater
	default:
		result.Status = p.TURNOK
	}
	return result
}

type capabilityProbe struct {
	target source
	done   <-chan struct{}
}

func (r *Resolver) probeUnknown(available []source, unknown map[string]bool) []capabilityProbe {
	// A share can select more private relays than a session can use as TURN
	// paths. Check all eligible alternatives, but issue only for open places.
	probes := make([]capabilityProbe, 0, len(unknown))
	for _, s := range available {
		if unknown[s.ID] {
			probes = append(probes, capabilityProbe{s, r.discover(s)})
		}
	}
	return probes
}

func (r *Resolver) awaitProbe(ctx context.Context, request turngrant.IssueRequest, s source, done <-chan struct{}) bool {
	if done != nil {
		select {
		case <-ctx.Done():
			return false
		case <-done:
		}
	}
	r.mu.Lock()
	enabled, known := r.known[s.ID]
	r.mu.Unlock()
	// A negative capability is permanent for this share. Only an unknown
	// capability needs another probe.
	if !known && request.Retries != nil {
		r.deferFailure(request, s, "discovery")
	}
	return enabled
}
