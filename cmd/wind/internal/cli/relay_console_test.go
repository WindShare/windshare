package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHeadlessConsoleApprovalRequiresExactOrigin(t *testing.T) {
	const relay = "https://relay.example"
	const console = "https://console.example"
	for _, tc := range []struct {
		name, trusted       string
		wantExit, wantPosts int
	}{
		{"absent", "", ExitFailure, 0},
		{"changed port", console + ":8443", ExitFailure, 0},
		{"approved", "https://CONSOLE.example:443/", ExitOK, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
				}
				var response any
				switch r.URL.Path {
				case "/.well-known/windshare":
					response = map[string]any{"version": 1, "access": "restricted", "relay_url": relay, "console_url": console}
				case "/api/enrollments":
					response = map[string]any{"enrollment_id": "id", "user_code": "PAIR", "verification_uri_complete": console + "/?code=PAIR", "interval_ms": 1000, "expires_at": time.Now().Add(time.Minute).UnixMilli()}
				case "/api/enrollments/claim":
					response = map[string]string{"credential_id": "id", "access_key": "key"}
				case "/api/enrollments/installed":
					response = struct{}{}
				default:
					t.Error(r.URL)
				}
				if err := json.NewEncoder(w).Encode(response); err != nil {
					t.Error(err)
				}
			}))
			client := server.Client()
			app, _, stderr := newRelayTestApp(t, client)
			app.Stdin = strings.NewReader("yes\n")
			app.openBrowser = func(context.Context, string) error { t.Error("unexpected browser"); return nil }
			args := []string{"relay", "onboard", relay, "--no-browser", "--name", "cli-device"}
			if tc.trusted != "" {
				args = append(args, "--trust-console", tc.trusted)
			}
			if exit := app.Run(t.Context(), args); exit != tc.wantExit || int(posts.Load()) != tc.wantPosts {
				t.Fatalf("exit=%d posts=%d stderr=%q", exit, posts.Load(), stderr.String())
			}
			if tc.wantExit == ExitOK {
				args[len(args)-1] = console + ":8443"
				if exit := app.Run(t.Context(), args); exit != ExitFailure || int(posts.Load()) != tc.wantPosts {
					t.Fatalf("remembered approval overrode explicit port: exit=%d posts=%d stderr=%q", exit, posts.Load(), stderr.String())
				}
			}
		})
	}
}

// Real listeners exercise the two origins with the production HTTP clients.
func TestLoopbackConsoleOnSeparatePort(t *testing.T) {
	var posts atomic.Int32
	console := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		var reply any
		switch r.URL.Path {
		case "/api/enrollments":
			reply = map[string]any{"enrollment_id": "id", "user_code": "PAIR", "verification_uri_complete": "http://" + r.Host + "/?code=PAIR", "interval_ms": 1000, "expires_at": time.Now().Add(time.Minute).UnixMilli()}
		case "/api/enrollments/claim":
			reply = map[string]string{"credential_id": "id", "access_key": "key"}
		case "/api/enrollments/installed":
			reply = struct{}{}
		default:
			t.Error(r.URL)
		}
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			t.Error(err)
		}
	}))
	defer console.Close()
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/windshare" {
			t.Error(r.URL)
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"version": 1, "access": "restricted", "relay_url": "http://" + r.Host, "console_url": console.URL}); err != nil {
			t.Error(err)
		}
	}))
	defer relay.Close()

	app, _, stderr := newRelayTestApp(t, nil)
	app.Stdin = strings.NewReader("")
	args := []string{"relay", "onboard", relay.URL, "--no-browser", "--name", "Laptop"}
	check := func(wantExit int, wantPosts int32, extra ...string) {
		t.Helper()
		stderr.Reset()
		if exit := app.Run(t.Context(), append(args, extra...)); exit != wantExit || posts.Load() != wantPosts {
			t.Fatalf("exit=%d posts=%d stderr=%q", exit, posts.Load(), stderr.String())
		}
	}
	check(ExitFailure, 0)
	check(ExitOK, 3, "--trust-console", console.URL)
	check(ExitOK, 6)
}
