package share

import (
	"context"
	"io"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func PlannedRelays(plan relayplan.Plan, startup *relayset.SenderStartup) func(context.Context, []string, relayset.SenderFactory) (Relays, error) {
	return func(ctx context.Context, _ []string, create relayset.SenderFactory) (Relays, error) {
		value, err := relayset.NewPlannedSender(ctx, plan, create, startup)
		if err != nil {
			return nil, err
		}
		return nativeRelays{value}, nil
	}
}

type startupRegistrations struct {
	planned   map[string]relayprofile.Registration
	discovery *community.Startup
}

func (r startupRegistrations) lookup(url string) (relayprofile.Registration, bool) {
	if relay := r.discovery.Resolved(url); relay != nil {
		return relay.Registration, true
	}
	candidate, ok := r.planned[url]
	return candidate, ok
}

func nativeReserveSource(reserve relayprofile.ReserveSource) func() relayset.SourceReservation {
	if reserve == nil {
		return nil
	}
	// Convert at dial time so a published route can follow egress changes
	// without exposing the native sender's result type through relayprofile.
	return func() relayset.SourceReservation {
		return relayset.SourceReservation(reserve())
	}
}

func prepareRelay(ctx context.Context, prepared Prepared, candidate relayprofile.Registration, d Dependencies, o *observations) (Relay, error) {
	var reserve relayprofile.ReserveSource
	if route := candidate.Community; route != nil {
		var err error
		reserve, err = route.Check(ctx)
		if err != nil {
			return nil, err
		}
		// Publication can retire a cold route while its probe is running.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		route.Ready.Store(true)
	}
	material := prepared.Registration()
	shareID, shareInstance, pkHash, err := relayRegistrationIdentity(material)
	if err != nil {
		return nil, err
	}
	var resumeToken v2.ResumeToken
	if _, err := io.ReadFull(d.Control.Random, resumeToken[:]); err != nil {
		return nil, err
	}
	register, err := relayv2.NewFreshRegisterInit(shareID, shareInstance, pkHash, material.Descriptor, resumeToken)
	if err != nil {
		return nil, err
	}
	endpoint, err := v2.NormalizeRelayEndpoint(candidate.PublicURL)
	if err != nil {
		return nil, err
	}
	capacity := 0
	if o.detailed {
		capacity = relayv2.DefaultLifecycleObservationCapacity
	}
	var attempts relayset.AttemptControl
	if d.Attempts != nil {
		attempts = d.Attempts(candidate.PublicURL)
	}
	config := relayset.SenderLifecycleConfig{
		Candidate: relayset.Candidate{PublicURL: candidate.PublicURL, Authorization: candidate.Authorization}, Fresh: register, ResumeToken: resumeToken,
		PrivateKey: material.SenderPrivateKey, Descriptor: material.Descriptor,
		LifecycleObservationCapacity: capacity,
		ObserveConnection:            o.attachRelay,
		Diagnostics:                  d.Control.Diagnostics,
		Attempts:                     attempts,
		ReserveSource:                nativeReserveSource(reserve),
		Controls:                     d.RelayControls,
		Clock:                        d.Clock,
		ObserveAttempt: func(attempt relayset.Attempt) {
			if attempt.State != relayset.AttemptParked && attempt.State != relayset.AttemptStage {
				o.emit(Observation{RelayAttempt: &RelayAttempt{Endpoint: endpoint, Attempt: attempt}})
			}
			if d.ObserveAttempt != nil {
				d.ObserveAttempt(candidate.PublicURL, attempt)
			}
		},
	}
	if d.Controller != nil {
		config.AllowRecovery = d.Controller.activity.allowRecovery
	}
	if route := candidate.Community; route != nil {
		config.HTTPClient, config.Origin = route.Client, route.Origin
	} else {
		config.HTTPClient = proxyroute.RelayClient()
	}
	relay, err := d.Relay(config)
	if relay != nil {
		o.registerRelay(relay)
	}
	return relay, err
}

func relayRegistrationIdentity(material liveshare.RegistrationMaterial) (v2.ShareID, v2.ShareInstance, v2.PKHash, error) {
	shareID, err := v2.ShareIDFromBytes(material.ShareID)
	if err != nil {
		return v2.ShareID{}, v2.ShareInstance{}, v2.PKHash{}, err
	}
	instance, err := v2.ShareInstanceFromBytes(material.ShareInstance)
	if err != nil {
		return v2.ShareID{}, v2.ShareInstance{}, v2.PKHash{}, err
	}
	hash, err := v2.PKHashFromBytes(material.PKHash)
	return shareID, instance, hash, err
}

func wakeOnNetworkChange(ctx context.Context, wake func()) {
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{})
	defer watcher.Close()
	watcher.WatchEgress(ctx, wake)
}
