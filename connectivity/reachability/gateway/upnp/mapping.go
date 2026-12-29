package upnp

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

// Publication authority ends even when deletion fails. Callers deciding
// whether another write is safe need the deletion result separately.
var errInvalidLease = errors.Join(r.ErrLeaseLost, r.ErrInvalidResponse)

func unknownWrite(cause error) (r.LeaseResult, installFallback) {
	return r.UnresolvedWrite(r.MappingEvidence{}, cause), stopOperation
}

// Cleanup must outlive the demand that authorized creation.
func (u *Client) deleteInvalidLease(ctx context.Context, request r.Request, lease r.Lease) (absent bool, err error) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.DefaultOperationTimeout)
	defer cancel()
	return u.deleteMapping(cleanup, request, lease)
}

// A rule can disappear before cleanup. Rollback retains the SOAP fault
// for diagnostics even when revocation has already achieved its goal.
func (u *Client) deleteMapping(ctx context.Context, request r.Request, lease r.Lease) (absent bool, err error) {
	if !ownsMapping(request, lease) {
		return false, r.ErrInvalid
	}
	_, err = u.call(ctx, request, "DeletePortMapping", portArgs(request, lease.External.Port()))
	return err == nil || confirmsAbsence("DeletePortMapping", soapNoMapping, err), err
}

func (u *Client) install(ctx context.Context, plan *reservationPlan, external netip.Addr) (r.LeaseResult, installFallback) {
	request := plan.request
	if external.Is6() {
		lease, err := u.createPinhole(ctx, request)
		if classifyWrite(err) == writeUncertain {
			return unknownWrite(err)
		}
		if err != nil {
			return r.Failed(err), fallbackForCreation(err)
		}
		return r.Granted(lease), stopOperation
	}
	write, outcome := u.reservePort(ctx, plan)
	switch outcome {
	case writeNotSent:
		// Cancellation during a read-only vacancy check leaves no live write.
		if errors.Is(write.err, context.Canceled) || errors.Is(write.err, context.DeadlineExceeded) {
			return r.Failed(write.err), stopOperation
		}
		return r.Failed(write.err), fallbackForCreation(write.err)
	case writeRejected:
		return r.Failed(write.err), fallbackForCreation(write.err)
	case writeUncertain:
		u.trace(request, "upnp-write-unconfirmed", write.err)
		if write.port == 0 {
			return unknownWrite(write.err)
		}
	}
	lease := r.Lease{
		External: netip.AddrPortFrom(external, write.port), Lifetime: request.Lifetime,
		GatewayID: u.Service.Gateway.String(), ResourceID: fmt.Sprintf("upnp:%d:%d", request.Endpoint.Protocol, write.port),
		Kind: "ipv4-mapping",
	}
	return u.confirmMapping(ctx, request, lease, write)
}

func (u *Client) renewMapping(ctx context.Context, request r.Request, lease r.Lease) r.LeaseResult {
	write := u.addMapping(ctx, request, "AddPortMapping", lease.External.Port())
	if isPortConflictFault(write.err) {
		// The IGD refused this write. Retire the old handle immediately,
		// but only exclude the assigned port from the next creation pass.
		result := r.Lost(errors.Join(write.err, r.ErrLeaseLost))
		result.RejectedPorts = []r.PortRejection{u.rejectedPort(request, write.port)}
		return result
	}
	if write.err != nil {
		// A transport failure does not invalidate an existing lease or
		// extend its original expiry. An empty ACK can still be reconciled.
		if !errors.Is(write.err, r.ErrInvalidResponse) {
			return renewalWriteFailure(write.err)
		}
		u.trace(request, "upnp-renewal-unconfirmed", write.err)
	}
	verified, _ := u.confirmMapping(ctx, request, lease, write)
	return verified
}

// Both creation and renewal can race a readback after a lost ACK. Even
// definitive absence at read time cannot exclude a late write in that case.
func (u *Client) failedReadback(ctx context.Context, request r.Request, lease r.Lease, write mappingWrite, readErr error) (r.LeaseResult, installFallback) {
	_, renewing := lease.Token.(mappingToken)
	cause := errors.Join(write.err, readErr)
	switch {
	case reportsMissingEntry(readErr):
		if write.err != nil || !confirmsMappingAbsent(readErr) {
			return unknownWrite(cause)
		}
		if renewing {
			return r.Lost(cause), stopOperation
		}
		return r.Lost(cause), tryNextService
	case renewing:
		if write.err != nil || errors.Is(readErr, r.ErrInvalidResponse) {
			return r.UnconfirmedRenewal(cause, r.RetryWithBackoff), stopOperation
		}
		// The write was acknowledged even if the verification read never left.
		return r.UnconfirmedRenewal(cause, r.RetryNormally), stopOperation
	case write.err != nil:
		return unknownWrite(cause)
	}

	// An unreadable entry permits rollback of an acknowledged create.
	// Only a confirmed deletion makes a later retry safe.
	lease.Token = write.mappingToken
	absent, deleteErr := u.deleteInvalidLease(ctx, request, lease)
	cause = errors.Join(readErr, errInvalidLease, deleteErr)
	if !absent {
		return unknownWrite(cause)
	}
	return r.Lost(cause), stopOperation
}

type mappingToken struct {
	endpoint r.Endpoint
	port     uint16
	// An IGD can keep echoing the first marker across renewals, or omit and
	// rewrite descriptions altogether. observedDescription records what the
	// gateway last echoed so an unconfirmed renewal only reports lease loss on
	// an actual change.
	issuedMarker        string
	observedDescription string
}

func ownsMapping(request r.Request, lease r.Lease) bool {
	token, ok := lease.Token.(mappingToken)
	return ok && token.issuedMarker != "" && token.endpoint == request.Endpoint &&
		token.port != 0 && token.port == lease.External.Port()
}

type mappingTarget uint8

const (
	targetIncomplete mappingTarget = iota
	targetConflict
	targetMatch
)

func compareMappingTarget(local netip.AddrPort, entry map[string]string) mappingTarget {
	client, port := entry["NewInternalClient"], entry["NewInternalPort"]
	// A missing field must not hide a contradiction in the other field.
	if (client != "" && client != local.Addr().String()) ||
		(port != "" && port != strconv.Itoa(int(local.Port()))) {
		return targetConflict
	}
	if client == "" || port == "" {
		return targetIncomplete
	}
	return targetMatch
}

type lifetimeKind uint8

const (
	lifetimeUnknown lifetimeKind = iota
	lifetimeFinite
	lifetimePermanent
)

type mappingLifetime struct {
	kind     lifetimeKind
	duration time.Duration
}

func readMappingLifetime(raw string) mappingLifetime {
	seconds, err := strconv.ParseUint(raw, 10, 32)
	switch {
	case err != nil:
		return mappingLifetime{}
	case seconds == 0:
		return mappingLifetime{kind: lifetimePermanent}
	default:
		return mappingLifetime{kind: lifetimeFinite, duration: time.Duration(seconds) * time.Second}
	}
}

type mappingDecision uint8

const (
	rejectMapping mappingDecision = iota
	conflictingMapping
	retainPreviousLease
	revokeInvalidMapping
	publishMapping
)

type mappingAssessment struct {
	decision            mappingDecision
	lifetime            mappingLifetime
	observedDescription string
}

func (w mappingWrite) assess(previous mappingToken, renewing bool, limit time.Duration, entry map[string]string) mappingAssessment {
	target := compareMappingTarget(w.endpoint.Local, entry)
	description := entry["NewPortMappingDescription"]
	currentMarker := description != "" && description == w.issuedMarker
	// Another listener's lifetime cannot establish how long our write may survive.
	// Incomplete targets need the fresh marker to link the observation to this write.
	if target == targetConflict {
		return mappingAssessment{decision: conflictingMapping}
	}
	if target == targetIncomplete && !currentMarker {
		return mappingAssessment{decision: rejectMapping}
	}

	lifetime := readMappingLifetime(entry["NewLeaseDuration"])
	result := mappingAssessment{decision: rejectMapping, lifetime: lifetime}
	confirmedTarget := w.err == nil && target == targetMatch
	enabled, enabledOK := parseUPnPBool(entry["NewEnabled"])
	if target == targetMatch && enabledOK && enabled && lifetime.kind == lifetimeFinite && lifetime.duration <= limit {
		switch {
		case confirmedTarget || currentMarker:
			result.decision = publishMapping
			result.observedDescription = description
		case renewing && (description == previous.observedDescription || (description != "" && description == previous.issuedMarker)):
			// An unchanged echo can preserve the previous term, never extend it.
			result.decision = retainPreviousLease
		}
		return result
	}

	// DeletePortMapping cannot check a marker. An acknowledged write to our
	// exclusive listener can also revoke an overlong lease to protect crash TTL.
	outOfBounds := lifetime.kind == lifetimePermanent || lifetime.duration > limit
	if currentMarker || (confirmedTarget && (description == "" || outOfBounds)) {
		result.decision = revokeInvalidMapping
	}
	return result
}

func (u *Client) confirmMapping(ctx context.Context, request r.Request, lease r.Lease, write mappingWrite) (r.LeaseResult, installFallback) {
	entry, err := u.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, write.port))
	if err != nil {
		return u.failedReadback(ctx, request, lease, write, err)
	}
	previous, renewing := lease.Token.(mappingToken)
	result := write.assess(previous, renewing, request.Lifetime, entry)
	switch result.decision {
	case publishMapping:
		write.observedDescription = result.observedDescription
		lease.Token = write.mappingToken
		lease.Lifetime = result.lifetime.duration
		return r.Granted(lease), stopOperation
	case revokeInvalidMapping:
		lease.Token = write.mappingToken
		u.trace(request, "upnp-invalid-mapping-rollback", r.ErrInvalidResponse)
		absent, deleteErr := u.deleteInvalidLease(ctx, request, lease)
		cause := errors.Join(write.err, errInvalidLease, deleteErr)
		if !absent {
			return u.unresolvedMapping(request, write.port, result, cause)
		}
		// An unacknowledged write may still be in flight on this WAN.
		if !renewing && write.err == nil {
			return r.Lost(cause), tryNextService
		}
		return r.Lost(cause), stopOperation
	case retainPreviousLease:
		// The old lease remains usable only until its original expiry.
		return r.UnconfirmedRenewal(write.err, r.RetryWithBackoff), stopOperation
	}
	// Losing authority to publish or renew a mapping does not confer
	// authority to remove it, even if the IGD reports a permanent lease.
	err = write.err
	if !errors.Is(err, r.ErrInvalidResponse) {
		err = errors.Join(err, r.ErrInvalidResponse)
	}
	u.trace(request, "upnp-mapping-ownership-unconfirmed", err)
	if renewing {
		err = errors.Join(err, r.ErrLeaseLost)
	}
	if result.decision == conflictingMapping {
		lost := r.Lost(err)
		if write.err != nil {
			// A late write and another listener's current occupancy can coexist.
			lost = r.UnresolvedWrite(r.MappingEvidence{}, err)
		}
		lost.DisputedPort = u.portConflict(request, write.port)
		return lost, stopOperation
	}
	return u.unresolvedMapping(request, write.port, result, err)
}

// A rejected claim and a failed rollback both leave a possible rule behind.
// Neither grants a lease or permission to delete on a later pass.
func (u *Client) unresolvedMapping(request r.Request, port uint16, result mappingAssessment, cause error) (r.LeaseResult, installFallback) {
	lifetime := result.lifetime
	if lifetime.kind == lifetimeUnknown {
		return unknownWrite(cause)
	}
	evidence := r.MappingEvidence{Source: r.UnattributedEntry, Lifetime: lifetime.duration}
	if result.decision == revokeInvalidMapping {
		evidence.Source = r.FailedMappingRollback
	}
	if lifetime.kind == lifetimePermanent {
		evidence.CheckAbsent = u.checkVacancy(request, port)
	}
	return r.UnresolvedWrite(evidence, cause), stopOperation
}

func (u *Client) portConflict(request r.Request, port uint16) *r.PortConflict {
	return &r.PortConflict{ExternalPort: port, CheckAbsent: u.checkVacancy(request, port)}
}

// Discovery may later prefer another WAN, and AddAnyPortMapping may have
// reserved a different port than the one suggested by the local listener.
func (u *Client) checkVacancy(request r.Request, port uint16) r.MappingCheck {
	client := Client{Service: u.Service, HTTP: u.HTTP}
	// A long-lived check must not retain a snapshot of unrelated ports.
	request.ExcludedPorts = nil
	return func(ctx context.Context) (bool, error) {
		_, err := client.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, port))
		if confirmsMappingAbsent(err) {
			return true, nil
		}
		return false, err
	}
}
