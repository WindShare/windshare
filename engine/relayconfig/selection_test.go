package relayconfig

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

func TestShareIntentRejectsEmptyConfiguredSelectionAcrossCallers(t *testing.T) {
	const relay = "https://relay.example"
	for _, test := range []struct {
		name            string
		config          Config
		override        []string
		wantMode        relayprofile.IntentMode
		wantCandidates  int
		wantConfigError bool
	}{
		{name: "default planning", wantMode: relayprofile.Planned},
		{name: "configured only without candidates", config: Config{ConfiguredOnly: true}, wantConfigError: true},
		{name: "inactive profiles are not candidates", config: Config{ConfiguredOnly: true,
			Profiles: []relayprofile.Candidate{{PublicURL: relay}}}, wantConfigError: true},
		{name: "active configured relay", config: Config{ConfiguredOnly: true, ActiveRelays: []string{relay}},
			wantMode: relayprofile.ConfiguredOnly, wantCandidates: 1},
		{name: "explicit relay overrides empty configuration", config: Config{ConfiguredOnly: true}, override: []string{relay},
			wantMode: relayprofile.Explicit, wantCandidates: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			intent, err := ShareIntent(test.config, test.override)
			if test.wantConfigError {
				if !errors.Is(err, ErrConfig) || !errors.Is(err, relayprofile.ErrCandidatesRequired) {
					t.Fatalf("missing configuration lost its domain cause: %v", err)
				}
				return
			}
			if err != nil || intent.Mode() != test.wantMode || len(intent.Candidates()) != test.wantCandidates {
				t.Fatalf("intent=%+v err=%v", intent, err)
			}
		})
	}
}

func TestShareIntentAndSelectRelaysClassifySelectionErrors(t *testing.T) {
	tooMany := make([]string, relayprofile.MaximumEndpoints+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("https://relay-%d.example", i)
	}
	for _, test := range []struct {
		name         string
		config       Config
		override     []string
		want         error
		wantRelayURL bool
		wantConfig   bool
		wantKind     FailureKind
		wantReason   FailureReason
	}{
		{
			name:       "duplicate relay identity across query overrides",
			override:   []string{"http://a.example?x=1", "http://a.example?x=2"},
			want:       ErrDuplicateRelayIdentity,
			wantConfig: true,
			wantKind:   FailureInvalidContent,
			wantReason: ReasonDuplicateRelayIdentity,
		},
		{
			name:         "reserved share_id query parameter",
			override:     []string{"https://a.example?share_id=1"},
			want:         ErrReservedRelayQuery,
			wantRelayURL: true,
			wantKind:     FailureInvalidRelay,
			wantReason:   ReasonRelayReservedQuery,
		},
		{
			name:       "more than maximum endpoints",
			override:   tooMany,
			want:       ErrTooManyRelays,
			wantConfig: true,
			wantKind:   FailureInvalidContent,
			wantReason: ReasonTooManyActiveRelays,
		},
		{
			name:         "invalid active relay is not misclassified as missing candidates",
			config:       Config{ConfiguredOnly: true, ActiveRelays: []string{"https://a.example?share_id=1"}},
			want:         ErrReservedRelayQuery,
			wantRelayURL: true,
			wantKind:     FailureInvalidRelay,
			wantReason:   ReasonRelayReservedQuery,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := ShareIntent(test.config, test.override)
			if !errors.Is(err, test.want) ||
				errors.Is(err, ErrConfig) != test.wantConfig ||
				errors.Is(err, ErrRelayURL) != test.wantRelayURL ||
				errors.Is(err, relayprofile.ErrCandidatesRequired) {
				t.Fatalf("ShareIntent error = %v, want %v (ErrConfig=%v ErrRelayURL=%v)", err, test.want, test.wantConfig, test.wantRelayURL)
			}
			desc, ok := DescribeError(err)
			if !ok || !IsUsageError(err) || desc.Kind != test.wantKind || desc.Detail().Reason != test.wantReason {
				t.Fatalf("DescribeError(%v) = (%+v, %v), want kind=%q reason=%q", err, desc, ok, test.wantKind, test.wantReason)
			}
			if _, ok := ValidationDiagnostic(err); !ok {
				t.Fatalf("ValidationDiagnostic(%v) lost diagnostic detail", err)
			}
		})
	}
	if _, err := SelectRelays(Config{}, nil); !errors.Is(err, ErrConfig) || !errors.Is(err, relayprofile.ErrCandidatesRequired) || errors.Is(err, ErrRelayURL) {
		t.Fatalf("SelectRelays empty error = %v, want ErrConfig + ErrCandidatesRequired", err)
	}
}

func TestDecodeAndReplaceIdentityUnifyRelayValidationDiagnostics(t *testing.T) {
	tooManyProfiles := make([]string, relayprofile.MaximumEndpoints+1)
	tooManyActive := make([]string, relayprofile.MaximumEndpoints+1)
	for i := range tooManyProfiles {
		url := fmt.Sprintf("https://relay-%d.example", i)
		tooManyProfiles[i] = fmt.Sprintf(`{"url":%q}`, url)
		tooManyActive[i] = fmt.Sprintf("%q", url)
	}
	for _, test := range []struct {
		name       string
		document   string
		want       error
		wantRelay  bool
		wantKind   FailureKind
		wantField  string
		wantReason FailureReason
		wantText   string
	}{
		{
			name:       "empty trailing-colon port in profile",
			document:   `{"profiles":[{"url":"https://a.example:"}]}`,
			want:       ErrRelayURL,
			wantRelay:  true,
			wantKind:   FailureInvalidRelay,
			wantField:  "profiles[0].url",
			wantReason: ReasonRelayEmptyPort,
			wantText:   `profiles[0].url: invalid relay URL: port cannot be empty`,
		},
		{
			name:       "reserved share_id query in profile",
			document:   `{"profiles":[{"url":"https://a.example?share_id=1"}]}`,
			want:       ErrReservedRelayQuery,
			wantRelay:  true,
			wantKind:   FailureInvalidRelay,
			wantField:  "profiles[0].url",
			wantReason: ReasonRelayReservedQuery,
			wantText:   `profiles[0].url: invalid relay URL: cannot include reserved "share_id" query parameter`,
		},
		{
			name:       "duplicate relay identity across query profiles",
			document:   `{"profiles":[{"url":"https://a.example?x=1"},{"url":"https://a.example?x=2"}]}`,
			want:       ErrDuplicateRelayIdentity,
			wantKind:   FailureInvalidContent,
			wantReason: ReasonDuplicateRelayIdentity,
			wantText:   ErrDuplicateRelayIdentity.Error(),
		},
		{
			name:       "too many active relays",
			document:   `{"profiles":[` + strings.Join(tooManyProfiles, ",") + `],"active_relays":[` + strings.Join(tooManyActive, ",") + `]}`,
			want:       ErrTooManyRelays,
			wantKind:   FailureInvalidContent,
			wantReason: ReasonTooManyActiveRelays,
			wantText:   ErrTooManyRelays.Error(),
		},
	} {
		t.Run("decode/"+test.name, func(t *testing.T) {
			_, err := Decode(strings.NewReader(test.document))
			if !errors.Is(err, ErrConfig) || !errors.Is(err, test.want) || errors.Is(err, ErrRelayURL) != test.wantRelay {
				t.Fatalf("Decode error = %v, want ErrConfig + %v (ErrRelayURL=%v)", err, test.want, test.wantRelay)
			}
			desc, ok := DescribeError(err)
			if !ok || !IsUsageError(err) || desc.Kind != test.wantKind || desc.Detail().Field != test.wantField || desc.Detail().Reason != test.wantReason {
				t.Fatalf("DescribeError = (%+v, %v), want kind=%q field=%q reason=%q", desc, ok, test.wantKind, test.wantField, test.wantReason)
			}
			if diag, ok := ValidationDiagnostic(err); !ok || !strings.Contains(diag, test.wantText) {
				t.Fatalf("ValidationDiagnostic = (%q, %v), want %q", diag, ok, test.wantText)
			}
		})
	}

	base := Config{Profiles: []relayprofile.Candidate{{PublicURL: "https://a.example?x=1"}}}
	if _, err := base.ReplaceIdentity(relayprofile.Candidate{PublicURL: "https://a.example?share_id=1"}); !errors.Is(err, ErrRelayURL) || !errors.Is(err, ErrReservedRelayQuery) || !IsUsageError(err) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("ReplaceIdentity reserved query = %v", err)
	}
	if _, err := base.ReplaceIdentity(relayprofile.Candidate{PublicURL: "https://a.example?x=2"}); !errors.Is(err, ErrConfig) || !errors.Is(err, ErrDuplicateRelayIdentity) || !IsUsageError(err) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("ReplaceIdentity duplicate identity = %v", err)
	}
}

func TestValidateRelayAndDiscoveryURLsShareStructuredDiagnostics(t *testing.T) {
	for _, valid := range []string{
		"https://relay.example",
		"wss://relay.example:8443/team",
		"http://127.0.0.1:8484",
		"https://[::1]:8443",
		"https://m\u00fcnchen.de",
		"https://relay.example/\u5206\u4eab",
		"https://relay.example/my%20team",
	} {
		if err := ValidateRelayURL(valid); err != nil {
			t.Fatalf("ValidateRelayURL(%q) = %v", valid, err)
		}
		if err := ValidateDiscoveryRelayURL(valid); err != nil {
			t.Fatalf("ValidateDiscoveryRelayURL(%q) = %v", valid, err)
		}
	}

	for _, emptyPort := range []string{
		"https://relay.example:",
		"https://[::1]:",
		"https://relay.example:?route=eu",
		"https://relay.example:?share_id=1",
	} {
		err := ValidateRelayURL(emptyPort)
		if !errors.Is(err, ErrRelayURL) || !IsUsageError(err) {
			t.Fatalf("ValidateRelayURL(%q) = %v, want ErrRelayURL usage error", emptyPort, err)
		}
		desc, ok := DescribeError(err)
		if !ok || desc.Kind != FailureInvalidRelay || desc.Detail().Reason != ReasonRelayEmptyPort {
			t.Fatalf("ValidateRelayURL(%q) DescribeError = (%+v, %v), want %q", emptyPort, desc, ok, ReasonRelayEmptyPort)
		}
		if diag, ok := ValidationDiagnostic(err); !ok || diag != err.Error() || SafeValidationMessage(err) != err.Error() {
			t.Fatalf("ValidateRelayURL(%q) diagnostic mismatch: diag=%q ok=%v safe=%q err=%q", emptyPort, diag, ok, SafeValidationMessage(err), err.Error())
		}
	}

	for _, test := range []struct {
		name           string
		address        string
		wantReason     FailureReason
		wantArg        string
		wantWhitespace bool
	}{
		{name: "space in host", address: "https://my relay.example", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "space in port", address: "https://relay.example: 8443", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "space in path", address: "https://relay.example/my team", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "space in query", address: "https://relay.example?x=1 2", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "tab in query", address: "https://relay.example?x=1\t2", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "path space with query", address: "https://relay.example/my team?x=1", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "path space with share_id", address: "https://relay.example/my team?share_id=1", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "BOM in host", address: "https://\ufeffrelay.example", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "BOM in path", address: "wss://relay.example/\ufeff/team", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "NBSP in path", address: "https://relay.example/a\u00a0b", wantReason: ReasonRelayWhitespace, wantWhitespace: true},
		{name: "empty port", address: "https://relay.example:", wantReason: ReasonRelayEmptyPort},
		{name: "empty port on ipv6", address: "https://[::1]:", wantReason: ReasonRelayEmptyPort},
		{name: "empty port with query", address: "https://relay.example:?x=1", wantReason: ReasonRelayEmptyPort},
		{name: "empty port with share_id", address: "https://relay.example:?share_id=1", wantReason: ReasonRelayEmptyPort},
		{name: "empty port with bare query", address: "https://relay.example:?", wantReason: ReasonRelayEmptyPort},
		{name: "empty port with non-ASCII query", address: "https://relay.example:?token=文件", wantReason: ReasonRelayEmptyPort},
		{name: "query parameter", address: "https://relay.example?x=1", wantReason: ReasonRelayDiscoveryQuery},
		{name: "share_id query", address: "https://relay.example?share_id=1", wantReason: ReasonRelayDiscoveryQuery},
		{name: "bare query marker", address: "https://relay.example?", wantReason: ReasonRelayDiscoveryQuery},
		{name: "non-ASCII query", address: "https://relay.example?token=文件", wantReason: ReasonRelayDiscoveryQuery},
		{name: "query with fragment", address: "https://relay.example?x=1#f", wantReason: ReasonRelayURLFormat},
		{name: "fragment before query", address: "https://relay.example#a?b", wantReason: ReasonRelayURLFormat},
		{name: "backslash in query", address: `https://relay.example?x=a\b`, wantReason: ReasonRelayURLFormat},
		{name: "control byte in query", address: "https://relay.example?x=\x00", wantReason: ReasonRelayURLFormat},
		{name: "invalid UTF-8 in query", address: "https://relay.example?x=\xff", wantReason: ReasonRelayURLFormat},
		{name: "numeric host with query", address: "https://relay.0?share_id=1", wantReason: ReasonRelayNumericHost, wantArg: "relay.0"},
	} {
		t.Run("discovery/"+test.name, func(t *testing.T) {
			err := ValidateDiscoveryRelayURL(test.address)
			if !errors.Is(err, ErrRelayURL) || !IsUsageError(err) {
				t.Fatalf("ValidateDiscoveryRelayURL(%q) = %v, want ErrRelayURL usage error", test.address, err)
			}
			if errors.Is(err, v2.ErrRelayEndpointWhitespace) != test.wantWhitespace {
				t.Fatalf("ValidateDiscoveryRelayURL(%q) whitespace sentinel = %v, want %v (%v)", test.address, errors.Is(err, v2.ErrRelayEndpointWhitespace), test.wantWhitespace, err)
			}
			desc, ok := DescribeError(err)
			if !ok || desc.Kind != FailureInvalidRelay || desc.Detail().Reason != test.wantReason || desc.Detail().ReasonArg != test.wantArg {
				t.Fatalf("ValidateDiscoveryRelayURL(%q) DescribeError = (%+v, %v, detail=%+v), want reason=%q arg=%q",
					test.address, desc, ok, desc.Detail(), test.wantReason, test.wantArg)
			}
			if diag, ok := ValidationDiagnostic(err); !ok || diag != err.Error() || SafeValidationMessage(err) != err.Error() {
				t.Fatalf("ValidateDiscoveryRelayURL(%q) diagnostic lost: diag=%q ok=%v safe=%q err=%q", test.address, diag, ok, SafeValidationMessage(err), err.Error())
			}
		})
	}
}
