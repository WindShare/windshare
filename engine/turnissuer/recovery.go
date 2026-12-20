package turnissuer

import (
	"context"
	"errors"

	d "github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/turngrant"
)

// Run inside the session's acquisition flight. Waiters share the outcome,
// including its backoff, without counting a second upstream attempt.
func (r *Resolver) fetchCredential(ctx context.Context, request turngrant.IssueRequest, target source) (turngrant.Credential, error) {
	if request.Retries == nil {
		return r.issueWhenAvailable(ctx, target, request.Trace)
	}
	// Selection can precede a sibling flight finishing with an error.
	if until, _ := request.Retries.Deferred(target.ID, request.Mode, r.options.Now()); !until.IsZero() {
		return turngrant.Credential{}, errUnavailable
	}
	credential, err := r.issueWhenAvailable(ctx, target, request.Trace)
	if err == nil {
		request.Retries.Succeeded(target.ID)
		return credential, nil
	}
	limit, limited := errors.AsType[*turngrant.QuotaDenied](err)
	if (!limited || limit == nil || limit.Until.IsZero()) && !errors.Is(err, errDisabled) && !errors.Is(ctx.Err(), context.Canceled) {
		r.deferFailure(request, target, "issuance")
	}
	return credential, err
}

func (r *Resolver) deferFailure(request turngrant.IssueRequest, target source, stage string) {
	delay := request.Retries.Failed(target.ID, r.options.Now())
	request.Trace.Event("turn_issuer_backoff", target.ID, d.Fields{
		"stage": d.Text(stage), "role": d.Text(target.EffectiveRole()), "retry_after_ms": d.Millis(delay),
	})
}
