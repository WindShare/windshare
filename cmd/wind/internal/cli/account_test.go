package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
)

type failingAccountStore struct {
	err error
}

func (store failingAccountStore) Load(context.Context) (account.Record, error) {
	return account.Record{}, store.err
}

func (store failingAccountStore) Update(context.Context, func(account.Record) (account.Record, error)) (account.Record, error) {
	return account.Record{}, store.err
}

func TestRunAccountAvoidsTransferEngineLifecycle(t *testing.T) {
	t.Run("configured authority runs without engine or directory fetches", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		app := &App{
			Stdout: &stdout,
			Stderr: &stderr,
			Stdin:  strings.NewReader(""),
			engineConfig: engine.Config{
				// Invalid engine config proves engine.New is never called.
				CleanupTimeout: -1,
				Network: &networkconfig.Config{
					LinkHost: "https://front.example",
					Directory: networkdirectory.Config{
						Network: "test",
						Mirrors: []string{"https://mirror.example/.well-known/windshare-network"},
						Fetch: func(*http.Request) ([]byte, error) {
							t.Error("account command unexpectedly triggered directory refresh")
							return nil, errors.New("unexpected network fetch")
						},
					},
					Authority: &account.Config{
						URL:   "https://api.example",
						Root:  [32]byte{1},
						Store: &account.MemoryStore{},
					},
				},
			},
		}
		t.Cleanup(app.closeTerminalOutput)

		if code := app.Run(context.Background(), []string{"account", "status"}); code != ExitOK {
			t.Fatalf("account status exit=%d want=%d stderr=%q", code, ExitOK, stderr.String())
		}
		if app.application != nil {
			t.Fatal("account status unexpectedly initialized application engine")
		}
		if !strings.Contains(stderr.String(), "wind account register") {
			t.Fatalf("account status stderr=%q, want registration guidance", stderr.String())
		}
	})

	t.Run("unprovisioned network reports ErrNotConfigured without engine", func(t *testing.T) {
		t.Setenv(relayconfig.ConfigFileEnvironment, "")
		var stdout, stderr bytes.Buffer
		app := &App{
			Stdout: &stdout,
			Stderr: &stderr,
			Stdin:  strings.NewReader(""),
			engineConfig: engine.Config{
				CleanupTimeout: -1,
				Network:        &networkconfig.Config{LinkHost: "https://front.example"},
			},
		}
		t.Cleanup(app.closeTerminalOutput)

		if code := app.Run(context.Background(), []string{"account", "status"}); code != ExitFailure {
			t.Fatalf("account status(unprovisioned) exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
		}
		if app.application != nil {
			t.Fatal("unprovisioned account status unexpectedly initialized application engine")
		}
		if !strings.Contains(stderr.String(), account.ErrNotConfigured.Error()) {
			t.Fatalf("stderr=%q want %q", stderr.String(), account.ErrNotConfigured.Error())
		}
	})

	t.Run("wrapped ErrEmptyConfigFileEnv from custom store returns ExitUsage without leaking wrapper", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		app := &App{
			Stdout: &stdout,
			Stderr: &stderr,
			Stdin:  strings.NewReader(""),
			engineConfig: engine.Config{
				CleanupTimeout: -1,
				Network: &networkconfig.Config{
					Authority: &account.Config{
						URL:  "https://api.example",
						Root: [32]byte{1},
						Store: failingAccountStore{
							err: fmt.Errorf("secret-canary: %w: %w", account.ErrInvalidState, relayconfig.ErrEmptyConfigFileEnv),
						},
					},
				},
			},
		}
		t.Cleanup(app.closeTerminalOutput)

		if code := app.Run(context.Background(), []string{"account", "status"}); code != ExitUsage {
			t.Fatalf("account status(custom store empty env) exit=%d want=%d stderr=%q", code, ExitUsage, stderr.String())
		}
		if got := stderr.String(); !strings.Contains(got, relayconfig.ErrEmptyConfigFileEnv.Error()) || strings.Contains(got, "secret-canary") {
			t.Fatalf("stderr=%q", got)
		}
		if app.application != nil {
			t.Fatal("account status unexpectedly initialized application engine")
		}
	})

	t.Run("pre-injected engine keeps caller ownership and enforces ErrEmptyConfigFileEnv", func(t *testing.T) {
		application, err := engine.New(engine.Config{
			Network: &networkconfig.Config{
				Authority: &account.Config{
					URL:   "https://api.example",
					Root:  [32]byte{1},
					Store: account.UnavailableStore{Err: relayconfig.ErrEmptyConfigFileEnv},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if closeErr := application.Close(context.Background()); closeErr != nil {
				t.Errorf("close caller engine: %v", closeErr)
			}
		})

		var stdout, stderr bytes.Buffer
		app := &App{
			Stdout:      &stdout,
			Stderr:      &stderr,
			Stdin:       strings.NewReader(""),
			application: application,
		}
		t.Cleanup(app.closeTerminalOutput)

		if code := app.Run(context.Background(), []string{"account", "status"}); code != ExitUsage {
			t.Fatalf("account status(injected engine) exit=%d want=%d stderr=%q", code, ExitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), relayconfig.ErrEmptyConfigFileEnv.Error()) {
			t.Fatalf("stderr=%q", stderr.String())
		}
		if app.application != application {
			t.Fatal("runAccount cleared caller-owned application reference")
		}
	})

	t.Run("pre-injected engine without authority reports ErrNotConfigured without nil-interface panic", func(t *testing.T) {
		application, err := engine.New(engine.Config{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if closeErr := application.Close(context.Background()); closeErr != nil {
				t.Errorf("close caller engine: %v", closeErr)
			}
		})

		var stdout, stderr bytes.Buffer
		app := &App{
			Stdout:      &stdout,
			Stderr:      &stderr,
			Stdin:       strings.NewReader(""),
			application: application,
		}
		t.Cleanup(app.closeTerminalOutput)

		if code := app.Run(context.Background(), []string{"account", "status"}); code != ExitFailure {
			t.Fatalf("account status(injected engine without authority) exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
		}
		if !strings.Contains(stderr.String(), account.ErrNotConfigured.Error()) {
			t.Fatalf("stderr=%q want %q", stderr.String(), account.ErrNotConfigured.Error())
		}
		if app.application != application {
			t.Fatal("runAccount cleared caller-owned application reference")
		}
	})
}
