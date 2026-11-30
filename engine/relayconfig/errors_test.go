package relayconfig

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine/internal/statefile"
)

func TestLoadDiagnosticsPreservePathOriginAndSafety(t *testing.T) {
	const leakedAccessKey = "wsak_test_access_key_must_not_appear"
	const capabilityKey = "capability-key-secret"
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

	pastedURL := "https://alice:topsecret@windshare.top/PB2dpB#" + capabilityKey

	for _, test := range []struct {
		name     string
		envPath  string
		wantIs   []error
		wantText []string
		absent   []string
	}{
		{
			name:     "empty WINDSHARE_CONFIG",
			envPath:  "",
			wantIs:   []error{ErrEmptyPath},
			wantText: []string{"WINDSHARE_CONFIG is set but empty"},
		},
		{
			name:     "missing explicit file",
			envPath:  missing,
			wantIs:   []error{os.ErrNotExist},
			wantText: []string{"cannot load sharing configuration from WINDSHARE_CONFIG:", missing},
		},
		{
			name:     "missing path with hash stays intact",
			envPath:  hashMissing,
			wantIs:   []error{os.ErrNotExist},
			wantText: []string{"cannot load sharing configuration from WINDSHARE_CONFIG:", hashMissing},
			absent:   []string{"#<redacted>"},
		},
		{
			name:     "corrupt file under path with hash stays intact",
			envPath:  hashCorrupt,
			wantIs:   []error{ErrConfig},
			wantText: []string{"invalid sharing configuration; edit " + hashCorrupt + " (from WINDSHARE_CONFIG) and retry"},
			absent:   []string{leakedAccessKey, "#<redacted>"},
		},
		{
			name:     "configured path is a directory",
			envPath:  directory,
			wantText: []string{"cannot load sharing configuration from WINDSHARE_CONFIG:", directory},
		},
		{
			name:     "invalid bootstrap node names configured file",
			envPath:  invalidBootstrap,
			wantIs:   []error{ErrConfig},
			wantText: []string{"invalid sharing configuration: invalid bootstrap node", invalidBootstrap, "(from WINDSHARE_CONFIG)"},
		},
		{
			name:     "invalid front_url names configured file",
			envPath:  invalidFront,
			wantIs:   []error{ErrConfig, ErrFrontURL},
			wantText: []string{"invalid frontend URL", invalidFront, "(from WINDSHARE_CONFIG)"},
		},
		{
			name:     "oversized 70 KiB file",
			envPath:  oversizedSmall,
			wantIs:   []error{ErrConfig},
			wantText: []string{"invalid sharing configuration: exceeds maximum size of 64 KiB", oversizedSmall, "(from WINDSHARE_CONFIG)"},
		},
		{
			name:     "oversized 300 KiB file beyond statefile record limit",
			envPath:  oversizedLarge,
			wantIs:   []error{ErrConfig, statefile.ErrRecordTooLarge},
			wantText: []string{"invalid sharing configuration: exceeds maximum size of 64 KiB", oversizedLarge, "(from WINDSHARE_CONFIG)"},
		},
		{
			name:     "pasted share URL redacts fragment and userinfo",
			envPath:  pastedURL,
			wantText: []string{"cannot load sharing configuration from WINDSHARE_CONFIG:", "https://<redacted>@windshare.top/PB2dpB#<redacted>"},
			absent:   []string{capabilityKey, "topsecret"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(PathEnvironment, test.envPath)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() succeeded for %q", test.envPath)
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
}

func TestDefaultConfigLoadErrorNamesFileWithoutMentioningEnvVar(t *testing.T) {
	configRoot := t.TempDir()
	t.Setenv("APPDATA", configRoot)
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	if runtime.GOOS == "darwin" {
		t.Setenv("HOME", configRoot)
	}
	t.Setenv(PathEnvironment, "")
	if err := os.Unsetenv(PathEnvironment); err != nil {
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
	if !ok || loadStruct.Explicit || loadStruct.Path != defaultPath {
		t.Fatalf("LoadError = %+v, want Explicit=false Path=%q", loadStruct, defaultPath)
	}
	got := loadErr.Error()
	if !strings.Contains(got, defaultPath) {
		t.Fatalf("default config error missing path %q: %q", defaultPath, got)
	}
	if strings.Contains(got, PathEnvironment) {
		t.Fatalf("default config error unnecessarily mentioned %s: %q", PathEnvironment, got)
	}
}

func TestEmptyEnvPathRejectedByStoreOperationsWhilePathStaysNonFatal(t *testing.T) {
	t.Setenv(PathEnvironment, "")
	path, err := Path()
	if err != nil || path != "" {
		t.Fatalf("Path() = (%q, %v), want (\"\", nil)", path, err)
	}
	if _, err := Load(); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("Load() = %v, want ErrEmptyPath", err)
	}
	if _, err := (FileStore{}).Load(); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("FileStore.Load() = %v, want ErrEmptyPath", err)
	}
	if _, err := (FileStore{}).Location(); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("FileStore.Location() = %v, want ErrEmptyPath", err)
	}
	if err := Save(Config{Profiles: nil}); !errors.Is(err, ErrConfig) {
		t.Fatalf("invalid config Save() = %v, want ErrConfig before destination check", err)
	}
	if err := Save(emptyConfig()); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("Save() = %v, want ErrEmptyPath", err)
	}
}

func TestFormatLoadErrorIsPureAndKeepsUntrustedWrappersOpaque(t *testing.T) {
	// Even with WINDSHARE_CONFIG="" set in the ambient environment, FormatLoadError
	// must never inspect process environment state or misattribute unrelated errors.
	t.Setenv(PathEnvironment, "")

	const secret = "private-error-token"
	if got := FormatLoadError(errors.New(secret)); strings.Contains(got, secret) || strings.Contains(got, "set but empty") {
		t.Fatalf("arbitrary error leaked secret or misattributed empty env: %q", got)
	}
	if got := FormatLoadError(ErrConfig); strings.Contains(got, "set but empty") || !strings.HasPrefix(got, ErrConfig.Error()) {
		t.Fatalf("bare ErrConfig produced unexpected diagnostic: %q", got)
	}
	// External wrapper mimicking the ErrConfig prefix must NOT be trusted verbatim.
	wrappedConfig := fmt.Errorf("%w: %s", ErrConfig, secret)
	if got := FormatLoadError(wrappedConfig); strings.Contains(got, secret) {
		t.Fatalf("arbitrary wrapper around ErrConfig leaked secret: %q", got)
	}
	wrappedLoadConfig := &LoadError{Path: "/tmp/cfg.json", Explicit: false, Cause: wrappedConfig}
	if got := wrappedLoadConfig.Error(); strings.Contains(got, secret) || !strings.Contains(got, "/tmp/cfg.json") {
		t.Fatalf("LoadError around arbitrary ErrConfig wrapper leaked secret or lost path: %q", got)
	}
	// Wrapped filesystem sentinel must emit only the sentinel message, never outer text.
	wrappedNotExist := &fs.PathError{Op: "open", Path: "/tmp/cfg.json", Err: fmt.Errorf("%w: %s", fs.ErrNotExist, secret)}
	if got := FormatLoadError(wrappedNotExist); strings.Contains(got, secret) || !strings.Contains(got, fs.ErrNotExist.Error()) {
		t.Fatalf("wrapped fs.ErrNotExist leaked secret or lost cause: %q", got)
	}
	// Control characters in paths must be quoted safely.
	controlPath := &LoadError{Path: "/tmp/evil\x1b[31m\n.json", Explicit: false, Cause: ErrConfig}
	if got := controlPath.Error(); strings.ContainsAny(got, "\x1b\n") || !strings.Contains(got, `\x1b`) {
		t.Fatalf("control characters in path were not escaped: %q", got)
	}
	// Genuine package-authored configDiagnosticError is preserved.
	tooMany := ValidateBootstrapNodes(make([]string, MaximumBootstrapNodes+1))
	if got := FormatLoadError(tooMany); got != "invalid sharing configuration: too many bootstrap nodes" {
		t.Fatalf("validator diagnostic lost: %q", got)
	}
}
