package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"maps"
	"math"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/commandinput"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestAppCommandSurfaceReportsActionableFailures(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{name: "missing command", wantCode: ExitUsage, wantStderr: "Usage:"},
		{name: "help", args: []string{"help"}, wantCode: ExitOK, wantStderr: "Usage:"},
		{name: "account help", args: []string{"account", "--help"}, wantCode: ExitOK, wantStderr: "wind account status"},
		{name: "unknown account subcommand", args: []string{"account", "unknown"}, wantCode: ExitUsage, wantStderr: "wind account status"},
		{name: "unknown command", args: []string{"unknown"}, wantCode: ExitUsage, wantStderr: "unknown command"},
		{
			name:       "malformed share flag",
			args:       []string{"share", "--definitely-unknown"},
			wantCode:   ExitUsage,
			wantStderr: "unknown option",
		},
		{
			name:       "missing get link",
			args:       []string{"get"},
			wantCode:   ExitUsage,
			wantStderr: "exactly one link argument is required",
		},
		{
			name:       "malformed get flag",
			args:       []string{"get", "--definitely-unknown"},
			wantCode:   ExitUsage,
			wantStderr: "unknown option",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app, _, stderr := newSemanticTestApp(strings.NewReader(""))
			if code := app.Run(context.Background(), test.args); code != test.wantCode {
				t.Fatalf("exit=%d want=%d stderr=%q", code, test.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), test.wantStderr) {
				t.Fatalf("stderr=%q does not contain %q", stderr.String(), test.wantStderr)
			}
		})
	}
}

func TestTopLevelHelpMatchesOrdinaryOutputCommandContracts(t *testing.T) {
	app, stdout, stderr := newSemanticTestApp(strings.NewReader(""))
	if code := app.Run(context.Background(), []string{"help"}); code != ExitOK {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	output := stderr.String()
	for _, required := range []string{
		"wind s <path...> [options] (alias for share)",
		"wind get <link>",
		"wind get -o <directory> <link>",
		"incomplete",
		"resumable",
		"cleanup-pending",
		"item-blocked",
		".windshare-tmp/<op>/ scratch directory",
		"Published and unrelated files in the destination are always preserved.",
	} {
		if !strings.Contains(output, required) {
			t.Fatalf("help=%q does not contain %q", output, required)
		}
	}
	for _, stale := range []string{"paused state", "live item", "resume cleanup", "identity-matched"} {
		if strings.Contains(output, stale) {
			t.Fatalf("help=%q contains retired wording %q", output, stale)
		}
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout=%q", stdout.String())
	}
}

func TestTopLevelHelpStaysAlignedWithSubcommandSynopsesAndFlags(t *testing.T) {
	app, stdout, stderr := newSemanticTestApp(strings.NewReader(""))
	if code := app.Run(context.Background(), []string{"help"}); code != ExitOK || stdout.Len() != 0 {
		t.Fatalf("top-level help exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	topLevel := stderr.String()

	for _, args := range [][]string{
		{"relay", "--help"},
		{"account", "--help"},
		{"config", "--help"},
		{"doctor", "--help"},
		{"setup", "--help"},
		{"resume", "--help"},
		{"version", "--help"},
	} {
		subApp, subOut, subErr := newSemanticTestApp(strings.NewReader(""))
		if code := subApp.Run(context.Background(), args); code != ExitOK || subOut.Len() != 0 {
			t.Fatalf("args=%v exit=%d stdout=%q stderr=%q", args, code, subOut.String(), subErr.String())
		}
		var synopses []string
		for line := range strings.SplitSeq(subErr.String(), "\n") {
			if rest, ok := strings.CutPrefix(line, "Usage: wind "); ok {
				synopses = append(synopses, "wind "+rest)
			} else if rest, ok := strings.CutPrefix(line, "  wind "); ok {
				synopses = append(synopses, "wind "+rest)
			}
		}
		if len(synopses) == 0 {
			t.Fatalf("args=%v produced no synopsis lines:\n%s", args, subErr.String())
		}
		for _, synopsis := range synopses {
			if !strings.Contains(topLevel, synopsis) {
				t.Fatalf("top-level help is missing synopsis %q from %v", synopsis, args)
			}
		}
	}

	// An option mentioned in another command or in explanatory text must not
	// satisfy this command's contract. Only aliases inherit a different synopsis.
	for _, path := range []string{"share", "s", "get", "resume retry", "relay add", "relay onboard"} {
		args := append(strings.Fields(path), "--help")
		out, help, code := runHelpTopicCase(t, args)
		if code != ExitOK || out != "" {
			t.Fatalf("args=%v exit=%d stdout=%q stderr=%q", args, code, out, help)
		}
		canonical := path
		if path == "s" {
			canonical = "share"
		}
		advertised := synopsisOptions(topLevel, canonical)
		_, section, ok := strings.Cut(help, "\nOptions:\n")
		detailed := detailedOptions(section)
		if !ok || len(detailed) == 0 || !maps.Equal(advertised, detailed) {
			t.Errorf("%s option mismatch: synopsis=%v detailed=%v", path, advertised, detailed)
		}
	}
}

func synopsisOptions(usage, path string) map[string]string {
	options := make(map[string]string)
	// Keep inline choices together while separating alternative spellings.
	separators := strings.NewReplacer("[", " ", "]", " ] ", "|-", " -")
	for line := range strings.SplitSeq(usage, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "wind "+path+" ")
		if !ok {
			continue
		}
		fields := strings.Fields(separators.Replace(rest))
		for i, name := range fields {
			if !strings.HasPrefix(name, "-") {
				continue
			}
			var placeholder string
			if i+1 < len(fields) {
				next := fields[i+1]
				switch {
				case strings.HasPrefix(next, "<"):
					placeholder = next
				case name == "--connectivity" && strings.Contains(next, "|"):
					placeholder = "<policy>"
				}
			}
			options[name] = placeholder
		}
	}
	return options
}

func detailedOptions(section string) map[string]string {
	options := make(map[string]string)
	for line := range strings.SplitSeq(section, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "-") {
			continue
		}
		var placeholder string
		if last := strings.Trim(fields[len(fields)-1], "[]"); strings.HasPrefix(last, "<") {
			placeholder = last
			fields = fields[:len(fields)-1]
		}
		for _, field := range fields {
			options[strings.TrimSuffix(field, ",")] = placeholder
		}
	}
	return options
}

func TestShareRequestValidationPreservesSuiteBoundaries(t *testing.T) {
	t.Run("valid explicit configuration", func(t *testing.T) {
		app, _, _ := newSemanticTestApp(strings.NewReader(""))
		request, parse := app.parseShareRequest([]string{
			"root", "--relay", "wss://relay.example", "--front-url", "https://app.example",
			"--block-size", "65536", "--split-key",
		})
		if parse != requestParseReady {
			t.Fatalf("parse=%d", parse)
		}
		if !reflect.DeepEqual(request.paths, []string{"root"}) ||
			!reflect.DeepEqual(request.relayIntent.Candidates(), []relayprofile.Candidate{{PublicURL: "wss://relay.example"}}) ||
			request.link.frontURL != "https://app.example" ||
			request.chunkSize != 65536 ||
			!request.link.splitKey {
			t.Fatalf("request=%+v", request)
		}
	})

	t.Run("suite block size boundaries", func(t *testing.T) {
		for _, size := range []uint32{0, catalog.MinChunkSize, catalog.MaxChunkSize} {
			app, _, stderr := newSemanticTestApp(strings.NewReader(""))
			request, parse := app.parseShareRequest([]string{
				"root", "--relay", "wss://relay.example", "--front-url", "https://app.example",
				"--block-size", strconv.FormatUint(uint64(size), 10),
			})
			if parse != requestParseReady || request.chunkSize != size {
				t.Fatalf("size=%d parse=%d chunk=%d stderr=%q", size, parse, request.chunkSize, stderr.String())
			}
		}
	})

	t.Run("block size is decimal", func(t *testing.T) {
		// Each spelling is a power of two or zero under strconv base 0 and must
		// not be accepted as one; leading zeros are decimal, never octal.
		for _, tc := range []struct {
			spelling   string
			wantStderr string
		}{
			{"010000", "--block-size"},
			{"0x1000", "must be a decimal integer"},
			{"0X10000", "must be a decimal integer"},
			{"0x0", "must be a decimal integer"},
			{"0b1000000000000", "must be a decimal integer"},
			{"0o10000", "must be a decimal integer"},
			{"65_536", "must be a decimal integer"},
			{"0_0", "must be a decimal integer"},
			{"99999999999999999999999abc", "must be a decimal integer"},
		} {
			app, _, stderr := newSemanticTestApp(strings.NewReader(""))
			request, parse := app.parseShareRequest([]string{
				"root", "--relay", "wss://relay.example", "--front-url", "https://app.example",
				"--block-size", tc.spelling,
			})
			if parse != requestParseUsageFailure || !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("--block-size %s parse=%d chunk=%d stderr=%q want=%q",
					tc.spelling, parse, request.chunkSize, stderr.String(), tc.wantStderr)
			}
		}
		app, _, stderr := newSemanticTestApp(strings.NewReader(""))
		request, parse := app.parseShareRequest([]string{
			"root", "--relay", "wss://relay.example", "--front-url", "https://app.example",
			"--block-size", "0004096",
		})
		if parse != requestParseReady || request.chunkSize != 4096 {
			t.Fatalf("zero-padded decimal parse=%d chunk=%d stderr=%q", parse, request.chunkSize, stderr.String())
		}
	})

	t.Run("repeated valid block size keeps last value", func(t *testing.T) {
		for _, tc := range []struct {
			values []string
			want   uint32
		}{
			{values: []string{"65536", "1048576"}, want: 1048576},
			{values: []string{"65536", "0"}, want: 0},
		} {
			app, _, stderr := newSemanticTestApp(strings.NewReader(""))
			request, parse := app.parseShareRequest([]string{
				"root", "--relay", "wss://relay.example", "--front-url", "https://app.example",
				"--block-size", tc.values[0], "--block-size", tc.values[1],
			})
			if parse != requestParseReady || request.chunkSize != tc.want {
				t.Fatalf("values=%v parse=%d chunk=%d want=%d stderr=%q",
					tc.values, parse, request.chunkSize, tc.want, stderr.String())
			}
		}
	})

	for _, test := range []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{name: "missing roots", wantStderr: "at least one path"},
		{name: "empty relay", args: []string{"root", "--relay", ""}, wantStderr: "--relay URL must not be empty"},
		{name: "empty frontend", args: []string{"root", "--front-url", ""}, wantStderr: "frontend URL"},
		{
			name:       "negative block size",
			args:       []string{"root", "--block-size", "-1"},
			wantStderr: "--block-size",
		},
		{
			name: "block size exceeds wire width",
			args: []string{
				"root", "--block-size", strconv.FormatUint(uint64(math.MaxUint32)+1, 10),
			},
			wantStderr: "--block-size",
		},
		{
			name:       "copied relay whitespace",
			args:       []string{"root", "--relay", " https://relay.example", "--front-url", "https://app.example"},
			wantStderr: "whitespace or invisible spacing",
		},
		{
			name:       "invalid relay spelling",
			args:       []string{"root", "--relay", "not-a-relay", "--front-url", "https://app.example"},
			wantStderr: "invalid relay URL",
		},
		{
			name:       "unsupported relay scheme",
			args:       []string{"root", "--relay", "ftp://relay.example", "--front-url", "https://app.example"},
			wantStderr: "invalid relay URL",
		},
		{
			name: "block size wraps to a valid wire value",
			args: []string{
				"root", "--block-size", strconv.FormatUint(uint64(math.MaxUint32)+1+catalog.MinChunkSize, 10),
			},
			wantStderr: "--block-size",
		},
		// Missing sharing configuration must not mask an invalid command-line value.
		{name: "block size below suite minimum", args: []string{"root", "--block-size", "512"}, wantStderr: "--block-size"},
		{name: "block size above suite maximum", args: []string{"root", "--block-size", "8388608"}, wantStderr: "--block-size"},
		{name: "block size not a power of two", args: []string{"root", "--block-size", "1000000"}, wantStderr: "--block-size"},
		{name: "negative block size without paths", args: []string{"--block-size", "-1"}, wantStderr: "--block-size"},
		{name: "out-of-range block size without paths", args: []string{"--block-size", "512"}, wantStderr: "--block-size"},
		{name: "overflowing block size without paths", args: []string{"--block-size", "99999999999999999999999"}, wantStderr: "--block-size"},
		{
			name:       "negative block size before valid repeat",
			args:       []string{"root", "--relay", "wss://relay.example", "--front-url", "https://app.example", "--block-size", "-1", "--block-size", "65536"},
			wantStderr: "--block-size",
		},
		{
			name:       "out-of-range block size before valid repeat",
			args:       []string{"root", "--relay", "wss://relay.example", "--front-url", "https://app.example", "--block-size", "512", "--block-size", "65536"},
			wantStderr: "--block-size",
		},
		{
			name:       "overflowing block size before valid repeat",
			args:       []string{"root", "--relay", "wss://relay.example", "--front-url", "https://app.example", "--block-size", "99999999999999999999999", "--block-size", "65536"},
			wantStderr: "--block-size",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			app, _, stderr := newSemanticTestApp(strings.NewReader(""))
			if _, parse := app.parseShareRequest(test.args); parse != requestParseUsageFailure {
				t.Fatalf("parse=%d want=%d", parse, requestParseUsageFailure)
			}
			if !strings.Contains(stderr.String(), test.wantStderr) {
				t.Fatalf("stderr=%q does not contain %q", stderr.String(), test.wantStderr)
			}
		})
	}

	t.Run("missing source fails before relay registration", func(t *testing.T) {
		app, stdout, stderr := newSemanticTestApp(strings.NewReader(""))
		missing := filepath.Join(t.TempDir(), "missing")
		if code := app.Run(context.Background(), []string{"share", missing, "--front-url", "https://front.example", "--relay", "https://relay.example"}); code != ExitUsage {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), missing) || stdout.Len() != 0 {
			t.Fatalf("failed selection lost its path or published a link: stderr=%q stdout=%q", stderr.String(), stdout.String())
		}
	})
}

func TestGetCapabilityInputStaysLocalAndUnambiguous(t *testing.T) {
	capability := newSemanticCapability(t, "wss://relay.example")
	bare, keyString, err := capability.SplitURL("https://app.example")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("complete link does not request input", func(t *testing.T) {
		input := strings.NewReader("unused")
		app, _, stderr := newSemanticTestApp(input)
		resolved, err := app.resolveLink(context.Background(), bare+"#"+keyString, "")
		if err != nil || !reflect.DeepEqual(resolved, capability) {
			t.Fatalf("resolved=%+v error=%v", resolved, err)
		}
		if input.Len() != len("unused") || stderr.Len() != 0 {
			t.Fatal("complete link prompted or consumed input")
		}
	})

	t.Run("conflicting key does not request replacement input", func(t *testing.T) {
		conflicting := capability
		conflicting.ReadSecret = append([]byte(nil), capability.ReadSecret...)
		conflicting.ReadSecret[0] ^= 0xff
		otherKey, err := conflicting.KeyString()
		if err != nil {
			t.Fatal(err)
		}
		input := strings.NewReader(keyString + "\n")
		app, _, stderr := newSemanticTestApp(input)
		_, err = app.resolveLink(context.Background(), bare+"#"+keyString, otherKey)
		if !errors.Is(err, engine.ErrReceiveKeyConflict) {
			t.Fatalf("error=%v", err)
		}
		if input.Len() != len(keyString)+1 || stderr.Len() != 0 {
			t.Fatal("conflicting key prompted or consumed input")
		}
	})

	t.Run("explicit key", func(t *testing.T) {
		app, _, stderr := newSemanticTestApp(strings.NewReader("ignored"))
		resolved, err := app.resolveLink(context.Background(), bare, keyString)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(resolved, capability) {
			t.Fatalf("resolved=%+v want=%+v", resolved, capability)
		}
		if stderr.Len() != 0 {
			t.Fatalf("explicit key unexpectedly prompted: %q", stderr.String())
		}
	})

	t.Run("interactive key", func(t *testing.T) {
		app, _, stderr := newSemanticTestApp(strings.NewReader(keyString + "\n"))
		resolved, err := app.resolveLink(context.Background(), bare, "")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(resolved, capability) {
			t.Fatalf("resolved=%+v want=%+v", resolved, capability)
		}
		if !strings.Contains(stderr.String(), "enter the key string") {
			t.Fatalf("prompt=%q", stderr.String())
		}
	})

	t.Run("entered key trims like --key", func(t *testing.T) {
		for _, test := range []struct {
			entered  string
			accepted bool
		}{
			{"\ufeff" + keyString + "\u00a0", true},
			{"\u0085" + keyString, false},
			{keyString + "\u0085", false},
		} {
			app, _, _ := newSemanticTestApp(strings.NewReader(test.entered + "\r\n"))
			_, promptErr := app.resolveLink(context.Background(), bare, "")
			flagApp, _, _ := newSemanticTestApp(strings.NewReader(""))
			_, flagErr := flagApp.resolveLink(context.Background(), bare, test.entered)
			if (promptErr == nil) != test.accepted || (flagErr == nil) != test.accepted {
				t.Fatalf("entered %q: prompt=%v --key=%v, want accepted=%v", test.entered, promptErr, flagErr, test.accepted)
			}
			if !test.accepted && (!errors.Is(promptErr, engine.ErrInvalidReceiveKey) || !errors.Is(flagErr, engine.ErrInvalidReceiveKey)) {
				t.Fatalf("entered %q: prompt=%v --key=%v, want invalid key", test.entered, promptErr, flagErr)
			}
		}
	})

	t.Run("empty entered key", func(t *testing.T) {
		app, _, _ := newSemanticTestApp(strings.NewReader("\n"))
		if _, err := app.resolveLink(context.Background(), bare, ""); !errors.Is(err, engine.ErrReceiveKeyRequired) {
			t.Fatalf("error=%v", err)
		}
	})

	t.Run("key input failure", func(t *testing.T) {
		app, _, _ := newSemanticTestApp(strings.NewReader(""))
		if _, err := app.resolveLink(context.Background(), bare, ""); !errors.Is(err, io.EOF) {
			t.Fatalf("error=%v want wrapped EOF", err)
		}
	})

	t.Run("nil stdin fails cleanly without prompting", func(t *testing.T) {
		app, _, stderr := newSemanticTestApp(nil)
		_, err := app.resolveLink(t.Context(), bare, "")
		if !errors.Is(err, engine.ErrReceiveKeyRequired) || !errors.Is(err, commandinput.ErrInputUnavailable) {
			t.Fatalf("error=%v want ErrReceiveKeyRequired wrapping ErrInputUnavailable", err)
		}
		if errors.Is(err, io.EOF) {
			t.Fatalf("nil stdin unexpectedly wrapped io.EOF: %v", err)
		}
		if stderr.Len() != 0 {
			t.Fatalf("nil stdin unexpectedly prompted: %q", stderr.String())
		}

		for _, tc := range []struct {
			args       []string
			wantStderr string
		}{
			{args: []string{"get", bare}, wantStderr: "get: " + missingCapabilityKeyDiagnostic + "\n"},
			{args: []string{"resume", "retry", bare}, wantStderr: "resume retry: " + missingCapabilityKeyDiagnostic + "\n"},
		} {
			cmdApp, _, cmdStderr := newSemanticTestApp(nil)
			if code := cmdApp.Run(t.Context(), tc.args); code != ExitUsage {
				t.Fatalf("%v returned %d, want %d (stderr=%q)", tc.args, code, ExitUsage, cmdStderr.String())
			}
			if cmdStderr.String() != tc.wantStderr {
				t.Fatalf("%v stderr=%q, want %q", tc.args, cmdStderr.String(), tc.wantStderr)
			}
		}

		if code := (&App{}).Run(t.Context(), []string{"get", bare}); code != ExitUsage {
			t.Fatalf("zero-value App get returned %d, want %d", code, ExitUsage)
		}
	})

	t.Run("cancelled context skips interactive key prompt", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		for _, stdin := range []io.Reader{nil, strings.NewReader(keyString + "\n")} {
			app, _, stderr := newSemanticTestApp(stdin)
			if _, err := app.resolveLink(cancelled, bare, ""); !errors.Is(err, context.Canceled) {
				t.Fatalf("stdin=%T err=%v, want context.Canceled", stdin, err)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stdin=%T cancelled resolveLink prompted: %q", stdin, stderr.String())
			}
			if code := app.Run(cancelled, []string{"get", bare}); code != ExitFailure {
				t.Fatalf("stdin=%T cancelled get returned %d, want %d", stdin, code, ExitFailure)
			}
			if stderr.String() != "get: cancelled\n" {
				t.Fatalf("stdin=%T stderr=%q, want %q", stdin, stderr.String(), "get: cancelled\n")
			}
		}
	})

	t.Run("invalid link has a stable typed usage diagnostic", func(t *testing.T) {
		app, _, stderr := newSemanticTestApp(strings.NewReader(""))
		if _, parse := app.parseReceiveRequest(context.Background(), receiveGet, []string{"not-a-link"}); parse != requestParseUsageFailure {
			t.Fatalf("parse=%d want=%d", parse, requestParseUsageFailure)
		}
		if stderr.String() != "get: "+invalidCapabilityDiagnostic+"\n" {
			t.Fatalf("stderr=%q", stderr.String())
		}
		_, err := app.resolveLink(context.Background(), "not-a-link", "")
		if !errors.Is(err, engine.ErrInvalidReceiveLink) {
			t.Fatalf("error=%#v", err)
		}
	})

	t.Run("omitted relay resolves from complete and split links", func(t *testing.T) {
		withoutRelay := newSemanticCapability(t)
		full, err := withoutRelay.URL("https://relay.example/app")
		if err != nil {
			t.Fatal(err)
		}
		bare, key, err := link.Split(full)
		if err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{full}, {bare, "--key", key}} {
			app, _, stderr := newSemanticTestApp(strings.NewReader(""))
			request, parse := app.parseReceiveRequest(context.Background(), receiveGet, args)
			source, ok := request.source.(linkSource)
			if parse != requestParseReady || !ok || !reflect.DeepEqual(source.capability.Relays, []string{"https://relay.example"}) {
				t.Fatalf("parse=%d relays=%v stderr=%q", parse, source.capability.Relays, stderr.String())
			}
		}
	})
}

func TestTransferResultEventsPreserveExitCodePrecedence(t *testing.T) {
	published, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPartial)
	if err != nil {
		t.Fatal(err)
	}
	resumable, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPaused)
	if err != nil {
		t.Fatal(err)
	}
	needsAttention, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementFailed)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name         string
		result       transfer.JobResult
		cancel       bool
		admissionErr error
		wantCode     int
		wantText     []string
	}{
		{
			name: "success",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomeSuccess, Settlement: published, SucceededFiles: 2,
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 2, DiscoveredBytes: 8, PublishedFiles: 2, PublishedBytes: 8,
					VerifiedBytes: 8, NewlyVerifiedBytes: 8,
					FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 2},
					Discovery:    transfer.DiscoveryComplete, CountersExact: true,
				},
			},
			wantCode: ExitOK, wantText: []string{"Download completed", "2 downloaded", "8 B"},
		},
		{
			name: "success cannot hide a typed collision",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomeSuccess, Settlement: published, SucceededFiles: 1,
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 1, DiscoveredBytes: 4, PublishedFiles: 1, PublishedBytes: 4,
					VerifiedBytes: 4, NewlyVerifiedBytes: 4,
					FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 1, CollisionFiles: 1},
					Discovery:    transfer.DiscoveryComplete, CountersExact: true,
				},
			},
			wantCode: ExitFailure,
			wantText: []string{"Download failed", "1 downloaded", "1 collision"},
		},
		{
			name: "source drift dominates partial completion",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePartial, Settlement: partial,
				SourceDriftFault: mustCLIFault(transferfault.NewSource(
					transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged,
				)),
			},
			wantCode: ExitDrift, wantText: []string{"finished partially", "source changed"},
		},
		{
			name:     "caller cancellation dominates generic termination",
			result:   transfer.JobResult{Outcome: transfer.DirectTreeOutcomePaused, Settlement: resumable, TerminationCause: errors.New("transfer stopped")},
			cancel:   true,
			wantCode: ExitFailure, wantText: []string{"Download paused", "interrupted"},
		},
		{
			name: "session failure dominates racing caller cancellation",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePaused, Settlement: resumable,
				TerminationCause: errors.Join(
					context.Canceled,
					errors.New("authenticated runtime failed"),
				),
				TerminationFault: mustCLIFault(transferfault.NewSession(
					transferfault.ScopeSessionTerminal, transferfault.SessionTransport,
				)),
			},
			cancel: true, wantCode: ExitNetwork, wantText: []string{"Download paused", "transfer session failed"},
		},
		{
			name: "relay admission failure remains network-visible",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePaused, Settlement: resumable, TerminationCause: errors.New("transfer stopped"),
			},
			admissionErr: errors.New("resume suspended relay failed"),
			wantCode:     ExitNetwork, wantText: []string{"Download paused", "unexpected error"},
		},
		{
			name: "missing explicit selection is usage",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePartial, Settlement: partial,
				Progress: transfer.ReceiveProgressSnapshot{
					Discovery: transfer.DiscoveryComplete, CountersExact: true,
				},
				SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
				SelectionResolutionFailure: errors.Join(transfer.ErrSelectionTargetMissing, errors.New("path: missing")),
			},
			wantCode: ExitUsage, wantText: []string{"finished partially", "selected content was not found"},
		},
		{
			name: "partial discovery cannot claim an explicit selection is missing",
			result: transfer.JobResult{
				Outcome:                    transfer.DirectTreeOutcomePartial,
				Settlement:                 partial,
				Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryOpen, CountersExact: true},
				SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
				SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
			},
			wantCode: ExitFailure, wantText: []string{"finished partially"},
		},
		{
			name: "settlement failure remains local and visible",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePaused, SettlementFailure: errors.New("checkpoint install failed"),
			},
			wantCode: ExitFailure,
			wantText: []string{"Download paused", "unexpected error"},
		},
		{
			name: "failed operation without a wrapped cause remains actionable",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomeFailed, Settlement: needsAttention,
			},
			wantCode: ExitFailure,
			wantText: []string{"Download failed", "unexpected error"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if test.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			runtime, stderr := newGetReportingRuntime(t, false, false)
			app := &App{}
			if code := app.reportTransferResultWithAdmission(
				t, ctx, test.result, test.admissionErr, nil, nil,
				t.TempDir(), false, runtime.Clock().Now(), runtime,
			); code != test.wantCode {
				t.Fatalf("exit=%d want=%d stderr=%q", code, test.wantCode, stderr.String())
			}
			runtime.Close()
			for _, expected := range test.wantText {
				if !strings.Contains(stderr.String(), expected) {
					t.Fatalf("stderr=%q does not contain %q", stderr.String(), expected)
				}
			}
			for _, retired := range []string{"result=", "phase=", "cause_class="} {
				if strings.Contains(stderr.String(), retired) {
					t.Fatalf("stderr=%q contains retired ledger %q", stderr.String(), retired)
				}
			}
		})
	}
}

func newSemanticTestApp(stdin io.Reader) (*App, *bytes.Buffer, *bytes.Buffer) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	return &App{Stdout: stdout, Stderr: stderr, Stdin: stdin}, stdout, stderr
}

func newSemanticCapability(t *testing.T, relays ...string) link.Link {
	t.Helper()
	privateKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x5a}, ed25519.SeedSize))
	capability, err := link.NewSenderAuthenticated(
		bytes.Repeat([]byte{0xa5}, link.ReadSecretBytes),
		privateKey.Public().(ed25519.PublicKey),
		relays,
	)
	if err != nil {
		t.Fatal(err)
	}
	return capability
}
