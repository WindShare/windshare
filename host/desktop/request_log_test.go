package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
	"github.com/windshare/windshare/engine/supershare"
	"github.com/windshare/windshare/internal/diaglog"
)

func TestPreferenceRequestLogsUseOnlyDiagnosticFields(t *testing.T) {
	const relay = "wss://user:password@relay.example:8443/private?route=relay-token#relay-fragment"
	const frontend = "https://user:password@frontend.example/private?token=frontend-token#frontend-fragment"
	tests := []struct {
		name           string
		edit           relayconfig.PreferenceEdit
		action         string
		relayOrigin    string
		frontendOrigin string
	}{
		{"enable", relayconfig.PreferenceEdit{Action: "enable", Value: relay}, "enable", "wss://relay.example:8443", ""},
		{"disable", relayconfig.PreferenceEdit{Action: "disable", Value: relay}, "disable", "wss://relay.example:8443", ""},
		{"remove", relayconfig.PreferenceEdit{Action: "remove", Value: relay}, "remove", "wss://relay.example:8443", ""},
		{"frontend", relayconfig.PreferenceEdit{Action: "frontend", Value: frontend}, "frontend", "", "https://frontend.example"},
		{"unicode frontend", relayconfig.PreferenceEdit{Action: "frontend", Value: "https://user:password@文件.EXAMPLE:443/private?token=t#frag"}, "frontend", "", "https://xn--5nqy36c.example"},
		{"invalid address", relayconfig.PreferenceEdit{Action: "frontend", Value: "private text"}, "frontend", "", ""},
		{"restore default", relayconfig.PreferenceEdit{Action: "frontend"}, "frontend", "", ""},
		{"mode", relayconfig.PreferenceEdit{Action: "mode", Value: "selected"}, "mode", "", ""},
		{"community nodes", relayconfig.PreferenceEdit{Action: "community_nodes", Value: "off"}, "community_nodes", "", ""},
		{"non-canonical community action", relayconfig.PreferenceEdit{Action: "community", Value: "on"}, "", "", ""},
		{"unknown action", relayconfig.PreferenceEdit{Action: "private text", Value: relay}, "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logged requestResultLog
			a := Application{deps: dependencies{log: func(_ string, fields any) {
				logged = fields.(requestResultLog)
			}}}
			a.logRequestResult(Request{
				ID: "request-id", Command: "configure", OperationID: "share-id",
				Setup: &SetupInput{ID: "setup-id", Preference: &tt.edit},
			}, nil)
			want := requestResultLog{
				RequestID: "request-id", Command: "configure", OperationID: "share-id", SetupID: "setup-id",
				Action: tt.action, RelayOrigin: tt.relayOrigin, FrontendOrigin: tt.frontendOrigin, Accepted: true,
			}
			if logged != want {
				t.Fatalf("log fields = %+v, want %+v", logged, want)
			}
		})
	}
}

func TestControlLogsExcludeCredentialsFromAcceptedAndRejectedRequests(t *testing.T) {
	const key = "relay-key-fixture"
	const relay = "https://user:password-fixture@relay.example:8443/private-path?token=query-fixture#fragment-fixture"
	directory := t.TempDir()
	log, err := diaglog.OpenRotating(directory, "session")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	a, _, _ := fixture(t)
	a.deps.log = log.Record
	a.deps.setup = func(_ context.Context, setup SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		if setup.AccessKey != key || setup.RelayURL != relay {
			t.Error("setup workflow did not receive its original input")
		}
		return SetupResult{RelayURL: setup.RelayURL}, errors.New("setup rejected access key " + setup.AccessKey)
	}
	setup := SetupInput{ID: "relay-setup", RelayURL: relay, RelayOperation: relaysetup.AddProfile, AccessKey: key, FrontURL: "invalid frontend"}
	reply := a.execute(Request{ID: "invalid-setup", Command: "configure", Setup: &setup})
	if reply.Error == nil {
		t.Fatal("invalid frontend was accepted")
	}
	setup.FrontURL = ""
	reply = a.execute(Request{ID: "accepted-setup", Command: "configure", Setup: &setup})
	if reply.Error != nil {
		t.Fatalf("setup was not accepted: %v", reply.Error)
	}
	const password = "account-password-fixture"
	reply = a.execute(Request{ID: "account-login", Command: "account", OperationID: "account-operation",
		Account: &AccountInput{Action: "login", Username: "user", Password: password}})
	if reply.Error == nil {
		t.Fatal("account operation was accepted without an account service")
	}
	const redeemCode = "WS-REDEEM-SECRET-FIXTURE"
	const redeemKey = "0123456789abcdef0123456789abcdef"
	a.deps.redemption = redeemFunc(func(_ context.Context, code, idempotencyKey string) (supershare.Plan, error) {
		if code != redeemCode || idempotencyKey != redeemKey {
			t.Error("redemption workflow did not receive its original input")
		}
		return supershare.Month, nil
	})
	reply = a.execute(Request{ID: "redeem-invalid", Command: "redeem_supershare_code", OperationID: "supershare:0",
		SuperShare: &SuperShareInput{Code: redeemCode, IdempotencyKey: redeemKey}})
	if reply.Error == nil {
		t.Fatal("invalid SuperShare operation ID was accepted")
	}
	reply = a.execute(Request{ID: "redeem-accepted", Command: "redeem_supershare_code", OperationID: "supershare:1",
		SuperShare: &SuperShareInput{Code: redeemCode, IdempotencyKey: redeemKey}})
	if reply.Error != nil {
		t.Fatalf("SuperShare redemption was not accepted: %v", reply.Error)
	}
	a.work.Wait()
	a.logShareState(Share{
		OperationID: "share-fixture", URL: "https://example.test/s/sample#share-key-fixture",
		BackupURL: "https://backup.example/s/sample#backup-key-fixture",
		Selection: &Selection{Root: &SelectedRoot{Name: "private-file-fixture"}}, State: Sharing,
		Error: &Failure{
			Code:       "startup_failed",
			EngineCode: "selection_collision",
			Message:    "private-error-message-fixture",
			SourcePath: `C:\Users\secret\private-source-fixture.docx`,
			SelectionCollision: &engine.SelectionCollision{
				FirstPath:  `C:\Users\secret\collision-first-fixture.txt`,
				SecondPath: `D:\Users\secret\collision-second-fixture.txt`,
			},
		},
		Omissions: &SourceOmissions{
			Count: 4,
			Examples: []SourceOmission{
				{Name: "private-contracts-fixture", Reason: "access_denied"},
				{Name: "private-report-fixture", ParentHint: "private-path-hint-fixture", Reason: "path_too_long"},
				{Name: "private-omitted-fixture.docx", ParentHint: "private-parent-fixture", Reason: "name_collision", ConflictingNames: []string{"private-conflict-fixture"}, MemberCount: 2, ConflictKind: "case_fold"},
			},
		},
	})
	a.logShareState(Share{
		OperationID: "share-invalid-name", State: Finished,
		Error: &Failure{
			Code:       "startup_failed",
			EngineCode: "source_invalid_name",
			Message:    "private-invalid-name-message-fixture",
			SourcePath: `C:\Users\secret\private-invalid-name-fixture` + "\u200b.pdf",
			SourceInvalidName: &SourceInvalidName{
				Reason:    "control_or_format",
				CodePoint: "U+200B",
			},
		},
	})
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(directory, "host-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one host log file, got %v (%v)", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	for _, secret := range []string{
		key, password, redeemCode, redeemKey, "password-fixture", "private-path", "query-fixture", "fragment-fixture",
		"share-key-fixture", "backup-key-fixture", "private-file-fixture",
		"private-error-message-fixture", "private-source-fixture",
		"private-invalid-name-message-fixture", "private-invalid-name-fixture",
		"collision-first-fixture", "collision-second-fixture",
		"private-contracts-fixture", "private-report-fixture", "private-path-hint-fixture",
		"private-omitted-fixture", "private-conflict-fixture", "private-parent-fixture",
	} {
		if strings.Contains(body, secret) {
			t.Fatalf("log contains credential-bearing input %q", secret)
		}
	}
	for _, fields := range [][]string{
		{`"event":"host.request_result"`, `"request_id":"invalid-setup"`, `"accepted":false`, `"error_code":"request_rejected"`},
		{`"event":"host.request_result"`, `"request_id":"accepted-setup"`, `"setup_id":"relay-setup"`, `"accepted":true`, `"relay_origin":"https://relay.example:8443"`},
		{`"event":"host.request_result"`, `"request_id":"account-login"`, `"operation_id":"account-operation"`, `"action":"login"`, `"accepted":false`, `"error_code":"account_not_configured"`},
		{`"event":"host.request_result"`, `"request_id":"redeem-invalid"`, `"command":"redeem_supershare_code"`, `"operation_id":"supershare:0"`, `"accepted":false`, `"error_code":"request_rejected"`},
		{`"event":"host.request_result"`, `"request_id":"redeem-accepted"`, `"command":"redeem_supershare_code"`, `"operation_id":"supershare:1"`, `"accepted":true`},
		{`"event":"host.supershare_redeem_completed"`, `"operation_id":"supershare:1"`, `"state":"succeeded"`, `"plan":"month"`},
		{`"event":"host.setup_completed"`, `"setup_id":"relay-setup"`, `"state":"failed"`, `"error_code":"setup_failed"`},
		{`"event":"host.share_state"`, `"operation_id":"share-fixture"`, `"state":"sharing"`, `"engine_error_code":"selection_collision"`, `"omitted_count":4`},
		{`"event":"host.share_state"`, `"operation_id":"share-invalid-name"`, `"state":"finished"`, `"engine_error_code":"source_invalid_name"`, `"invalid_name_reason":"control_or_format"`, `"invalid_name_code_point":"U+200B"`},
	} {
		found := false
		for line := range strings.SplitSeq(body, "\n") {
			matches := true
			for _, field := range fields {
				matches = matches && strings.Contains(line, field)
			}
			found = found || matches
		}
		if !found {
			t.Fatalf("no log event has fields %v:\n%s", fields, body)
		}
	}
}

func TestSetupResultLogsDistinguishStepFromProgress(t *testing.T) {
	for _, tc := range []struct {
		name, step, progress string
		err                  error
	}{
		{"installed", "installing", "installed", nil},
		{"installation interrupted", "installing", "temporarily_unavailable", context.DeadlineExceeded},
		{"approval expired", "awaiting_approval", "expired", relaysetup.ErrExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := fixture(t)
			var result map[string]any
			a.deps.log = func(event string, fields any) {
				if event == "host.setup_completed" {
					result = fields.(map[string]any)
				}
			}
			a.deps.setup = func(_ context.Context, input SetupInput, report func(relaysetup.Progress)) (SetupResult, error) {
				report(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{UserCode: "private-code"}})
				if tc.step == "installing" {
					report(relaysetup.Progress{Stage: relaysetup.StageInstalling})
				}
				before := a.snapshot().Revision
				report(relaysetup.Progress{Stage: tc.progress})
				if a.snapshot().Revision != before {
					t.Error("diagnostic progress published another snapshot")
				}
				return SetupResult{RelayURL: input.RelayURL, RelaySaved: tc.err == nil}, tc.err
			}
			req := setupRequest()
			req.OperationID = ""
			if reply := a.execute(req); reply.Error != nil {
				t.Fatal(reply.Error)
			}
			a.work.Wait()
			if result["last_step"] != tc.step || result["last_progress"] != tc.progress {
				t.Fatalf("setup log = %v, want step %q and progress %q", result, tc.step, tc.progress)
			}
			if data, err := json.Marshal(result); err != nil || strings.Contains(string(data), "private-code") {
				t.Fatalf("invalid or sensitive setup diagnostics: %s (%v)", data, err)
			}
			if a.snapshot().Setup.Step != (SetupStep{}) {
				t.Fatal("terminal setup retained a live step")
			}
		})
	}
}

func TestSetupLogProgressIsScopedToTheAttempt(t *testing.T) {
	a, _, _ := fixture(t)
	var result map[string]any
	a.deps.log = func(event string, fields any) {
		if event == "host.setup_cancelled" || event == "host.setup_completed" {
			result = fields.(map[string]any)
		}
	}
	for _, tc := range []struct {
		id, command, state, step string
		progress                 any
	}{
		{"setup:1", "cancel_setup", "cancelled", "awaiting_approval", "authorization_pending"},
		{"setup:2", "", "finished", "discovering", nil},
		{"setup:3", "guest_setup", "finished", "guest", nil},
	} {
		a.deps.setup = func(ctx context.Context, input SetupInput, report func(relaysetup.Progress)) (SetupResult, error) {
			if tc.command == "" {
				return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
			}
			report(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{ConnectAsGuest: func() bool { return true }}})
			report(relaysetup.Progress{Stage: "authorization_pending"})
			if reply := a.execute(Request{Command: tc.command, SetupID: input.ID}); reply.Error != nil {
				t.Error(reply.Error)
			}
			// A late poll from the interrupted owner must not replace the accepted progress.
			report(relaysetup.Progress{Stage: "expired"})
			return SetupResult{RelayURL: input.RelayURL, RelaySaved: ctx.Err() == nil}, ctx.Err()
		}
		req := setupRequest()
		req.OperationID, req.Setup.ID = "", tc.id
		if reply := a.execute(req); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		a.work.Wait()
		if result["setup_id"] != tc.id || result["state"] != tc.state || result["last_step"] != tc.step || result["last_progress"] != tc.progress {
			t.Fatalf("unexpected log for %s: %v", tc.id, result)
		}
	}
}
