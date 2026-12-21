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

// The selector and the authority both decide whether to issue another write.
// Preserve the underlying cause (including cancellation) for diagnostics.
func unconfirmedCreation(cause error) (r.Lease, installFallback, error) {
	return r.Lease{}, noInstallFallback, fmt.Errorf("%w: %w", r.ErrCreationUnconfirmed, cause)
}

// Cleanup must outlive the demand that authorized creation.
func (u *Client) deleteInvalidLease(ctx context.Context, request r.Request, lease r.Lease) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.DefaultOperationTimeout)
	defer cancel()
	return u.Delete(cleanup, request, lease)
}

func (u *Client) install(ctx context.Context, request r.Request, external netip.Addr) (r.Lease, installFallback, error) {
	if external.Is6() {
		lease, err := u.createPinhole(ctx, request)
		if classifyWrite(err) == writeUncertain {
			return unconfirmedCreation(err)
		}
		return lease, fallbackForCreation(err), err
	}
	write, outcome := u.reservePort(ctx, request)
	switch outcome {
	case writeNotSent, writeRejected:
		return r.Lease{}, fallbackForCreation(write.err), write.err
	case writeUncertain:
		u.trace(request, "upnp-write-unconfirmed", write.err)
		if write.port == 0 {
			return unconfirmedCreation(write.err)
		}
	}
	lease := r.Lease{
		External: netip.AddrPortFrom(external, write.port), Lifetime: request.Lifetime,
		GatewayID: u.Service.Gateway.String(), ResourceID: fmt.Sprintf("upnp:%d:%d", request.Endpoint.Protocol, write.port),
		Kind: "ipv4-mapping",
	}
	return u.confirmMapping(ctx, request, lease, write)
}

func (u *Client) renewMapping(ctx context.Context, request r.Request, lease r.Lease) (r.Lease, error) {
	write := u.addMapping(ctx, request, "AddPortMapping", lease.External.Port())
	if write.err != nil {
		// A transport failure does not invalidate an existing lease or
		// extend its original expiry. An empty ACK can still be reconciled.
		if !errors.Is(write.err, r.ErrInvalidResponse) {
			return r.Lease{}, write.err
		}
		u.trace(request, "upnp-renewal-unconfirmed", write.err)
	}
	verified, _, err := u.confirmMapping(ctx, request, lease, write)
	return verified, err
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

type mappingDuration uint8

const (
	durationUnknown mappingDuration = iota
	durationAllowed
	durationOutOfBounds
)

func classifyMappingDuration(raw string, limit time.Duration) (time.Duration, mappingDuration) {
	seconds, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return 0, durationUnknown
	}
	lifetime := time.Duration(seconds) * time.Second
	if lifetime == 0 || lifetime > limit {
		return lifetime, durationOutOfBounds
	}
	return lifetime, durationAllowed
}

type mappingDecision uint8

const (
	rejectMapping mappingDecision = iota
	retainPreviousLease
	revokeInvalidMapping
	publishMapping
)

type mappingAssessment struct {
	decision            mappingDecision
	lifetime            time.Duration
	durationKnown       bool
	observedDescription string
}

func (w mappingWrite) assess(previous mappingToken, renewing bool, limit time.Duration, entry map[string]string) mappingAssessment {
	target := compareMappingTarget(w.endpoint.Local, entry)
	if target == targetConflict {
		return mappingAssessment{decision: rejectMapping}
	}
	description := entry["NewPortMappingDescription"]
	currentMarker := description != "" && description == w.issuedMarker
	confirmedTarget := w.err == nil && target == targetMatch
	lifetime, duration := classifyMappingDuration(entry["NewLeaseDuration"], limit)
	if target == targetMatch && entry["NewEnabled"] == "1" && duration == durationAllowed {
		// Omitted or rewritten descriptions allow an acknowledged lease, but
		// cannot reconcile an unacknowledged create or renewal.
		if confirmedTarget || currentMarker {
			return mappingAssessment{
				decision:            publishMapping,
				lifetime:            lifetime,
				durationKnown:       true,
				observedDescription: description,
			}
		}
		// Retaining an unchanged gateway description (including omitted or
		// rewritten ones) avoids revoking an active lease when only the
		// renewal acknowledgement is ambiguous.
		if renewing && (description == previous.observedDescription || (description != "" && description == previous.issuedMarker)) {
			return mappingAssessment{decision: retainPreviousLease}
		}
		return mappingAssessment{decision: rejectMapping}
	}

	// DeletePortMapping cannot check a marker. An unacknowledged write or
	// incomplete target requires the current marker; an acknowledged write
	// matching our exclusive local endpoint also revokes omitted descriptions
	// or out-of-bounds durations (such as permanent leases) to protect crash TTL.
	if currentMarker || (confirmedTarget && (description == "" || duration == durationOutOfBounds)) {
		return mappingAssessment{decision: revokeInvalidMapping, lifetime: lifetime, durationKnown: duration != durationUnknown}
	}
	return mappingAssessment{decision: rejectMapping}
}

func (u *Client) confirmMapping(ctx context.Context, request r.Request, lease r.Lease, write mappingWrite) (r.Lease, installFallback, error) {
	previous, renewing := lease.Token.(mappingToken)
	// A read can race an unacknowledged write. Even a matching marker
	// authorizes reconciliation only, never installation on a second WAN.
	acknowledgedCreate := !renewing && write.err == nil
	entry, err := u.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, write.port))
	if err != nil {
		if renewing {
			return r.Lease{}, noInstallFallback, errors.Join(write.err, err)
		}
		if acknowledgedCreate && confirmsMappingAbsent(err) {
			return r.Lease{}, tryNextService, err
		}
		if !acknowledgedCreate || errors.Is(err, r.ErrLeaseLost) {
			return unconfirmedCreation(errors.Join(write.err, err))
		}
		// An unreadable entry permits rollback of an acknowledged create.
		// Only a confirmed deletion makes a later retry safe.
		lease.Token = write.mappingToken
		if deleteErr := u.deleteInvalidLease(ctx, request, lease); deleteErr != nil {
			return unconfirmedCreation(errors.Join(err, errInvalidLease, deleteErr))
		}
		return r.Lease{}, noInstallFallback, errors.Join(err, errInvalidLease)
	}
	result := write.assess(previous, renewing, request.Lifetime, entry)
	switch result.decision {
	case publishMapping:
		write.observedDescription = result.observedDescription
		lease.Token = write.mappingToken
		lease.Lifetime = result.lifetime
		return lease, noInstallFallback, nil
	case revokeInvalidMapping:
		lease.Token = write.mappingToken
		u.trace(request, "upnp-invalid-mapping-rollback", r.ErrInvalidResponse)
		deleteErr := u.deleteInvalidLease(ctx, request, lease)
		if acknowledgedCreate && deleteErr == nil {
			return r.Lease{}, tryNextService, errInvalidLease
		}
		cause := errors.Join(write.err, errInvalidLease, deleteErr)
		if deleteErr != nil && result.durationKnown {
			// A router that ignored the requested lifetime may even have
			// installed a permanent rule. A failed delete cannot shorten it.
			return r.Lease{}, noInstallFallback, &r.UnconfirmedMapping{Lifetime: result.lifetime, Cause: cause}
		}
		if deleteErr != nil {
			return unconfirmedCreation(cause)
		}
		return r.Lease{}, noInstallFallback, cause
	case retainPreviousLease:
		// The old lease remains usable only until its original expiry.
		return r.Lease{}, noInstallFallback, write.err
	}
	// Losing authority to publish or renew a mapping does not confer
	// authority to remove it, even if the IGD reports a permanent lease.
	err = write.err
	if !errors.Is(err, r.ErrInvalidResponse) {
		err = errors.Join(err, r.ErrInvalidResponse)
	}
	u.trace(request, "upnp-mapping-ownership-unconfirmed", err)
	if renewing {
		return r.Lease{}, noInstallFallback, errors.Join(err, r.ErrLeaseLost)
	}
	return unconfirmedCreation(err)
}
