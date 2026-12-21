package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

func approvalFixture(now time.Time) *browserPairing {
	return &browserPairing{
		installTarget: installTarget{
			claimAuthority: claimAuthority{OperationID: "operation", RelayURL: "https://private.example", ConsoleURL: "https://private.example", ClaimSecret: encode(make([]byte, claimSecretBytes))},
			RelayRevision:  prior().relayRevision("https://private.example"),
		},
		DeviceName: "Laptop", Enrollment: enrollment{ID: "enrollment", UserCode: "ABCD-EFGH", VerificationURL: "https://private.example/", IntervalMS: 5000, ExpiresAt: now.Add(time.Minute).UnixMilli()},
	}
}

func TestCancellationOfClaimedCredentialDoesNotInstallIt(t *testing.T) {
	now := time.Unix(100, 0)
	saved := pendingCredential(now)
	store := &memoryStore{saved: saved}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/enrollments/cancel" {
			t.Fatal(req.URL)
		}
		return response(200, map[string]bool{"ok": true})
	})})
	if err := service.Cancel(t.Context(), saved.onlyInstallation().RelayURL); err != nil {
		t.Fatal(err)
	}
	if store.saved.onlyInstallation() != nil || len(store.saved.Profiles) != 1 {
		t.Fatal("cancellation installed credential")
	}
}

func TestClaimedInstallationResumesAfterProcessExit(t *testing.T) {
	const (
		childConfig       = "WINDSHARE_TEST_INSTALLATION_EXIT_CONFIG"
		exitDuringInstall = 37
		childTimeout      = 15 * time.Second
	)
	request := Request{URL: "https://relay.example", DeviceName: "Laptop", Operation: AddProfile}
	issued := credentialResponse{ID: "device", AccessKey: "claimed-key"}
	if path := os.Getenv(childConfig); path != "" {
		store := FileStore{Settings: relayconfig.FileStore{Path: path}}
		network := fakeNetwork(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/.well-known/windshare":
				return response(http.StatusOK, discovery{Version: 1, Access: "restricted", RelayURL: request.URL, ConsoleURL: request.URL})
			case "/api/enrollments":
				return enrollmentReply(request.URL, time.Now())
			case "/api/enrollments/claim":
				entries, err := os.ReadDir(filepath.Join(path+".state", "setup"))
				if len(entries) != 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("browser approval wrote a setup record before claim: %v", err)
				}
				return response(http.StatusOK, issued)
			case "/api/enrollments/installed":
				// Returning an error would let deferred cleanup change the state a restart sees.
				os.Exit(exitDuringInstall)
			}
			t.Fatal("unexpected request during pairing", r.URL)
			return nil, nil
		})
		_, err := New(Dependencies{Store: store, Network: network}).Run(t.Context(), request, nil)
		t.Fatal("pairing returned before the simulated crash", err)
	}

	store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
	ctx, cancel := context.WithTimeout(t.Context(), childTimeout)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
	child.Env = append(os.Environ(), childConfig+"="+store.Settings.Path)
	output, err := child.CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != exitDuringInstall {
		t.Fatalf("expected exit during installation, got %v\n%s", err, output)
	}

	before, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	pending := before.installationFor(request.URL)
	if len(before.Profiles) != 0 || pending == nil || pending.Credential.ID != issued.ID {
		t.Fatal("interrupted installation must retain the claimed credential without publishing it")
	}
	raw, err := os.ReadFile(filepath.Join(store.Settings.Path+".state", recordName(pending.OperationID)))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"user_code", "verification_uri", "verification_url", "device_name", "account_invitation", "account_login_page", "expires_at"} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("browser field %s persisted after claim", field)
		}
	}
	confirmations := 0
	network := fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != request.URL+"/api/enrollments/installed" {
			t.Fatal("resume repeated an earlier pairing step", r.Method, r.URL)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["enrollment_id"] != pending.EnrollmentID || body["claim_secret"] != pending.ClaimSecret {
			t.Fatal("confirmation did not use the saved enrollment")
		}
		confirmations++
		return response(http.StatusOK, struct{}{})
	})
	result, err := New(Dependencies{Store: store, Network: network}).Run(t.Context(), request, nil)
	if err != nil || confirmations != 1 || result.CredentialID != issued.ID {
		t.Fatalf("resume: confirmations=%d credential=%q err=%v", confirmations, result.CredentialID, err)
	}
	after, err := store.Load()
	if err != nil || after.installationFor(request.URL) != nil || len(after.Profiles) != 1 || after.Profiles[0].AccessKey != issued.AccessKey {
		t.Fatal("resume did not commit the claimed key and retire the pending installation", err)
	}
}
