package firewall

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestManagerStateIsEvidenceOnly(t *testing.T) {
	failed := errors.New("exit 1")
	for _, tc := range []struct {
		name, output    string
		err             error
		state, incoming string
	}{
		{UFW, "Status: active\nDefault: deny (incoming), allow (outgoing), disabled (routed)\n", nil, "active", "deny"},
		{UFW, "Status: inactive", nil, "inactive", ""},
		{UFW, "ERROR: You need to be root to run this script", failed, "permission_denied", ""},
		{UFW, "Status: active", failed, "unknown", ""},
		{UFW, "Status: active", context.DeadlineExceeded, "timeout", ""},
		{Firewalld, "running\n", nil, "active", ""},
		{Firewalld, "not running\n", failed, "inactive", ""},
		{Firewalld, "", os.ErrPermission, "permission_denied", ""},
		{Firewalld, "Error: NOT_AUTHORIZED", failed, "permission_denied", ""},
		{Firewalld, "Failed to contact daemon", failed, "unknown", ""},
	} {
		got := parseStatus(tc.name, tc.output, tc.err)
		if got.State != tc.state || got.Incoming != tc.incoming {
			t.Fatalf("%q: %+v", tc.output, got)
		}
	}
}

func TestDiscoverOnlyInstalledManagersAndNeverRequestWrites(t *testing.T) {
	base := t.TempDir() + string(os.PathSeparator)
	read := func(_ context.Context, name, path string, args []string) Manager {
		if path == base+"ufw" && strings.Join(args, " ") == "status verbose" || path == base+"firewall-cmd" && strings.Join(args, " ") == "--state" {
			return Manager{Name: name, State: "permission_denied"}
		}
		t.Fatalf("unexpected query %s %q", path, args)
		return Manager{}
	}
	if got := inspectManagers(t.Context(), []string{base}, read); len(got) != 1 || got[0].State != "not_found" {
		t.Fatal(got)
	}
	for _, bin := range []string{"ufw", "firewall-cmd"} {
		if err := os.WriteFile(base+bin, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	got := inspectManagers(t.Context(), []string{base, base}, read)
	if len(got) != 2 || got[0].Name != UFW || got[1].Name != Firewalld || got[0].State != "permission_denied" {
		t.Fatal(got)
	}
}

func TestCanceledInspectionDoesNotRunAHelper(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := query(ctx, UFW, "not-a-real-program", nil); got.State != "canceled" {
		t.Fatal(got)
	}
}
