package platformsetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const maxPolicyOutput = 4 << 20
const processWaitDelay = time.Second

type windowsPlatform struct {
	run        func(context.Context, string) ([]byte, error)
	isElevated func() bool
}

func nativePlatform() windowsPlatform {
	return windowsPlatform{run: runPowerShell, isElevated: func() bool { return windows.GetCurrentProcessToken().IsElevated() }}
}

func (platform windowsPlatform) Inspect(ctx context.Context, executable string) (Snapshot, error) {
	executable, err := longInstallationPath(executable)
	if err != nil {
		return Snapshot{}, err
	}
	output, err := platform.run(ctx, executableBinding(executable)+inspectScript)
	if err != nil {
		return Snapshot{}, err
	}
	var snapshot Snapshot
	if err := json.Unmarshal(output, &snapshot); err != nil {
		return Snapshot{}, fmt.Errorf("decode current firewall policy: %w", err)
	}
	if snapshot.Networks == nil || snapshot.Profiles == nil || snapshot.Rules == nil {
		return Snapshot{}, errors.New("incomplete Windows firewall snapshot")
	}
	return snapshot, nil
}

func (platform windowsPlatform) Apply(ctx context.Context, executable string, action RuleAction, allowElevation bool) Operation {
	if err := ctx.Err(); err != nil {
		return Operation{State: OperationFailed, Detail: err.Error()}
	}
	executable, err := longInstallationPath(executable)
	if err != nil {
		return Operation{State: OperationFailed, Detail: err.Error()}
	}
	script := ruleScript(executable, action)
	if script == "" {
		return Operation{State: OperationFailed, Detail: "invalid rule operation"}
	}
	if !platform.isElevated() {
		if !allowElevation {
			return Operation{State: PermissionRequired, Detail: "run wind setup network from an administrator terminal"}
		}
		// Only the bounded rule writer acquires administrator authority. It neither
		// starts a transfer engine nor reads or writes the user's preferences.
		script = elevatedRuleScript(script)
	}
	output, err := platform.run(ctx, script)
	var result struct {
		Code    *int
		Changed *bool
		Detail  string
	}
	if decodeErr := json.Unmarshal(output, &result); decodeErr != nil || result.Code == nil {
		// A lost reply doesn't undo a write. The CLI still inspects live policy
		// but must leave the user's previous setup choice intact.
		switch {
		case err != nil:
			return Operation{State: OperationUnknown, Detail: err.Error()}
		case decodeErr != nil:
			return Operation{State: OperationUnknown, Detail: decodeErr.Error()}
		case result.Detail == "":
			result.Detail = "missing firewall rule operation result"
		}
		return Operation{State: OperationUnknown, Detail: result.Detail}
	}
	if *result.Code != 0 && result.Changed != nil && *result.Changed {
		return Operation{State: RulesPartial, Detail: result.Detail}
	}
	switch *result.Code {
	case 0:
		if err != nil {
			return Operation{State: OperationUnknown, Detail: err.Error()}
		}
		if result.Changed == nil {
			return Operation{State: OperationUnknown, Detail: "missing firewall change result"}
		}
		if !*result.Changed {
			return Operation{State: RulesUnchanged}
		}
		state := RulesApplied
		if action == RemoveRules {
			state = RulesRemoved
		}
		return Operation{State: state}
	case 1223:
		return Operation{State: AuthorizationDeclined, Detail: "Windows authorization was cancelled; setup preference was not changed"}
	case 5:
		return Operation{State: PermissionRequired, Detail: "Windows denied permission to manage firewall rules"}
	case 10:
		return Operation{State: OperationFailed, Detail: "a WindShare rule name belongs to another owner or executable"}
	default:
		return Operation{State: OperationFailed, Detail: result.Detail}
	}
}

func runPowerShell(ctx context.Context, script string) ([]byte, error) {
	directory, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, filepath.Join(directory, "WindowsPowerShell", "v1.0", "powershell.exe"),
		"-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShell(script))
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	command.WaitDelay = processWaitDelay
	var output, stderr limitedOutput
	command.Stdout, command.Stderr = &output, &stderr
	err = command.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		err = fmt.Errorf("read/apply Windows firewall policy: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return bytes.TrimPrefix(output.Bytes(), []byte{0xef, 0xbb, 0xbf}), err
}

type limitedOutput struct{ bytes.Buffer }

func (buffer *limitedOutput) Write(data []byte) (int, error) {
	if buffer.Len()+len(data) > maxPolicyOutput {
		return 0, errors.New("firewall policy output exceeds limit")
	}
	return buffer.Buffer.Write(data)
}
