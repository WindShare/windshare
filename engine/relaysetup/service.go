// Package relaysetup implements discover, approve and install for native applications.
package relaysetup

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/networkendpoint"
)

type Operation string

const (
	AddProfile      Operation = "add"
	AuthorizeDevice Operation = "authorize_device"
)

var (
	ErrDenied                  = errors.New("relay access was refused. Check device approval in the relay console")
	ErrExpired                 = errors.New("relay enrollment expired; start setup again")
	ErrCancellationUnconfirmed = errors.New("could not confirm local cancellation. Check relay settings before retrying")
	ErrRevocationPending       = errors.New("remote credential revocation could not be confirmed")
	ErrDamagedRecord           = errors.New("some relay records are unreadable. Check your relay consoles for unused device credentials")
	ErrInstallationPending     = errors.New("a device key is awaiting installation for this relay")
	ErrNoPendingSetup          = errors.New("no interrupted relay installation to cancel")
	ErrSetupRunning            = errors.New("relay setup is already running; finish or cancel it first")
	ErrSettingsChanged         = errors.New("sharing settings changed during relay setup. Start again")
	ErrSetupSuperseded         = errors.New("relay setup was completed, cancelled or replaced")
)

type Store interface {
	Load() (Snapshot, error)
	PairingRevision(context.Context, string) (PairingRevision, error)
	WithRevocation(context.Context, string, func() error) error
	Update(context.Context, func(*Snapshot) error) (Snapshot, error)
}

type Dependencies struct {
	Store       Store
	Network     Network
	LookupIP    func(context.Context, string, string) ([]netip.Addr, error)
	Now         func() time.Time
	Random      io.Reader
	Wait        func(context.Context, time.Duration) error
	Log         *slog.Logger
	Diagnostics diagnostics.Sink
}

// RevocationWork is a single batch of already retired credentials. A live
// application can own it through shutdown independently of the pairing task.
type RevocationWork func(context.Context) RevocationStatus

type Request struct {
	// Each batch belongs to the application lifetime. A pairing may first
	// release old slots and later retire its own interrupted installation.
	StartRevocations     func(RevocationWork)
	Installation         InstallationDecision
	TrustedConsoleOrigin string
	ConfirmConsole       ConfirmConsole
	Anonymous            bool
	URL, DeviceName      string
	AccessKey            string
	Operation            Operation
}

// RevocationStatus distinguishes an unstarted retry from a batch already
// owned by the application or deferred for an explicit user retry.
type RevocationStatus uint8

const (
	RevocationClear RevocationStatus = iota
	RevocationDue
	RevocationRunning
	RevocationDeferred
)

type Result struct {
	activationAttempt                string
	RelayURL, CredentialID, FrontURL string
	ActiveRelays                     []string
	ReservedSlots                    int
	Revocations                      RevocationStatus
	RevocationRefs                   []RevocationRef
	Enabled, ConfiguredOnly          bool
	ConsoleURL, OfferedFrontend      string
}

// PollingChange is independent of approval and service login updates. Only
// transitions need to reach the user, even during a long outage.
type PollingChange string

const (
	PollRetrying  PollingChange = "retrying"
	PollRecovered PollingChange = "recovered"
)

// ApprovalLimit describes the last failed browser approval. The same code
// remains valid, including when the node owner can still approve it directly.
type ApprovalLimit string

const (
	ApprovalNodeFull    ApprovalLimit = "node"
	ApprovalAccountFull ApprovalLimit = "account"
)

type Progress struct {
	// ApprovalLimitNotice reports the first limit in each polling run and any
	// changes. An empty value means no update, so keep the last limit while waiting.
	ApprovalLimitNotice              ApprovalLimit
	PollingChange                    PollingChange
	Stage, OperationID, EnrollmentID string
	Approval                         *DeviceApproval
	RetryAfter                       time.Duration
}

const StageInstalling = "installing"

// DeviceApproval is a user decision, independent of polling and transport
// progress. Each client owns the gesture that may launch a browser.
type DeviceApproval struct {
	VerificationURL string `json:"verification_url"`
	UserCode        string `json:"user_code"`
	// Choosing guest interrupts only this browser approval. A late choice
	// returns false once a credential owns the installation.
	ConnectAsGuest func() bool   `json:"-"`
	ServiceLogin   *ServiceLogin `json:"service_login,omitempty"`
}

func (Progress) EngineEvent() {}

type Service struct {
	dependencies Dependencies
	active       atomic.Bool
	revoking     sync.Map // revocation → *revocationAttempt
}

const requestTimeout = 20 * time.Second

func New(dependencies Dependencies) *Service {
	dependencies.initNetwork()
	if dependencies.Now == nil {
		dependencies.Now = time.Now
	}
	if dependencies.Random == nil {
		dependencies.Random = rand.Reader
	}
	if dependencies.Wait == nil {
		dependencies.Wait = wait
	}
	if dependencies.Log == nil {
		dependencies.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{dependencies: dependencies}
}

func wait(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Run is the standalone workflow. A short-lived caller can settle outstanding
// revocations before it exits. A live host can publish Commit immediately.
func (service *Service) Run(ctx context.Context, request Request, progress func(Progress)) (Result, error) {
	result, err := service.Commit(ctx, request, progress)
	if err == nil && result.Revocations == RevocationDue {
		result.RevocationRefs, _ = service.retryRevocations(ctx, result.RevocationRefs, request)
		result.Revocations = revocationOutcome(result.RevocationRefs)
	}
	return result, err
}

func (service *Service) Commit(ctx context.Context, request Request, progress func(Progress)) (result Result, resultErr error) {
	if request.TrustedConsoleOrigin != "" {
		origin, err := ParseConsoleOrigin(request.TrustedConsoleOrigin)
		if err != nil || request.Anonymous || request.AccessKey != "" || request.Installation.Action == AbandonInstallation {
			return Result{}, errInvalidConsoleGrant
		}
		request.TrustedConsoleOrigin = origin
	}
	if err := validateSetupRequest(request); err != nil {
		return Result{}, err
	}
	if !service.active.CompareAndSwap(false, true) {
		return Result{}, ErrSetupRunning
	}
	defer service.active.Store(false)
	if service.dependencies.Store == nil {
		return Result{}, errors.New("relay configuration storage is unavailable")
	}
	result, resultErr = service.execute(ctx, request, progress)
	if resultErr == nil && result.Revocations == RevocationDue && request.StartRevocations != nil {
		// A later pairing can retire a different key before the host starts
		// this worker. Only the receipts at commit belong to this setup.
		refs := result.RevocationRefs
		result.Revocations, result.RevocationRefs = RevocationRunning, nil
		policy := Request{TrustedConsoleOrigin: request.TrustedConsoleOrigin}
		request.StartRevocations(func(lifetime context.Context) RevocationStatus {
			deferred, _ := service.retryRevocations(lifetime, refs, policy)
			return revocationOutcome(deferred)
		})
	}
	if resultErr != nil {
		logFailure(service.dependencies.Log, "relay_setup_failed", resultErr,
			"operation", request.Operation, "relay_url", networkendpoint.DisplayRelayAddress(request.URL),
			"suggest_access_key", SuggestAccessKey(resultErr), "reason", resultErr)
	}
	return result, resultErr
}

// SuggestAccessKey offers a route around an unavailable console. Direct
// connectivity failures to the relay itself still need a network fix.
func SuggestAccessKey(err error) bool {
	if errors.Is(err, ErrRevocationPending) || errors.Is(err, ErrCancellationUnconfirmed) {
		return false
	}
	if errors.Is(err, ErrPublicAddress) || errors.Is(err, ErrDenied) {
		return true
	}
	if transport, ok := errors.AsType[*transportError](err); ok {
		return transport.method == http.MethodPost || transport.route == routeProxy
	}
	return ConnectionProblemOf(err).IsProxy()
}
