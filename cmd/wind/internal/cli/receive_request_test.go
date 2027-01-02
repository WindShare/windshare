package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"

	"github.com/windshare/windshare/engine"
)

func TestReceiveCommandsKeepSeparateAdmissionContracts(t *testing.T) {
	capability := newSemanticCapability(t)
	encoded, err := capability.URL("https://relay.example")
	if err != nil {
		t.Fatal(err)
	}
	const operation = "31313131313131313131313131313131"
	for _, test := range []struct {
		name              string
		command           receiveCommand
		options           []string
		outcome           requestParseOutcome
		admission         engine.ReceiveOutputAdmission
		selectedOperation bool
	}{
		{"get defaults", receiveGet, nil, requestParseReady, engine.ReceiveCreateOrResume, false},
		{"retry defaults", receiveResumeRetry, nil, requestParseReady, engine.ReceiveResumeExisting, false},
		{"redownload", receiveGet, []string{"--redownload"}, requestParseReady, engine.ReceiveRedownload, false},
		{"selected retry", receiveResumeRetry, []string{"--operation", operation}, requestParseReady, engine.ReceiveResumeExisting, true},
		{"get cannot select operation", receiveGet, []string{"--operation", operation}, requestParseUsageFailure, 0, false},
		{"retry cannot redownload", receiveResumeRetry, []string{"--redownload"}, requestParseUsageFailure, 0, false},
		{"explicit file restart", receiveResumeRetry, []string{"--operation", operation, "--restart-file", strings.Repeat("ab", 32)}, requestParseReady, engine.ReceiveResumeExisting, true},
		{"file restart without operation", receiveResumeRetry, []string{"--restart-file", strings.Repeat("ab", 32)}, requestParseUsageFailure, 0, false},
		{"file restart rejects paths", receiveResumeRetry, []string{"--operation", operation, "--restart-file", "../sample.part"}, requestParseUsageFailure, 0, false},
		{"invalid operation", receiveResumeRetry, []string{"--operation", "invalid"}, requestParseUsageFailure, 0, false},
		{"empty destination", receiveResumeRetry, []string{"-o", ""}, requestParseUsageFailure, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := &App{Stderr: &bytes.Buffer{}}
			request, outcome := app.parseReceiveRequest(context.Background(), test.command, append([]string{encoded}, test.options...))
			if outcome != test.outcome {
				t.Fatalf("parse=%v want=%v", outcome, test.outcome)
			}
			if outcome == requestParseReady && (request.admission != test.admission ||
				request.outDir != defaultReceiveOutputDirectory || request.operationID.IsZero() == test.selectedOperation) {
				t.Fatalf("command changed admission semantics: %+v", request)
			}
		})
	}
}

func TestReceiveCommandsNormalizeEquivalentCatalogSelections(t *testing.T) {
	capability := newSemanticCapability(t)
	encoded, err := capability.URL("https://relay.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []receiveCommand{receiveGet, receiveResumeRetry} {
		t.Run(string(command), func(t *testing.T) {
			app := &App{Stderr: &bytes.Buffer{}}
			request, outcome := app.parseReceiveRequest(context.Background(), command, []string{
				encoded, "--only", "tree/", "--only", "cafe\u0301/",
				"--only", "tree", "--only", "caf\u00e9", "--only", " spaced ", "--only", ".wsresume-notes.txt",
			})
			want := []string{"tree", "caf\u00e9", " spaced ", ".wsresume-notes.txt"}
			wantTyped := []string{"tree/", "cafe\u0301/", " spaced ", ".wsresume-notes.txt"}
			if outcome != requestParseReady || !slices.Equal(request.selection.paths, want) ||
				!slices.Equal(request.selection.typed, wantTyped) {
				t.Fatalf("selection=%q typed=%q outcome=%d", request.selection.paths, request.selection.typed, outcome)
			}
			if _, err := transfer.NewPathSelectionRules(request.selection.paths); err != nil {
				t.Fatalf("CLI selection violated the core contract: %v", err)
			}
		})
	}
}

func TestInvalidReceiveSelectionReportsTheOptionBeforeRequestingAKey(t *testing.T) {
	capability := newSemanticCapability(t)
	bare, _, err := capability.SplitURL("https://relay.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "./tree", "../escape", "tree//file.bin", "/tree", "tree//", "tree\\file"} {
		for _, command := range []receiveCommand{receiveGet, receiveResumeRetry} {
			var stderr bytes.Buffer
			// No input stream or engine: invalid paths must stop at argument parsing.
			app := &App{Stderr: &stderr}
			_, outcome := app.parseReceiveRequest(context.Background(), command, []string{bare, "--only", path})
			if outcome != requestParseUsageFailure || !strings.Contains(stderr.String(), "--only") {
				t.Fatalf("path=%q outcome=%d diagnostic=%q", path, outcome, stderr.String())
			}
		}
	}
}

func TestReceiveSelectionBoundsApplyAfterDeduplication(t *testing.T) {
	paths := make([]string, transfer.MaxSelectionPathTargets+1)
	for i := range paths {
		paths[i] = fmt.Sprintf("file-%04d", i)
	}
	if _, err := normalizeReceiveSelection(paths); err == nil {
		t.Fatal("accepted too many distinct catalog paths")
	}
	paths[len(paths)-1] = paths[0] + "/"
	normalized, err := normalizeReceiveSelection(paths)
	if err != nil || len(normalized.paths) != transfer.MaxSelectionPathTargets {
		t.Fatalf("duplicate consumed a path slot: count=%d err=%v", len(normalized.paths), err)
	}
	prefix := strings.Repeat("a", catalog.MaxNameBytes) + "/" + strings.Repeat("b", catalog.MaxNameBytes) + "/"
	paths = paths[:0]
	for totalBytes := 0; totalBytes <= transfer.MaxSelectionPathTargetBytes; {
		path := fmt.Sprintf("%sfile-%04d", prefix, len(paths))
		paths = append(paths, path)
		totalBytes += len(path)
	}
	if _, err := normalizeReceiveSelection(paths); err == nil {
		t.Fatal("accepted catalog paths beyond the total byte limit")
	}
}

func TestReceiveRecoveryInputCannotChooseUnavailableActions(t *testing.T) {
	pause := engine.ReceivePause{Actions: []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit}}
	for _, input := range []string{"r", "retry", " RETRY ", "unknown"} {
		if action, allowed := parseReceiveRecoveryAction(pause, input); allowed {
			t.Fatalf("accepted unavailable action %d from %q", action, input)
		}
	}
	for input, expected := range map[string]engine.ReceiveRecoveryAction{
		"d": engine.ReceiveRecoveryDiscard, " discard ": engine.ReceiveRecoveryDiscard,
		"e": engine.ReceiveRecoveryExit, "EXIT": engine.ReceiveRecoveryExit, "": engine.ReceiveRecoveryExit,
	} {
		if action, allowed := parseReceiveRecoveryAction(pause, input); !allowed || action != expected {
			t.Fatalf("input=%q action=%d allowed=%t", input, action, allowed)
		}
	}
	pause.Actions = append(pause.Actions, engine.ReceiveRecoveryRetry)
	if action, allowed := parseReceiveRecoveryAction(pause, "retry"); !allowed || action != engine.ReceiveRecoveryRetry {
		t.Fatal("retry remained unavailable after the engine enabled it")
	}
}

func TestReceiveLinkDiagnosticsDistinguishKnownFailures(t *testing.T) {
	capability := newSemanticCapability(t)
	full, err := capability.URL("https://relay.example")
	if err != nil {
		t.Fatal(err)
	}
	bare, key, err := link.Split(full)
	if err != nil {
		t.Fatal(err)
	}
	conflicting := capability
	conflicting.ReadSecret = append([]byte(nil), capability.ReadSecret...)
	conflicting.ReadSecret[0] ^= 0xff
	otherKey, err := conflicting.KeyString()
	if err != nil {
		t.Fatal(err)
	}
	otherSharePublicKey := ed25519.NewKeyFromSeed(
		bytes.Repeat([]byte{0x24}, ed25519.SeedSize),
	).Public().(ed25519.PublicKey)
	otherShare, err := link.NewSenderAuthenticated(
		bytes.Repeat([]byte{0xa5}, link.ReadSecretBytes),
		otherSharePublicKey,
		[]string{"https://relay.example"},
	)
	if err != nil {
		t.Fatal(err)
	}
	otherShareFull, err := otherShare.URL("https://relay.example")
	if err != nil {
		t.Fatal(err)
	}
	_, otherShareKey, err := link.Split(otherShareFull)
	if err != nil {
		t.Fatal(err)
	}
	unsupportedPayload := make([]byte, 1+link.ReadSecretBytes+link.PKHashBytes)
	unsupportedPayload[0] = link.SuiteSenderAuthenticated + 1
	unsupportedKey := base64.RawURLEncoding.EncodeToString(unsupportedPayload)

	cases := []struct {
		name       string
		args       []string
		stdin      string
		prompted   bool
		diagnostic string
	}{
		{name: "malformed url", args: []string{"not-a-link"}, diagnostic: invalidCapabilityDiagnostic},
		{name: "malformed fragment in complete link stays link error", args: []string{bare + "#!!!"}, diagnostic: invalidCapabilityDiagnostic},
		{name: "ordinary anchor in complete link stays link error", args: []string{bare + "#home"}, diagnostic: invalidCapabilityDiagnostic},
		{name: "unrecognized suite in complete link stays link error", args: []string{bare + "#" + unsupportedKey}, diagnostic: invalidCapabilityDiagnostic},
		{name: "mismatched fragment in complete link stays link error", args: []string{bare + "#" + otherShareKey}, diagnostic: invalidCapabilityDiagnostic},
		{name: "corrupt fragment with valid --key blames link", args: []string{bare + "#!!!", "--key", key}, diagnostic: invalidCapabilityDiagnostic},
		{name: "conflicting --key", args: []string{full, "--key", otherKey}, diagnostic: conflictingCapabilityKeyDiagnostic},
		{name: "conflicting --key from another share", args: []string{full, "--key", otherShareKey}, diagnostic: conflictingCapabilityKeyDiagnostic},
		{name: "malformed --key", args: []string{bare, "--key", "!!!"}, diagnostic: invalidCapabilityKeyDiagnostic},
		{name: "plain word --key stays invalid key", args: []string{bare, "--key", "wrongkey"}, diagnostic: invalidCapabilityKeyDiagnostic},
		{name: "share id pasted as --key stays invalid key", args: []string{bare, "--key", capability.ShareID}, diagnostic: invalidCapabilityKeyDiagnostic},
		{name: "operation id pasted as --key stays invalid key", args: []string{bare, "--key", "31313131313131313131313131313131"}, diagnostic: invalidCapabilityKeyDiagnostic},
		{name: "unrecognized suite in --key stays invalid key", args: []string{bare, "--key", unsupportedKey}, diagnostic: invalidCapabilityKeyDiagnostic},
		{name: "malformed url pasted as --key stays invalid key", args: []string{bare, "--key", "https://bad-url"}, diagnostic: invalidCapabilityKeyDiagnostic},
		{name: "word entered at key prompt stays invalid key", args: []string{bare}, stdin: "quit\n", prompted: true, diagnostic: invalidCapabilityKeyDiagnostic},
		{name: "key for another share via --key reports mismatch", args: []string{bare, "--key", otherShareKey}, diagnostic: mismatchedCapabilityKeyDiagnostic},
		{name: "full link for another share via --key reports mismatch", args: []string{bare, "--key", otherShareFull}, diagnostic: mismatchedCapabilityKeyDiagnostic},
		{name: "key for another share at prompt reports mismatch", args: []string{bare}, stdin: otherShareKey + "\n", prompted: true, diagnostic: mismatchedCapabilityKeyDiagnostic},
		{name: "missing key", args: []string{bare}, stdin: "\n", prompted: true, diagnostic: missingCapabilityKeyDiagnostic},
	}
	for _, command := range []receiveCommand{receiveGet, receiveResumeRetry} {
		for _, test := range cases {
			t.Run(string(command)+"/"+test.name, func(t *testing.T) {
				var stderr bytes.Buffer
				app := &App{Stderr: &stderr, Stdout: &bytes.Buffer{}, Stdin: strings.NewReader(test.stdin)}
				_, outcome := app.parseReceiveRequest(context.Background(), command, test.args)
				want := string(command) + ": " + test.diagnostic + "\n"
				got := stderr.String()
				if test.prompted {
					if outcome != requestParseUsageFailure || !strings.Contains(got, "enter the key string") || !strings.HasSuffix(got, want) {
						t.Fatalf("outcome=%d stderr=%q want prompt and suffix %q", outcome, got, want)
					}
				} else if outcome != requestParseUsageFailure || got != want {
					t.Fatalf("outcome=%d stderr=%q want exact %q", outcome, got, want)
				}
				for _, secret := range []string{key, otherKey, otherShareKey, unsupportedKey} {
					if strings.Contains(got, secret) {
						t.Fatalf("diagnostic echoed rejected key material: %q", got)
					}
				}
			})
		}
		for _, valid := range []struct {
			name string
			args []string
		}{
			{name: "valid complete link", args: []string{full}},
			{name: "valid bare link with --key", args: []string{bare, "--key", key}},
		} {
			t.Run(string(command)+"/"+valid.name, func(t *testing.T) {
				var stderr bytes.Buffer
				app := &App{Stderr: &stderr, Stdout: &bytes.Buffer{}, Stdin: strings.NewReader("")}
				request, outcome := app.parseReceiveRequest(context.Background(), command, valid.args)
				source, ok := request.source.(linkSource)
				if outcome != requestParseReady || !ok || source.capability.ShareID != capability.ShareID || stderr.Len() != 0 {
					t.Fatalf("outcome=%d share=%q stderr=%q", outcome, source.capability.ShareID, stderr.String())
				}
			})
		}
	}
}
