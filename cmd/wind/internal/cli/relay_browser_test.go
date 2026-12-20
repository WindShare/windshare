package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRelayOwnerOnlyApprovalOpensBrowserAndFallsBackOnError(t *testing.T) {
	const (
		relayURL   = "https://relay.example"
		approveURL = relayURL + "/?code=ABCD-EFGH"
	)
	for _, browserErr := range []error{nil, errors.New("no display")} {
		name := "opened"
		if browserErr != nil {
			name = "unavailable"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var response any
				switch request.URL.Path {
				case "/.well-known/windshare":
					response = map[string]any{"version": 1, "access": "restricted", "relay_url": relayURL, "console_url": relayURL}
				case "/api/enrollments":
					response = map[string]any{"enrollment_id": "enrollment", "user_code": "ABCD-EFGH",
						"verification_uri_complete": approveURL,
						"expires_at":                time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 5000}
				case "/api/enrollments/claim":
					response = map[string]string{"credential_id": "credential", "access_key": "owner-key"}
				case "/api/enrollments/installed":
					response = map[string]bool{"ok": true}
				default:
					t.Errorf("unexpected setup endpoint %s", request.URL.Path)
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				if err := json.NewEncoder(writer).Encode(response); err != nil {
					t.Error(err)
				}
			}))
			app, _, stderr := newRelayTestApp(t, server.Client())
			var opened []string
			app.openBrowser = func(_ context.Context, target string) error {
				opened = append(opened, target)
				return browserErr
			}
			if code := app.Run(t.Context(), []string{"relay", "onboard", relayURL, "--name", "CLI device"}); code != ExitOK {
				t.Fatalf("setup failed: exit=%d stderr=%q", code, stderr.String())
			}
			if !slices.Equal(opened, []string{approveURL}) {
				t.Fatalf("opened=%v, want [%s]", opened, approveURL)
			}
			out := stderr.String()
			if !strings.Contains(out, "Approve this device: "+approveURL) || !strings.Contains(out, "Device code: ABCD-EFGH") {
				t.Fatalf("missing owner approval prompt: %q", out)
			}
			const fallbackHint = "Open the approval URL on another device and confirm the code."
			if strings.Contains(out, fallbackHint) != (browserErr != nil) {
				t.Fatalf("fallback hint mismatch (browserErr=%v): %q", browserErr, out)
			}
			if browserErr != nil && strings.Index(out, fallbackHint) > strings.Index(out, "Relay saved: ") {
				t.Fatalf("fallback hint appeared after final result: %q", out)
			}
		})
	}
}

func TestRelayOwnerOnlyApprovalBlockingBrowserDoesNotBlockClaimPolling(t *testing.T) {
	const (
		relayURL   = "https://relay.example"
		approveURL = relayURL + "/?code=ABCD-EFGH"
	)
	browserStarted := make(chan struct{})
	var browserCanceled atomic.Bool
	server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var response any
		switch request.URL.Path {
		case "/.well-known/windshare":
			response = map[string]any{"version": 1, "access": "restricted", "relay_url": relayURL, "console_url": relayURL}
		case "/api/enrollments":
			response = map[string]any{"enrollment_id": "enrollment", "user_code": "ABCD-EFGH",
				"verification_uri_complete": approveURL,
				"expires_at":                time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 5000}
		case "/api/enrollments/claim":
			select {
			case <-browserStarted:
			case <-request.Context().Done():
				return
			}
			if browserCanceled.Load() {
				t.Error("browser launcher was cancelled before claim completed")
			}
			response = map[string]string{"credential_id": "credential", "access_key": "owner-key"}
		case "/api/enrollments/installed":
			response = map[string]bool{"ok": true}
		default:
			t.Errorf("unexpected setup endpoint %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewEncoder(writer).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	app, stdout, stderr := newRelayTestApp(t, server.Client())
	app.openBrowser = func(browserCtx context.Context, target string) error {
		if target != approveURL {
			t.Errorf("browser target = %q, want %q", target, approveURL)
		}
		close(browserStarted)
		<-browserCtx.Done()
		browserCanceled.Store(true)
		return browserCtx.Err()
	}
	if code := app.Run(t.Context(), []string{"relay", "add", relayURL, "--name", "CLI device"}); code != ExitOK {
		t.Fatalf("setup failed: exit=%d stderr=%q", code, stderr.String())
	}
	if !browserCanceled.Load() {
		t.Fatal("blocking browser launcher was not cancelled and joined before exit")
	}
	out := stderr.String()
	approveIdx := strings.Index(out, "Approve this device: "+approveURL)
	savedIdx := strings.Index(out, "Relay saved: "+relayURL)
	if stdout.Len() != 0 || approveIdx < 0 || savedIdx < 0 || approveIdx > savedIdx || !strings.Contains(out, "Device code: ABCD-EFGH") {
		t.Fatalf("unexpected output order: stdout=%q stderr=%q", stdout.String(), out)
	}
	if strings.Contains(out, "Open the approval URL on another device and confirm the code.") {
		t.Fatalf("cancelled browser launcher printed fallback hint: %q", out)
	}
}

func TestOpenRelayBrowserReturnsContextErrOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := openRelayBrowser(ctx, "https://relay.example/?code=ABCD-EFGH"); !errors.Is(err, context.Canceled) {
		t.Fatalf("openRelayBrowser(canceled) = %v, want context.Canceled", err)
	}
}
