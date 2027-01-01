// Package share owns native sender application orchestration.
package share

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/connectivity/turnsession"

	"github.com/windshare/windshare/engine/relayprofile"

	"github.com/windshare/windshare/core/diagnostics"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"

	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/internal/nativeconnectivity"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/networkconfig"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

var ErrConfiguration = errors.New("invalid share workflow configuration")

var ErrInvalidChunkSize = errors.New("invalid share block size")

type Request struct {
	IdlePolicy  IdlePolicy
	Network     []relayplan.Candidate
	Discovery   *community.Startup
	Attribution attributionReader
	Source      liveshare.FileSourceFactory
	Relays      []relayprofile.Registration
	Standby     []relayprofile.Registration
	ChunkSize   uint32
	Diagnostics diagnostics.Sink
}

type Ready struct {
	Capability          link.Link
	SelectedRootSummary liveshare.SelectedRootSummary
	RelayEndpoint       v2.RelayEndpoint
	Registrations       relayset.SenderRegistrations
	FrozenCandidates    []networkconfig.Candidate
}

type Result struct {
	Elapsed time.Duration
	// Ready records first service readiness, not availability at shutdown.
	Ready bool
}

// Prepared makes preparation and shutdown independently testable while the
// production adapter keeps the sender's unique runtime-factory authority.
type Prepared interface {
	AuthorizeRegistration() error
	Registration() liveshare.RegistrationMaterial
	Capability() link.Link
	SelectedRootSummary() liveshare.SelectedRootSummary
	NewRuntimeFactory(liveshare.RuntimeFactoryConfig) (SessionFactory, error)
	// StartRootPrefetch schedules optional work without waiting for a scan.
	StartRootPrefetch()
	Close() error
}

type SessionFactory interface {
	AdmitChannel(context.Context, protocolsession.FrameChannel) (sendersession.ChannelAdmission, error)
	// Stop freezes admission before returning and joins terminal work on success.
	// An expired wait must remain joinable through a subsequent Stop call.
	Stop(context.Context, string) error
}

type Relays interface {
	Accept(context.Context) (protocolsession.FrameChannel, error)
	WaitReady(context.Context) error
	ReadyRelayURL() string
	Wake()
	StopRecovery()
	Cleanup(context.Context) error
}

type Peers interface {
	sendersession.PeerHandlerFactory
	Close(context.Context) error
}

type Relay interface {
	relayset.SenderEndpoint
	CompleteObservations() relayv2.LifecycleObservationCompletion
}

// SleepInhibitor keeps the host awake while sender content transfers are active.
type SleepInhibitor interface {
	InhibitSleep(reason string) (release func(), err error)
}

type RoutePublisher interface {
	PublishRelayHints(selected []string) networkconfig.PublishedRoutes
}

type Dependencies struct {
	TURNProvider     turnsession.Provider
	Clock            relayset.Clock
	Control          task.Control
	Controller       *Controller
	Routes           RoutePublisher
	RevisionCapacity *content.HandlePool
	CatalogBudget    *catalog.BudgetAccount
	CacheBudget      *contentflow.ProcessCacheBudget
	Connectivity     *nativeconnectivity.Capacity
	ICEPool          func() icepolicy.ICEEndpointPool
	SleepInhibitor   SleepInhibitor
	SetRefreshDemand func(active bool)
	Prepare          func(context.Context, liveshare.SenderConfig) (Prepared, error)
	Relays           func(context.Context, []string, relayset.SenderFactory) (Relays, error)
	Relay            func(relayset.SenderLifecycleConfig) (Relay, error)
	Peers            func(nativeconnectivity.SenderConfig) (Peers, error)
	PollNetwork      func(context.Context, func())
	Attempts         func(string) relayset.AttemptControl
	RelayControls    *relayset.SenderControls
	ObserveAttempt   func(string, relayset.Attempt)
}

type nativePrepared struct{ *liveshare.PreparedSender }

func (p nativePrepared) NewRuntimeFactory(config liveshare.RuntimeFactoryConfig) (SessionFactory, error) {
	return p.PreparedSender.NewRuntimeFactory(config)
}

func (d Dependencies) normalized() Dependencies {
	if d.Prepare == nil {
		d.Prepare = func(ctx context.Context, config liveshare.SenderConfig) (Prepared, error) {
			p, err := liveshare.PrepareSender(ctx, config)
			if p == nil {
				return nil, err
			}
			return nativePrepared{p}, err
		}
	}
	if d.Relays == nil {
		d.Relays = func(ctx context.Context, urls []string, create relayset.SenderFactory) (Relays, error) {
			value, err := relayset.NewSender(ctx, urls, create)
			if value == nil {
				return nil, err
			}
			return nativeRelays{value}, err
		}
	}
	if d.Relay == nil {
		d.Relay = func(config relayset.SenderLifecycleConfig) (Relay, error) { return relayset.NewSenderLifecycle(config) }
	}
	if d.Peers == nil {
		d.Peers = func(config nativeconnectivity.SenderConfig) (Peers, error) {
			value, err := nativeconnectivity.NewSender(config)
			if value == nil {
				return nil, err
			}
			return nativePeers{value}, err
		}
	}
	if d.PollNetwork == nil {
		d.PollNetwork = wakeOnNetworkChange
	}
	return d
}

type nativeRelays struct{ *relayset.Sender }

func (relays nativeRelays) Accept(ctx context.Context) (protocolsession.FrameChannel, error) {
	channel, err := relays.Sender.Accept(ctx)
	if channel == nil {
		return nil, err
	}
	return channel, err
}

type nativePeers struct{ *v2peer.Factory }

func (peers nativePeers) Close(ctx context.Context) error {
	if peers.NativeConnectivity() == nil {
		return nil
	}
	return peers.NativeConnectivity().Close(ctx)
}
