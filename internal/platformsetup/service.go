package platformsetup

import (
	"context"
	"errors"
	"time"
)

const CheckTimeout = 8 * time.Second

var ErrUnsupported = errors.New("network setup is unsupported on this platform")

type RuleAction uint8

const (
	AddMissingRules RuleAction = iota + 1
	RestoreRules
	RemoveRules
)

type OperationState string

const (
	RulesApplied          OperationState = "applied"
	RulesRemoved          OperationState = "removed"
	RulesUnchanged        OperationState = "unchanged"
	RulesPartial          OperationState = "partial"
	OperationUnknown      OperationState = "unknown"
	AuthorizationDeclined OperationState = "authorization-declined"
	PermissionRequired    OperationState = "permission-required"
	OperationFailed       OperationState = "failed"
	OperationUnsupported  OperationState = "unsupported"
)

type Operation struct {
	State  OperationState `json:"state"`
	Detail string         `json:"detail,omitempty"`
}

func (operation Operation) Succeeded() bool {
	return operation.State == RulesApplied || operation.State == RulesRemoved || operation.State == RulesUnchanged
}

type Platform interface {
	Inspect(context.Context, string) (Snapshot, error)
	Apply(context.Context, string, RuleAction, bool) Operation
}

type Preferences interface {
	Load() (Preference, error)
	Save(Preference) error
}

type Service struct {
	Platform    Platform
	Preferences Preferences
	Executable  func() (string, error) // Canonical installation path used by rule ownership.
}

type Report struct {
	Executable      string
	Preference      Preference
	PreferenceError string
	InspectionError string
	Findings        []Finding
}

func (report Report) SuggestSetup() bool {
	for _, finding := range report.Findings {
		if finding.SuggestSetup() {
			return true
		}
	}
	return false
}

func New() *Service {
	return &Service{Platform: nativePlatform(), Preferences: FilePreferences{}, Executable: installationExecutable}
}

// InspectRules is the optional executable-specific part of network diagnostics.
// Hosts without executable rules have no installation preference to interpret.
func (service *Service) InspectRules(ctx context.Context) *Report {
	executable, err := service.Executable()
	if errors.Is(err, ErrUnsupported) {
		return nil
	}
	report := service.inspect(ctx, executable, err)
	return &report
}

func (service *Service) Check(ctx context.Context) Report {
	executable, err := service.Executable()
	return service.inspect(ctx, executable, err)
}

func (service *Service) inspect(ctx context.Context, executable string, err error) Report {
	ctx, cancel := context.WithTimeout(ctx, CheckTimeout)
	defer cancel()
	report := Report{}
	preference, prefErr := service.Preferences.Load()
	report.Preference = preference
	if prefErr != nil {
		report.PreferenceError = prefErr.Error()
	}
	report.Executable = executable
	if err == nil {
		var snapshot Snapshot
		snapshot, err = service.Platform.Inspect(ctx, executable)
		if err == nil {
			report.Findings = Evaluate(snapshot)
			return report
		}
	}
	reason := ReadFailed
	if errors.Is(err, ErrUnsupported) {
		reason = UnsupportedPlatform
	}
	report.InspectionError, report.Findings = err.Error(), unknownFindings(reason)
	return report
}

func (service *Service) Skip() error { return service.Preferences.Save(Preference{Choice: Skip}) }

// SupportsSetup reports whether Setup can apply host firewall rules for this
// installation. Non-Windows hosts return false through ErrUnsupported.
func (service *Service) SupportsSetup() bool {
	executable := service.Executable
	if executable == nil {
		executable = installationExecutable
	}
	_, err := executable()
	return !errors.Is(err, ErrUnsupported)
}

// Explicit setup always inspects current executable rules, even after a failed
// operation. A successful write records installation history, not reachability.
func (service *Service) Setup(ctx context.Context, action RuleAction, allowElevation bool) (Operation, Report) {
	executable, err := service.Executable()
	if err != nil {
		// Executable() is the first platform gate. Keep its unsupported signal so
		// JSON and human setup output match Check/Startup instead of looking like
		// a failed rule write.
		state := OperationFailed
		if errors.Is(err, ErrUnsupported) {
			state = OperationUnsupported
		}
		return Operation{State: state, Detail: err.Error()}, service.Check(ctx)
	}
	operation := service.Platform.Apply(ctx, executable, action, allowElevation)
	var preferenceErr error
	if operation.Succeeded() {
		// Idempotent removal also clears a stale receipt. A partial write
		// must never replace the previous choice.
		switch action {
		case AddMissingRules, RestoreRules:
			preferenceErr = service.Preferences.Save(Preference{Choice: Configure, Executable: executable})
		case RemoveRules:
			preferenceErr = service.forgetInstallation(executable)
		}
	}
	report := service.Check(ctx)
	if preferenceErr != nil {
		report.PreferenceError = preferenceErr.Error()
	}
	return operation, report
}

func (service *Service) forgetInstallation(executable string) error {
	preference, err := service.Preferences.Load()
	if err != nil {
		return err
	}
	// Removing one installation must preserve a user's skip choice and a receipt
	// belonging to another installation.
	if preference.Choice == Configure && sameExecutable(preference.Executable, executable) {
		return service.Preferences.Save(Preference{})
	}
	return nil
}
