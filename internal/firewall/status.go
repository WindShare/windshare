// Package firewall reports manager state, never an effective inbound verdict.
package firewall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

type Manager struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Incoming string `json:"default_incoming,omitempty"`
}

const (
	UFW       = "UFW"
	Firewalld = "firewalld"
)

func parseStatus(name, output string, err error) Manager {
	result := Manager{Name: name, State: "unknown"}
	text := strings.ToLower(output)
	switch {
	case errors.Is(err, context.Canceled):
		result.State = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		result.State = "timeout"
	case errors.Is(err, os.ErrPermission), strings.Contains(text, "permission denied"),
		strings.Contains(text, "need to be root"), strings.Contains(text, "not authorized"),
		strings.Contains(text, "not_authorized"), strings.Contains(text, "access denied"),
		strings.Contains(text, "authentication is required"):
		result.State = "permission_denied"
	case name == Firewalld:
		switch strings.TrimSpace(text) {
		case "running":
			if err == nil {
				result.State = "active"
			}
		case "not running":
			result.State = "inactive"
		}
	case err == nil && name == UFW:
		return parseUFW(text)
	}
	return result
}

const managerTimeout = 1500 * time.Millisecond

// Do not run privileged helpers, ask for authorization or interpret a missing
// frontend as proof that no other ruleset is filtering traffic.
func Inspect(ctx context.Context) []Manager {
	if runtime.GOOS != "linux" {
		return []Manager{{Name: "Firewall", State: "unsupported"}}
	}
	return inspectManagers(ctx, []string{"/usr/sbin/", "/usr/bin/", "/sbin/", "/bin/"}, query)
}

func inspectManagers(ctx context.Context, paths []string, read func(context.Context, string, string, []string) Manager) []Manager {
	results := make([]Manager, 0, 2)
	for _, manager := range []struct {
		name, binary string
		args         []string
	}{
		{UFW, "ufw", []string{"status", "verbose"}},
		{Firewalld, "firewall-cmd", []string{"--state"}},
	} {
		for _, base := range paths {
			path := base + manager.binary
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				continue
			}
			results = append(results, read(ctx, manager.name, path, manager.args))
			break
		}
	}
	if len(results) == 0 {
		return []Manager{{Name: "UFW / firewalld", State: "not_found"}}
	}
	return results
}

func query(parent context.Context, name, path string, args []string) Manager {
	ctx, cancel := context.WithTimeout(parent, managerTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.WaitDelay = managerTimeout
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return parseStatus(name, string(output), err)
}

func parseUFW(output string) Manager {
	manager := Manager{Name: UFW, State: "unknown"}
	for line := range strings.Lines(output) {
		switch line = strings.TrimSpace(line); line {
		case "status: active", "status: inactive":
			manager.State = strings.TrimPrefix(line, "status: ")
		default:
			policy, ok := strings.CutPrefix(line, "default: ")
			if !ok {
				continue
			}
			value, _, _ := strings.Cut(policy, " ")
			if value == "deny" || value == "allow" || value == "reject" {
				manager.Incoming = value
			}
		}
	}
	return manager
}
