package revisionwait

import (
	"slices"
	"time"

	"github.com/windshare/windshare/core/session/protocolsession"
)

// MaxBackgroundReleases allows a few late acknowledgements on healthy
// connections without letting cleanup consume the default 32-lease session.
// This window bounds local RPCs and buffered out-of-order failures only.
// A timeout frees a local slot but cannot prove the sender retired its lease.
const MaxBackgroundReleases = 4

// Pipeline belongs to one transfer worker. Each RPC can complete independently,
// but only the head can consume diagnostic budget. The zero value pipelines.
type Pipeline[T any] struct {
	pending   []*pendingRelease[T]
	completed chan releaseResult[T]
	policy    overlapPolicy
}

type pendingRelease[T any] struct {
	session protocolsession.ProtocolSessionID
	failure *T
}

type releaseResult[T any] struct {
	release *pendingRelease[T]
	failure *T
}

func (q *Pipeline[T]) Start(
	session protocolsession.ProtocolSessionID,
	release func() *T,
	record func(T),
) {
	if q.completed == nil {
		q.completed = make(chan releaseResult[T], MaxBackgroundReleases)
	}
	for len(q.pending) == MaxBackgroundReleases {
		q.consume(<-q.completed, record)
	}
	entry := &pendingRelease[T]{session: session}
	q.pending = append(q.pending, entry)
	go func() { q.completed <- releaseResult[T]{release: entry, failure: release()} }()
}

func (q *Pipeline[T]) CollectReady(record func(T)) {
	for len(q.pending) > 0 {
		select {
		case result := <-q.completed:
			q.consume(result, record)
		default:
			return
		}
	}
}

func (q *Pipeline[T]) consume(result releaseResult[T], record func(T)) {
	if result.failure == nil {
		// Success needs no ordering. Reuse its slot even if the oldest RPC
		// stalls, so one slow response cannot serialize healthy siblings.
		index := slices.Index(q.pending, result.release)
		q.pending = slices.Delete(q.pending, index, index+1)
	} else {
		result.release.failure = result.failure
	}
	for len(q.pending) > 0 && q.pending[0].failure != nil {
		record(*q.pending[0].failure)
		q.pending = slices.Delete(q.pending, 0, 1)
	}
}

func (q *Pipeline[T]) HasPending(session protocolsession.ProtocolSessionID) bool {
	return slices.ContainsFunc(q.pending, func(p *pendingRelease[T]) bool {
		return p.session == session && p.failure == nil
	})
}

func (q *Pipeline[T]) AwaitSession(session protocolsession.ProtocolSessionID, record func(T)) {
	for q.HasPending(session) {
		q.consume(<-q.completed, record)
	}
}

func (q *Pipeline[T]) Drain(record func(T)) {
	for len(q.pending) > 0 {
		q.consume(<-q.completed, record)
	}
}

// An overlapping denial can mean either a single-slot sender or unrelated
// demand. Allow one recovery probe after a sustained run of serial files.
// A second collision pins the generation, so even very long transfers pay at
// most one extra backoff. Never probe after an expensive sender hint.
const (
	serialFilesBeforeProbe = 32
	maxRecoveryProbeHint   = 500 * time.Millisecond
)

type overlapMode uint8

const (
	normal overlapMode = iota
	cooling
	probeUsed
	pinned
)

type overlapPolicy struct {
	session     protocolsession.ProtocolSessionID
	mode        overlapMode
	serialFiles int
}

// Constrain only attributes pressure to cleanup that overlapped this OPEN.
// A release can finish during RetryAfter, so collect completions only after
// this decision. A replacement generation never inherits the denial.
func (q *Pipeline[T]) Constrain(before, current protocolsession.ProtocolSessionID, signal *CapacitySignal) bool {
	sender := signal.ProtocolSession()
	if !q.HasPending(before) || (!before.IsZero() && before != sender) || (!current.IsZero() && current != sender) {
		return false
	}
	mode := cooling
	if signal.RetryAfter() > maxRecoveryProbeHint || (q.policy.session == sender && q.policy.mode == probeUsed) {
		mode = pinned
	}
	q.policy = overlapPolicy{session: sender, mode: mode}
	return true
}

type ReleaseMode uint8

const (
	Background ReleaseMode = iota
	Inline
	ResumeBackground
)

// NextRelease runs once for each accepted settlement. Session admission may
// still require inline cleanup even if this job can tolerate overlap.
func (q *Pipeline[T]) NextRelease(session protocolsession.ProtocolSessionID) ReleaseMode {
	p := &q.policy
	if p.mode == normal {
		return Background
	}
	if session.IsZero() {
		return Inline
	}
	if session != p.session {
		prior := p.mode
		*p = overlapPolicy{}
		if prior == probeUsed {
			return Background
		}
		return ResumeBackground
	}
	switch p.mode {
	case pinned:
		return Inline
	case cooling:
		if p.serialFiles < serialFilesBeforeProbe {
			p.serialFiles++
			return Inline
		}
		// Resuming overlap spends the probe even if the session denies the reservation.
		p.mode = probeUsed
		return ResumeBackground
	default:
		return Background
	}
}
