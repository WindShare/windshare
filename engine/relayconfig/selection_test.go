package relayconfig

import (
	"errors"
	"fmt"
	"testing"

	"github.com/windshare/windshare/engine/relayprofile"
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
		name     string
		config   Config
		override []string
		want     error
	}{
		{
			name:     "duplicate relay identity across query overrides",
			override: []string{"http://a.example?x=1", "http://a.example?x=2"},
			want:     ErrDuplicateRelayIdentity,
		},
		{
			name:     "reserved share_id query parameter",
			override: []string{"https://a.example?share_id=1"},
			want:     ErrReservedRelayQuery,
		},
		{
			name:     "more than maximum endpoints",
			override: tooMany,
			want:     ErrTooManyRelays,
		},
		{
			name:   "invalid active relay is not misclassified as missing candidates",
			config: Config{ConfiguredOnly: true, ActiveRelays: []string{"https://a.example?share_id=1"}},
			want:   ErrReservedRelayQuery,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := ShareIntent(test.config, test.override)
			if !errors.Is(err, ErrConfig) || !errors.Is(err, test.want) ||
				errors.Is(err, ErrRelayURL) || errors.Is(err, relayprofile.ErrCandidatesRequired) {
				t.Fatalf("ShareIntent error = %v, want ErrConfig + %v", err, test.want)
			}
		})
	}
	if _, err := SelectRelays(Config{}, nil); !errors.Is(err, ErrConfig) || !errors.Is(err, relayprofile.ErrCandidatesRequired) || errors.Is(err, ErrRelayURL) {
		t.Fatalf("SelectRelays empty error = %v, want ErrConfig + ErrCandidatesRequired", err)
	}
}
