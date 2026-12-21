package relayconfig

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestLoadAndSaveDiagnosticsPreserveOpKindOriginPathAndSafety(t *testing.T) {
	const leakedAccessKey = "wsak_test_access_key_must_not_appear"
	root := t.TempDir()

	missing := filepath.Join(root, "missing.json")
	hashDir := filepath.Join(root, "C#", "issue#196")
	if err := os.MkdirAll(hashDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hashMissing := filepath.Join(hashDir, "config.json")
	hashCorrupt := filepath.Join(hashDir, "corrupt.json")
	if err := os.WriteFile(hashCorrupt, []byte(`{"profiles":[{"url":"https://a.example","access_key":"`+leakedAccessKey+`"}]} trailing`), 0o600); err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, "config-dir")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}

	parentFile := filepath.Join(root, "parent-file")
	if err := os.WriteFile(parentFile, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}

	invalidBootstrap := filepath.Join(root, "invalid-bootstrap.json")
	if err := os.WriteFile(invalidBootstrap, []byte(`{"profiles":[],"bootstrap_nodes":["https://example.com/subpath"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	invalidFront := filepath.Join(root, "invalid-front.json")
	if err := os.WriteFile(invalidFront, []byte(`{"profiles":[],"front_url":"wss://front.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	invalidRelay := filepath.Join(root, "invalid-relay.json")
	if err := os.WriteFile(invalidRelay, []byte(`{"profiles":[{"url":"https://relay.123"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	repeatedCase := filepath.Join(root, "repeated-case.json")
	if err := os.WriteFile(repeatedCase, []byte(`{"profiles":[{"url":"https://a.example","URL":"https://b.example"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	oversizedSmall := filepath.Join(root, "oversized-70k.json")
	if err := os.WriteFile(oversizedSmall, []byte(`{"profiles":[]}`+strings.Repeat(" ", maxConfigBytes)), 0o600); err != nil {
		t.Fatal(err)
	}

	// Exceeds statefile's 256 KiB transaction record limit as well as maxConfigBytes.
	oversizedLarge := filepath.Join(root, "oversized-300k.json")
	if err := os.WriteFile(oversizedLarge, []byte(strings.Repeat("x", 300*1024)), 0o600); err != nil {
		t.Fatal(err)
	}

	corruptCommitConfig := filepath.Join(root, "commit-broken.json")
	if err := os.WriteFile(corruptCommitConfig, []byte(`{"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	commitPath := filepath.Join(statefile.StateDirectory(corruptCommitConfig), "commit.json")
	if err := os.MkdirAll(filepath.Dir(commitPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(commitPath, []byte("{broken commit"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name         string
		envPath      string
		wantKind     FailureKind
		wantUsage    bool
		wantDetail   StructuredDetail
		wantUserPath string
		wantIs       []error
		wantText     []string
		absent       []string
	}{
		{
			name:      "empty WINDSHARE_CONFIG_FILE",
			envPath:   "",
			wantKind:  FailureEmptyEnvPath,
			wantUsage: true,
			wantIs:    []error{ErrEmptyConfigFileEnv},
			wantText:  []string{ConfigFileEnvironment + " is set but empty"},
		},
		{
			name:      "missing explicit file",
			envPath:   missing,
			wantKind:  FailureNotFound,
			wantUsage: true,
			wantIs:    []error{os.ErrNotExist},
			wantText:  []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", missing},
		},
		{
			name:      "missing path with hash stays intact",
			envPath:   hashMissing,
			wantKind:  FailureNotFound,
			wantUsage: true,
			wantIs:    []error{os.ErrNotExist},
			wantText:  []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", hashMissing},
		},
		{
			name:      "corrupt file under path with hash stays intact",
			envPath:   hashCorrupt,
			wantKind:  FailureInvalidContent,
			wantUsage: true,
			wantIs:    []error{ErrConfig},
			wantText:  []string{"invalid sharing configuration; edit " + hashCorrupt + " (from " + ConfigFileEnvironment + ") and retry"},
			absent:    []string{leakedAccessKey},
		},
		{
			name:      "configured path is a directory",
			envPath:   directory,
			wantKind:  FailureNotRegularFile,
			wantUsage: false,
			wantIs:    []error{statefile.ErrNotRegularFile},
			wantText:  []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", directory, "path must be a regular file"},
		},
		{
			name:      "configured path parent is a regular file",
			envPath:   filepath.Join(parentFile, "config.json"),
			wantKind:  FailureNotDirectory,
			wantUsage: false,
			wantIs:    []error{statefile.ErrParentNotDirectory},
			wantText:  []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", filepath.Join(parentFile, "config.json"), "parent path is not a directory"},
		},
		{
			name:      "configured path nested under regular file ancestor",
			envPath:   filepath.Join(parentFile, "nested", "config.json"),
			wantKind:  FailureNotDirectory,
			wantUsage: false,
			wantIs:    []error{statefile.ErrParentNotDirectory},
			wantText:  []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", filepath.Join(parentFile, "nested", "config.json"), "parent path is not a directory"},
		},
		{
			name:       "invalid bootstrap node names configured file and structured reason",
			envPath:    invalidBootstrap,
			wantKind:   FailureInvalidContent,
			wantUsage:  true,
			wantDetail: StructuredDetail{Reason: ReasonInvalidBootstrapNode},
			wantIs:     []error{ErrConfig},
			wantText:   []string{"invalid sharing configuration: invalid bootstrap node", invalidBootstrap, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:       "invalid front_url names configured file and structured reason",
			envPath:    invalidFront,
			wantKind:   FailureInvalidFront,
			wantUsage:  true,
			wantDetail: StructuredDetail{Reason: ReasonFrontendURLFormat},
			wantIs:     []error{ErrConfig, ErrFrontURL},
			wantText:   []string{"invalid frontend URL", invalidFront, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:       "invalid relay numeric host extracts field and reason arg",
			envPath:    invalidRelay,
			wantKind:   FailureInvalidRelay,
			wantUsage:  true,
			wantDetail: StructuredDetail{Field: "profiles[0].url", Reason: ReasonRelayNumericHost, ReasonArg: "relay.123"},
			wantIs:     []error{ErrConfig, ErrRelayURL},
			wantText:   []string{"profiles[0].url", "relay.123", invalidRelay, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:       "repeated member extracts location member and case-insensitive reason",
			envPath:    repeatedCase,
			wantKind:   FailureRepeatedMember,
			wantUsage:  true,
			wantDetail: StructuredDetail{Field: "profiles[0]", Member: "URL", Reason: ReasonRepeatedCaseInsensitive},
			wantIs:     []error{ErrConfig, ErrRepeatedMember},
			wantText:   []string{`member "URL"`, "profiles[0]", repeatedCase, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:       "oversized 70 KiB file",
			envPath:    oversizedSmall,
			wantKind:   FailureOversized,
			wantUsage:  true,
			wantDetail: StructuredDetail{ReasonArg: "64"},
			wantIs:     []error{ErrConfig},
			wantText:   []string{"invalid sharing configuration: exceeds maximum size of 64 KiB", oversizedSmall, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:       "oversized 300 KiB file beyond statefile record limit",
			envPath:    oversizedLarge,
			wantKind:   FailureOversized,
			wantUsage:  true,
			wantDetail: StructuredDetail{ReasonArg: "64"},
			wantIs:     []error{ErrConfig, statefile.ErrRecordTooLarge},
			wantText:   []string{"invalid sharing configuration: exceeds maximum size of 64 KiB", oversizedLarge, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:         "corrupt pending state commit points directly to commit.json",
			envPath:      corruptCommitConfig,
			wantKind:     FailureCorruptCommit,
			wantUsage:    false,
			wantUserPath: commitPath,
			wantIs:       []error{statefile.ErrCorruptCommit},
			wantText:     []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", commitPath, "pending state commit is invalid"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(ConfigFileEnvironment, test.envPath)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() succeeded for %q", test.envPath)
			}
			desc, ok := DescribeError(err)
			if !ok || desc.Op != OpLoad || desc.Kind != test.wantKind || desc.Origin != OriginEnvironment {
				t.Fatalf("DescribeError(%v) = (%+v, %v), want op=load kind=%q origin=environment", err, desc, ok, test.wantKind)
			}
			if gotUsage := IsUsageError(err); gotUsage != test.wantUsage {
				t.Errorf("IsUsageError(%v) = %v, want %v", err, gotUsage, test.wantUsage)
			}
			if test.wantDetail != (StructuredDetail{}) {
				if gotDetail := desc.Detail(); gotDetail != test.wantDetail {
					t.Errorf("Detail() = %+v, want %+v", gotDetail, test.wantDetail)
				}
			}
			if test.wantUserPath != "" && desc.UserPath() != test.wantUserPath {
				t.Errorf("UserPath() = %q, want %q", desc.UserPath(), test.wantUserPath)
			}
			for _, target := range test.wantIs {
				if !errors.Is(err, target) {
					t.Errorf("Load() error %q does not match %v", err, target)
				}
			}
			got := err.Error()
			for _, want := range test.wantText {
				if !strings.Contains(got, want) {
					t.Errorf("error=%q does not contain %q", got, want)
				}
			}
			for _, absent := range test.absent {
				if strings.Contains(got, absent) {
					t.Errorf("error=%q unexpectedly contains %q", got, absent)
				}
			}
			if formatted := FormatLoadError(err); formatted != got {
				t.Errorf("FormatLoadError(err)=%q != err.Error()=%q", formatted, got)
			}
		})
	}

	// FileStore.Update and Save report OpSave (never "cannot load") on storage errors.
	t.Run("store update wraps parent not directory with save op and origin", func(t *testing.T) {
		blocked := filepath.Join(parentFile, "config.json")
		t.Setenv(ConfigFileEnvironment, blocked)
		_, err := (FileStore{}).Update(context.Background(), func(*Config) error { return nil })
		desc, ok := DescribeError(err)
		if !ok || desc.Op != OpSave || desc.Kind != FailureNotDirectory || desc.Origin != OriginEnvironment || !errors.Is(err, statefile.ErrParentNotDirectory) {
			t.Fatalf("Update() = %v (desc=%+v ok=%v)", err, desc, ok)
		}
		if !strings.Contains(err.Error(), "cannot save sharing configuration to "+ConfigFileEnvironment+":") || !strings.Contains(err.Error(), "parent path is not a directory") {
			t.Fatalf("Update() error lost save op, cause, or origin: %q", err.Error())
		}
	})

	t.Run("save to directory reports save op and not regular file", func(t *testing.T) {
		t.Setenv(ConfigFileEnvironment, directory)
		err := Replace(Config{Profiles: []relayprofile.Candidate{}})
		desc, ok := DescribeError(err)
		if !ok || desc.Op != OpSave || desc.Kind != FailureNotRegularFile || desc.Origin != OriginEnvironment || !errors.Is(err, statefile.ErrNotRegularFile) {
			t.Fatalf("Replace(dir) = %v (desc=%+v ok=%v)", err, desc, ok)
		}
		if got := err.Error(); !strings.Contains(got, "cannot save sharing configuration to "+ConfigFileEnvironment+":") || !strings.Contains(got, "destination must be a regular file") {
			t.Fatalf("Replace(dir).Error() = %q", got)
		}
		if formatted := FormatSaveError(err); formatted != err.Error() {
			t.Fatalf("FormatSaveError(dir) = %q != err.Error() = %q", formatted, err.Error())
		}
	})

	t.Run("update exceeding 64 KiB wraps as save oversized ConfigError", func(t *testing.T) {
		path := filepath.Join(root, "grow-oversized.json")
		t.Setenv(ConfigFileEnvironment, path)
		_, err := (FileStore{}).Update(context.Background(), func(cfg *Config) error {
			cfg.Profiles = make([]relayprofile.Candidate, 0, MaximumProfiles)
			for i := range MaximumProfiles {
				cfg.Profiles = append(cfg.Profiles, relayprofile.Candidate{
					PublicURL: fmt.Sprintf("https://relay-%02d.example", i),
					AccessKey: strings.Repeat("k", 1100),
				})
			}
			return nil
		})
		desc, ok := DescribeError(err)
		if !ok || desc.Op != OpSave || desc.Kind != FailureOversized || desc.Origin != OriginEnvironment || !IsUsageError(err) {
			t.Fatalf("Update(oversized) = %v (desc=%+v ok=%v)", err, desc, ok)
		}
		if strings.Contains(err.Error(), "edit ") {
			t.Fatalf("save oversized error should not tell caller to edit existing file: %q", err.Error())
		}
	})

	t.Run("sidecar state file blocking commit points at failing sidecar path", func(t *testing.T) {
		cfgPath := filepath.Join(root, "sidecar-blocked.json")
		if err := os.WriteFile(statefile.StateDirectory(cfgPath), []byte("not-a-dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(ConfigFileEnvironment, cfgPath)
		err := Replace(Config{Profiles: []relayprofile.Candidate{{
			PublicURL: "https://native.example",
			AccessKey: "owner-key",
			Role:      relayprofile.Owner,
			Node:      relayprofile.NodeIdentity{Platform: "native", NodeKey: "test-node"},
		}}})
		desc, ok := DescribeError(err)
		if !ok || desc.Op != OpSave || desc.Kind != FailureNotDirectory || !errors.Is(err, statefile.ErrParentNotDirectory) {
			t.Fatalf("Replace(sidecar blocked) = %v (desc=%+v ok=%v)", err, desc, ok)
		}
		if desc.TargetPath() == cfgPath || !strings.Contains(desc.TargetPath(), statefile.StateDirectory(cfgPath)) {
			t.Fatalf("sidecar parent error misattributed to config.json: target=%q user=%q", desc.TargetPath(), desc.UserPath())
		}
	})

	t.Run("link error and bare errno preserve kind reason and CLI cause", func(t *testing.T) {
		renamePerm := wrapConfigError("/tmp/cfg.json", OriginDefault, OpSave, &os.LinkError{
			Op: "rename", Old: "/tmp/.state-abc", New: "/tmp/cfg.json", Err: fs.ErrPermission,
		})
		desc, ok := DescribeError(renamePerm)
		if !ok || desc.Op != OpSave || desc.Kind != FailurePermission {
			t.Fatalf("LinkError(permission) desc = (%+v, %v), want OpSave FailurePermission", desc, ok)
		}
		if got := FormatSaveError(renamePerm); !strings.Contains(got, "rename") || !strings.Contains(got, fs.ErrPermission.Error()) {
			t.Fatalf("LinkError(permission) CLI text lost op or cause: %q", got)
		}

		bareErrno := wrapConfigError("/tmp/cfg.json", OriginDefault, OpSave, syscall.EACCES)
		desc, ok = DescribeError(bareErrno)
		if !ok || desc.Kind != FailurePermission {
			t.Fatalf("bare EACCES desc = (%+v, %v), want FailurePermission", desc, ok)
		}
		if got := FormatSaveError(bareErrno); !strings.Contains(got, syscall.EACCES.Error()) {
			t.Fatalf("bare EACCES CLI text lost errno cause: %q", got)
		}
	})

	t.Run("FormatSaveError preserves OpLoad on existing load ConfigError", func(t *testing.T) {
		loadErr := wrapConfigError(hashCorrupt, OriginEnvironment, OpLoad, ErrConfig)
		got := FormatSaveError(loadErr)
		if !strings.Contains(got, hashCorrupt) || !strings.Contains(got, "edit ") {
			t.Fatalf("FormatSaveError clobbered OpLoad on ConfigError: %q", got)
		}
	})

	t.Run("save oversized wraps as ConfigError and save NotFound is not a usage error", func(t *testing.T) {
		path := filepath.Join(root, "save-oversized.json")
		t.Setenv(ConfigFileEnvironment, path)
		huge := Config{Profiles: make([]relayprofile.Candidate, 0, MaximumProfiles)}
		for i := range MaximumProfiles {
			huge.Profiles = append(huge.Profiles, relayprofile.Candidate{
				PublicURL: fmt.Sprintf("https://relay-%02d.example", i),
				AccessKey: strings.Repeat("k", 1100),
			})
		}
		err := Replace(huge)
		desc, ok := DescribeError(err)
		if !ok || desc.Op != OpSave || desc.Kind != FailureOversized || desc.Origin != OriginEnvironment || desc.Path != path || !IsUsageError(err) {
			t.Fatalf("Replace(oversized) = %v (desc=%+v ok=%v)", err, desc, ok)
		}

		saveNotFound := wrapConfigError(path, OriginEnvironment, OpSave, &os.LinkError{
			Op: "rename", Old: filepath.Join(root, ".state-abc"), New: path, Err: fs.ErrNotExist,
		})
		if IsUsageError(saveNotFound) {
			t.Fatalf("OpSave FailureNotFound wrongly classified as usage error: %v", saveNotFound)
		}
	})

	t.Run("joined LinkError and cleanup PathError keeps primary rename failure", func(t *testing.T) {
		primary := &os.LinkError{Op: "rename", Old: "/tmp/.state-abc", New: "/tmp/cfg.json", Err: fs.ErrPermission}
		cleanup := &fs.PathError{Op: "remove", Path: "/tmp/.state-abc", Err: syscall.EIO}
		joined := wrapConfigError("/tmp/cfg.json", OriginDefault, OpSave, errors.Join(primary, cleanup))
		desc, ok := DescribeError(joined)
		if !ok || desc.Kind != FailurePermission {
			t.Fatalf("joined rename+remove desc = (%+v, %v), want FailurePermission", desc, ok)
		}
		if got := FormatSaveError(joined); !strings.Contains(got, "rename") || strings.Contains(got, "remove") {
			t.Fatalf("joined rename+remove picked secondary cleanup op: %q", got)
		}
	})

	t.Run("relay domain rejections and preference errors stay outside ErrConfig and FailureInvalidContent", func(t *testing.T) {
		for _, domainErr := range []error{ErrRelayIdentityChanged, ErrProfileLimitReached} {
			if errors.Is(domainErr, ErrConfig) || IsUsageError(domainErr) {
				t.Fatalf("domain error %v should not match ErrConfig or IsUsageError", domainErr)
			}
			if desc, ok := DescribeError(domainErr); ok {
				t.Fatalf("DescribeError(%v) = %+v, want ok=false", domainErr, desc)
			}
		}
		var cfg Config
		prefErr := (PreferenceEdit{Action: "mode", Value: "bogus"}).Apply(&cfg)
		if !errors.Is(prefErr, ErrInvalidPreference) || errors.Is(prefErr, ErrConfig) || IsUsageError(prefErr) {
			t.Fatalf("PreferenceEdit error = %v, want ErrInvalidPreference without ErrConfig", prefErr)
		}
	})
}

func TestDefaultConfigLoadErrorNamesFileWithoutMentioningEnvVar(t *testing.T) {
	configRoot := t.TempDir()
	t.Setenv("APPDATA", configRoot)
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	if runtime.GOOS == "darwin" {
		t.Setenv("HOME", configRoot)
	}
	t.Setenv(ConfigFileEnvironment, "")
	if err := os.Unsetenv(ConfigFileEnvironment); err != nil {
		t.Fatal(err)
	}
	defaultPath, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(defaultPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defaultPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, loadErr := Load()
	if !errors.Is(loadErr, ErrConfig) {
		t.Fatalf("Load()=%v, want ErrConfig", loadErr)
	}
	cfgStruct, ok := errors.AsType[*ConfigError](loadErr)
	if !ok || cfgStruct.Op != OpLoad || cfgStruct.Origin != OriginDefault || cfgStruct.Path != defaultPath {
		t.Fatalf("ConfigError = %+v, want Op=load Origin=default Path=%q", cfgStruct, defaultPath)
	}
	got := loadErr.Error()
	if !strings.Contains(got, defaultPath) {
		t.Fatalf("default config error missing path %q: %q", defaultPath, got)
	}
	if strings.Contains(got, ConfigFileEnvironment) {
		t.Fatalf("default config error unnecessarily mentioned %s: %q", ConfigFileEnvironment, got)
	}

	explicitStore := FileStore{Path: defaultPath}
	_, explicitErr := explicitStore.Load()
	explicitStruct, ok := errors.AsType[*ConfigError](explicitErr)
	if !ok || explicitStruct.Origin != OriginExplicit {
		t.Fatalf("explicit FileStore ConfigError = %+v, want Origin=explicit", explicitStruct)
	}
}

func TestEmptyEnvPathRejectedConsistentlyAcrossPathAndStore(t *testing.T) {
	t.Setenv(ConfigFileEnvironment, "")
	if _, err := Path(); !errors.Is(err, ErrEmptyConfigFileEnv) {
		t.Fatalf("Path() = %v, want ErrEmptyConfigFileEnv", err)
	}
	if _, err := Load(); !errors.Is(err, ErrEmptyConfigFileEnv) {
		t.Fatalf("Load() = %v, want ErrEmptyConfigFileEnv", err)
	}
	if _, err := (FileStore{}).Load(); !errors.Is(err, ErrEmptyConfigFileEnv) {
		t.Fatalf("FileStore.Load() = %v, want ErrEmptyConfigFileEnv", err)
	}
	if _, err := (FileStore{}).Location(); !errors.Is(err, ErrEmptyConfigFileEnv) {
		t.Fatalf("FileStore.Location() = %v, want ErrEmptyConfigFileEnv", err)
	}
	if err := Replace(Config{Profiles: nil}); !errors.Is(err, ErrConfig) {
		t.Fatalf("invalid config Replace() = %v, want ErrConfig before destination check", err)
	}
	if err := Replace(emptyConfig()); !errors.Is(err, ErrEmptyConfigFileEnv) {
		t.Fatalf("Replace() = %v, want ErrEmptyConfigFileEnv", err)
	}
}

func TestFormatLoadErrorIsPureAndKeepsUntrustedWrappersOpaque(t *testing.T) {
	// Even with WINDSHARE_CONFIG_FILE="" set in the ambient environment,
	// FormatLoadError must never inspect process environment state.
	t.Setenv(ConfigFileEnvironment, "")

	const secret = "private-error-token"
	if got := FormatLoadError(errors.New(secret)); strings.Contains(got, secret) || strings.Contains(got, "set but empty") {
		t.Fatalf("arbitrary error leaked secret or misattributed empty env: %q", got)
	}
	if got := FormatSaveError(errors.New(secret)); strings.Contains(got, secret) || !strings.Contains(got, ConfigFileEnvironment) {
		t.Fatalf("FormatSaveError leaked secret or lost hint: %q", got)
	}

	// External wrappers around EVERY validation sentinel must never leak outer text.
	for _, sentinel := range []error{ErrConfig, ErrFrontURL, ErrRelayURL, ErrRepeatedMember} {
		wrapped := fmt.Errorf("%w: %s", sentinel, secret)
		if got := FormatLoadError(wrapped); strings.Contains(got, secret) {
			t.Fatalf("FormatLoadError(%v) leaked secret: %q", sentinel, got)
		}
		if got := SafeValidationMessage(wrapped); strings.Contains(got, secret) {
			t.Fatalf("SafeValidationMessage(%v) leaked secret: %q", sentinel, got)
		}
		wrappedCfg := &ConfigError{Op: OpLoad, Path: "/tmp/cfg.json", Origin: OriginDefault, Cause: wrapped}
		if got := wrappedCfg.Error(); strings.Contains(got, secret) || !strings.Contains(got, "/tmp/cfg.json") {
			t.Fatalf("ConfigError(%v) leaked secret or lost path: %q", sentinel, got)
		}
	}

	// Wrapped filesystem sentinel and hostile Op must not leak outer text.
	wrappedNotExist := &fs.PathError{Op: "evil " + secret, Path: "/tmp/cfg.json", Err: fmt.Errorf("%w: %s", fs.ErrNotExist, secret)}
	if got := FormatLoadError(wrappedNotExist); strings.Contains(got, secret) || !strings.Contains(got, fs.ErrNotExist.Error()) {
		t.Fatalf("wrapped fs.PathError leaked secret or lost cause: %q", got)
	}

	// ConfigError.Path stays raw while Error() escapes control and line/paragraph separator runes.
	for _, rawEvil := range []string{"/tmp/evil\x1b[31m\n.json", "/tmp/sep\u2028\u2029.json"} {
		wrappedEvil := wrapConfigError(rawEvil, OriginDefault, OpLoad, ErrConfig)
		cfgStruct, ok := errors.AsType[*ConfigError](wrappedEvil)
		if !ok || !strings.ContainsAny(cfgStruct.Path, "\x1b\u2028") {
			t.Fatalf("ConfigError.Path did not preserve raw path: %+v", cfgStruct)
		}
		if got := wrappedEvil.Error(); strings.ContainsAny(got, "\x1b\n\u2028\u2029") {
			t.Fatalf("unsafe characters in path were not escaped on render: %q", got)
		}
	}

	// UserPath hides internal .lock and .state-* sidecar paths behind config.json,
	// while TargetPath hides ephemeral .state-* staging files.
	lockErr := ConfigError{
		Op:         OpSave,
		Kind:       FailurePermission,
		Path:       "/tmp/windshare/config.json",
		FailedPath: "/tmp/windshare/config.json.lock",
	}
	if lockErr.UserPath() != "/tmp/windshare/config.json" || lockErr.TargetPath() != "/tmp/windshare/config.json.lock" {
		t.Fatalf("lock path projection = user:%q target:%q", lockErr.UserPath(), lockErr.TargetPath())
	}
	stagingErr := ConfigError{
		Op:         OpSave,
		Kind:       FailureStorageIO,
		Path:       "/tmp/windshare/config.json",
		FailedPath: "/tmp/windshare/.state-random123",
	}
	if stagingErr.UserPath() != "/tmp/windshare/config.json" || stagingErr.TargetPath() != "/tmp/windshare/config.json" {
		t.Fatalf("staging path projection = user:%q target:%q", stagingErr.UserPath(), stagingErr.TargetPath())
	}

	// DescribeError matches classifyCause precedence when a PathError wraps a state sentinel.
	commitPathErr := &fs.PathError{Op: "read", Path: "/tmp/cfg.json.state/commit.json", Err: statefile.ErrCorruptCommit}
	if desc, ok := DescribeError(commitPathErr); !ok || desc.Kind != FailureCorruptCommit || desc.UserPath() != "/tmp/cfg.json.state/commit.json" {
		t.Fatalf("DescribeError(commitPathErr) = (%+v, %v), want FailureCorruptCommit", desc, ok)
	}

	// Genuine package-authored validator diagnostics stay intact.
	tooMany := ValidateBootstrapNodes(make([]string, MaximumBootstrapNodes+1))
	if got := FormatLoadError(tooMany); got != "invalid sharing configuration: too many bootstrap nodes" {
		t.Fatalf("validator diagnostic lost: %q", got)
	}
	if diag, ok := ValidationDiagnostic(tooMany); !ok || diag != "invalid sharing configuration: too many bootstrap nodes" {
		t.Fatalf("ValidationDiagnostic(tooMany) = (%q, %v)", diag, ok)
	}
	if diag, ok := ValidationDiagnostic(fmt.Errorf("%w: %s", ErrConfig, secret)); ok || diag != "" {
		t.Fatalf("ValidationDiagnostic trusted external wrapper: (%q, %v)", diag, ok)
	}
}
