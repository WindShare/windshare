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
	"testing"

	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestLoadDiagnosticsPreserveKindOriginPathAndSafety(t *testing.T) {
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
		name     string
		envPath  string
		wantKind LoadFailureKind
		wantIs   []error
		wantText []string
		absent   []string
	}{
		{
			name:     "empty WINDSHARE_CONFIG_FILE",
			envPath:  "",
			wantKind: FailureEmptyEnvPath,
			wantIs:   []error{ErrEmptyConfigFileEnv},
			wantText: []string{ConfigFileEnvironment + " is set but empty"},
		},
		{
			name:     "missing explicit file",
			envPath:  missing,
			wantKind: FailureNotFound,
			wantIs:   []error{os.ErrNotExist},
			wantText: []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", missing},
		},
		{
			name:     "missing path with hash stays intact",
			envPath:  hashMissing,
			wantKind: FailureNotFound,
			wantIs:   []error{os.ErrNotExist},
			wantText: []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", hashMissing},
		},
		{
			name:     "corrupt file under path with hash stays intact",
			envPath:  hashCorrupt,
			wantKind: FailureInvalidContent,
			wantIs:   []error{ErrConfig},
			wantText: []string{"invalid sharing configuration; edit " + hashCorrupt + " (from " + ConfigFileEnvironment + ") and retry"},
			absent:   []string{leakedAccessKey},
		},
		{
			name:     "configured path is a directory",
			envPath:  directory,
			wantKind: FailureUnreadable,
			wantText: []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", directory},
		},
		{
			name:     "invalid bootstrap node names configured file",
			envPath:  invalidBootstrap,
			wantKind: FailureInvalidContent,
			wantIs:   []error{ErrConfig},
			wantText: []string{"invalid sharing configuration: invalid bootstrap node", invalidBootstrap, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:     "invalid front_url names configured file",
			envPath:  invalidFront,
			wantKind: FailureInvalidFront,
			wantIs:   []error{ErrConfig, ErrFrontURL},
			wantText: []string{"invalid frontend URL", invalidFront, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:     "oversized 70 KiB file",
			envPath:  oversizedSmall,
			wantKind: FailureOversized,
			wantIs:   []error{ErrConfig},
			wantText: []string{"invalid sharing configuration: exceeds maximum size of 64 KiB", oversizedSmall, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:     "oversized 300 KiB file beyond statefile record limit",
			envPath:  oversizedLarge,
			wantKind: FailureOversized,
			wantIs:   []error{ErrConfig, statefile.ErrRecordTooLarge},
			wantText: []string{"invalid sharing configuration: exceeds maximum size of 64 KiB", oversizedLarge, "(from " + ConfigFileEnvironment + ")"},
		},
		{
			name:     "corrupt pending state commit preserves cause",
			envPath:  corruptCommitConfig,
			wantKind: FailureCorruptCommit,
			wantIs:   []error{statefile.ErrCorruptCommit},
			wantText: []string{"cannot load sharing configuration from " + ConfigFileEnvironment + ":", corruptCommitConfig, "pending state commit is invalid"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(ConfigFileEnvironment, test.envPath)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() succeeded for %q", test.envPath)
			}
			desc, ok := DescribeLoadError(err)
			if !ok || desc.Kind != test.wantKind || desc.Origin != OriginEnvironment {
				t.Fatalf("DescribeLoadError(%v) = (%+v, %v), want kind=%q origin=environment", err, desc, ok, test.wantKind)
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

	// FileStore.Update and Save wrap outer statefile errors (parent-not-directory / directory destination).
	t.Run("store update wraps parent not directory with origin", func(t *testing.T) {
		blocked := filepath.Join(parentFile, "config.json")
		t.Setenv(ConfigFileEnvironment, blocked)
		_, err := (FileStore{}).Update(context.Background(), func(*Config) error { return nil })
		desc, ok := DescribeLoadError(err)
		if !ok || desc.Kind != FailureNotDirectory || desc.Origin != OriginEnvironment || !errors.Is(err, statefile.ErrParentNotDirectory) {
			t.Fatalf("Update() = %v (desc=%+v ok=%v)", err, desc, ok)
		}
		if !strings.Contains(err.Error(), "parent path is not a directory") || !strings.Contains(err.Error(), ConfigFileEnvironment) {
			t.Fatalf("Update() error lost cause or origin: %q", err.Error())
		}
	})

	t.Run("save to directory reports destination not regular", func(t *testing.T) {
		t.Setenv(ConfigFileEnvironment, directory)
		err := Save(Config{Profiles: []relayprofile.Candidate{}})
		desc, ok := DescribeLoadError(err)
		if !ok || desc.Kind != FailureDestinationNotRegular || desc.Origin != OriginEnvironment || !errors.Is(err, statefile.ErrDestinationNotRegular) {
			t.Fatalf("Save(dir) = %v (desc=%+v ok=%v)", err, desc, ok)
		}
		if formatted := FormatSaveError(err); !strings.Contains(formatted, "cannot save sharing configuration from "+ConfigFileEnvironment+":") || !strings.Contains(formatted, "destination must be a regular file") {
			t.Fatalf("FormatSaveError(dir) = %q", formatted)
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
	loadStruct, ok := errors.AsType[*LoadError](loadErr)
	if !ok || loadStruct.Origin != OriginDefault || loadStruct.Path != defaultPath {
		t.Fatalf("LoadError = %+v, want Origin=default Path=%q", loadStruct, defaultPath)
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
	explicitStruct, ok := errors.AsType[*LoadError](explicitErr)
	if !ok || explicitStruct.Origin != OriginExplicit {
		t.Fatalf("explicit FileStore LoadError = %+v, want Origin=explicit", explicitStruct)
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
	if err := Save(Config{Profiles: nil}); !errors.Is(err, ErrConfig) {
		t.Fatalf("invalid config Save() = %v, want ErrConfig before destination check", err)
	}
	if err := Save(emptyConfig()); !errors.Is(err, ErrEmptyConfigFileEnv) {
		t.Fatalf("Save() = %v, want ErrEmptyConfigFileEnv", err)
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
		wrappedLoad := &LoadError{Path: "/tmp/cfg.json", Origin: OriginDefault, Cause: wrapped}
		if got := wrappedLoad.Error(); strings.Contains(got, secret) || !strings.Contains(got, "/tmp/cfg.json") {
			t.Fatalf("LoadError(%v) leaked secret or lost path: %q", sentinel, got)
		}
	}

	// Wrapped filesystem sentinel and hostile Op must not leak outer text.
	wrappedNotExist := &fs.PathError{Op: "evil " + secret, Path: "/tmp/cfg.json", Err: fmt.Errorf("%w: %s", fs.ErrNotExist, secret)}
	if got := FormatLoadError(wrappedNotExist); strings.Contains(got, secret) || !strings.Contains(got, fs.ErrNotExist.Error()) {
		t.Fatalf("wrapped fs.PathError leaked secret or lost cause: %q", got)
	}

	// LoadError.Path stays raw while Error() escapes terminal control characters.
	rawEvil := "/tmp/evil\x1b[31m\n.json"
	wrappedEvil := wrapLoadError(rawEvil, OriginDefault, ErrConfig)
	loadStruct, ok := errors.AsType[*LoadError](wrappedEvil)
	if !ok || !strings.Contains(loadStruct.Path, "\x1b") {
		t.Fatalf("LoadError.Path did not preserve raw path: %+v", loadStruct)
	}
	if got := wrappedEvil.Error(); strings.ContainsAny(got, "\x1b\n") || !strings.Contains(got, `\x1b`) {
		t.Fatalf("control characters in path were not escaped on render: %q", got)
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
