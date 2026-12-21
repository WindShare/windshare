// Package relaysetup implements discover, approve and install for native applications.
package relaysetup

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
)

type Operation string

const (
	AddProfile      Operation = "add"
	AuthorizeDevice Operation = "authorize_device"
)

var (
	ErrDenied            = errors.New("relay access was refused. Check device approval in the relay console")
	ErrExpired           = errors.New("relay enrollment expired; start setup again")
	ErrRevocationPending = errors.New("setup cancelled locally, credential revocation still pending")
	ErrPendingSetup      = errors.New("a pairing for this relay is pending; finish or cancel it first")
	ErrNoPendingSetup    = errors.New("no relay setup is pending; nothing was cancelled")
	ErrDamagedSetup      = errors.New("cannot verify a damaged pairing record. Check the relay console and revoke any unused device credentials")
	ErrSetupRunning      = errors.New("relay setup is already running; finish or cancel it first")
	ErrSettingsChanged   = errors.New("sharing settings changed during relay setup")
	ErrSetupSuperseded   = errors.New("relay setup was completed, cancelled or replaced")
)

// The recovery for ErrSettingsChanged depends on whether a pending record
// exists: before one is saved there is nothing to cancel, and once one is saved
// it must be retired before replacing that same relay identity.
var (
	errSettingsChangedBeforePending = fmt.Errorf("%w; start again", ErrSettingsChanged)
	errSettingsChangedWhilePending  = fmt.Errorf("%w; cancel this setup and start again", ErrSettingsChanged)
	errFinishedBeforeCancel         = fmt.Errorf("relay setup finished before it could be cancelled; %w", ErrNoPendingSetup)
)

type Store interface {
	Load() (Snapshot, error)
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
type Request struct {
	TrustedConsoleOrigin string
	ConfirmConsole       ConfirmConsole
	Anonymous            bool
	URL, DeviceName      string
	AccessKey            string
	Operation            Operation
	// A key import may replace only the exact pairing the caller chose to abandon.
	Replacement KeyReplacement
}
type Result struct {
	// Pairing identifies the acquisition held by this run, including a
	// previous acquisition retained across a rejected key replacement.
	Pairing PairingReceipt
	// Report skipped files separately from the requested relay's outcome.
	IsolatedRecords                  []RecordIssue
	RevocationPending                bool
	RelayURL, CredentialID, FrontURL string
	ActiveRelays                     []string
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

type ApprovalSource string

const (
	ApprovalNew     ApprovalSource = "new"
	ApprovalResumed ApprovalSource = "resumed"
	StageInstalling                = "installing"
)

// DeviceApproval is a user decision, independent of polling and transport
// progress. Each client owns the gesture that may launch a browser.
type DeviceApproval struct {
	Source          ApprovalSource `json:"source"`
	VerificationURL string         `json:"verification_url"`
	UserCode        string         `json:"user_code"`
	GuestAvailable  bool           `json:"guest_available"`
	ServiceLogin    *ServiceLogin  `json:"service_login,omitempty"`
}

func (Progress) EngineEvent() {}

type Service struct {
	workflow
	mu         sync.Mutex
	active     *activity
	cancelling bool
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
func (service *Service) Run(ctx context.Context, request Request, progress func(Progress)) (result Result, resultErr error) {
	if request.TrustedConsoleOrigin != "" {
		origin, err := ParseConsoleOrigin(request.TrustedConsoleOrigin)
		if err != nil || request.Anonymous || request.AccessKey != "" {
			return Result{}, errInvalidConsoleGrant
		}
		request.TrustedConsoleOrigin = origin
	}
	if err := validateSetupRequest(request); err != nil {
		return Result{}, err
	}
	ctx, finish, err := service.begin(ctx, request.URL)
	if err != nil {
		return Result{}, err
	}
	defer func() { finish(resultErr == nil) }()
	if service.dependencies.Store == nil {
		return Result{}, errors.New("relay configuration storage is unavailable")
	}
	store := &recoveryStore{Store: service.dependencies.Store, url: request.URL,
		recovery: Recovery{Action: RecoveryUnknown, RelayURL: request.URL}}
	dependencies := service.dependencies
	dependencies.Store = store
	run := workflow{dependencies: dependencies}
	result, resultErr = run.execute(ctx, request, progress)
	result.IsolatedRecords = store.isolated
	if resultErr != nil && request.Replacement.target.OperationID != "" {
		result.Pairing = request.Replacement.OwnedReceipt()
	}
	service.logIsolated(store.isolated, result.Pairing.OperationID)
	if resultErr != nil {
		failure, ok := errors.AsType[*SetupError](resultErr)
		if !ok {
			failure = &SetupError{Recovery: store.outcome(result.Pairing, request.Replacement), cause: resultErr}
		}
		recovery := failure.Recovery
		logFailure(service.dependencies.Log, "relay_setup_failed", resultErr,
			"operation", request.Operation, "operation_id", recovery.OperationID, "resume_count", recovery.ResumeCount,
			"relay_url", recovery.RelayURL, "recovery", recovery.Action,
			"settings_changed", recovery.SettingsChanged,
			"suggest_access_key", failure.SuggestAccessKey(), "reason", resultErr)
		resultErr = failure
	}
	return result, resultErr
}
