package networkcommand

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"unicode"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine/networkdoctor"
	"github.com/windshare/windshare/internal/firewall"
	"github.com/windshare/windshare/internal/platformsetup"
)

const DoctorHelp = "Local by default. --probe opens temporary UDP/TCP sockets and contacts relays and STUN services, including public STUN in selected mode. Automatic mode may refresh the node directory."

type doctorReport struct {
	Network  networkdoctor.Report `json:"network"`
	Managers []firewall.Manager   `json:"firewall,omitempty"`
	*jsonReport
}

func (runner Runner) runDoctor(ctx context.Context, options networkOptions) command.ExitCode {
	ctx, cancel := context.WithTimeout(ctx, networkdoctor.Timeout)
	defer cancel()
	if options.probe && !options.jsonOutput {
		runner.writeLine("Checking temporary sockets, STUN and relay connections. Public STUN may be used in selected mode. No share will be created.")
	}
	// Windows rule enumeration can be slow even when disconnected. Let network
	// checks use their own budget and join both before writing a single report.
	done := make(chan networkdoctor.Report, 1)
	if runner.Diagnose == nil {
		runner.Diagnose = networkdoctor.Doctor{}.Run
	}
	go func() { done <- runner.Diagnose(ctx, options.probe) }()
	var rules *platformsetup.Report
	if runner.InspectRules != nil {
		rules = runner.InspectRules(ctx)
	}
	var report doctorReport
	if rules != nil {
		windows := newJSONReport(*rules, nil)
		report.jsonReport = &windows
	} else if runner.InspectManagers != nil {
		report.Managers = runner.InspectManagers(ctx)
	}
	report.Network = <-done
	if options.jsonOutput {
		if err := command.WriteJSON(runner.JSONOutput, report); err != nil {
			runner.writeLine("doctor network: %v", err)
			return command.ExitFailure
		}
	} else {
		runner.displayReport(report, rules)
	}
	// An unreachable service is evidence, not a failure to run the command.
	if report.Network.HasErrors() || ctx.Err() != nil || rules != nil && (rules.InspectionError != "" || rules.PreferenceError != "") {
		return command.ExitFailure
	}
	return command.ExitOK
}

func (runner Runner) displayReport(report doctorReport, rules *platformsetup.Report) {
	runner.displayNetwork(report.Network)
	runner.writeLine("\nFirewall")
	if rules != nil {
		runner.displayRules(*rules)
	}
	for _, manager := range report.Managers {
		state := managerState(manager.State)
		if manager.Incoming != "" {
			state += ", default incoming policy: " + manager.Incoming
		}
		runner.writeLine("  %-18s %s", manager.Name, state)
	}
	if !report.Network.Active {
		runner.writeLine("\nRun %s doctor network --probe to test sockets, STUN and relay connections.", command.Name)
	}
	runner.writeLine("A direct connection requires a peer. Use -v on a transfer to see its actual path.")
}

func (runner Runner) displayNetwork(report networkdoctor.Report) {
	runner.writeLine("Network")
	if len(report.Addresses) == 0 && !slices.ContainsFunc(report.Checks, func(c networkdoctor.Check) bool {
		return c.Kind == networkdoctor.Interfaces || c.Kind == networkdoctor.Inspection
	}) {
		runner.writeLine("  No eligible direct connection addresses.")
	}
	seen := map[bool]bool{}
	for _, a := range report.Addresses {
		ipv6 := a.IP.Is6()
		if seen[ipv6] {
			continue
		}
		seen[ipv6] = true
		name := safeLabel(a.Interface)
		if name == "" {
			name = fmt.Sprintf("interface %d", a.Index)
		}
		state := ""
		if a.DefaultRoute {
			state = ", default route"
		}
		runner.writeLine("  %-18s %s (%s%s)", family(a.IP), a.IP, name, state)
	}
	if extra := len(report.Addresses) - len(seen); extra > 0 {
		runner.writeLine("  %d additional candidate address(es) in --json.", extra)
	}
	if len(report.Checks) == 0 {
		return
	}
	if report.Active {
		runner.writeLine("\nConnectivity")
	}
	var probedRelay bool
	for _, check := range report.Checks {
		probedRelay = probedRelay || check.Kind == networkdoctor.Relay && check.Target != ""
		label, info := formatCheck(check)
		runner.writeLine("  %-18s %s", label, info)
	}
	if probedRelay {
		runner.writeLine("  Relay checks cover the WebSocket handshake only. Sharing authorization is untested.")
	}
}

func formatCheck(check networkdoctor.Check) (string, string) {
	var label, success string
	switch check.Kind {
	case networkdoctor.Inspection:
		label = "Inspection"
	case networkdoctor.Interfaces:
		label = "Interfaces"
	case networkdoctor.Settings:
		label = "Relay settings"
	case networkdoctor.UDP:
		label, success = "UDP binding", "available"
	case networkdoctor.TCP:
		label, success = "TCP (optional)", "listening"
	case networkdoctor.Relay:
		label, success = "Relay WebSocket", "reachable"
	case networkdoctor.STUN:
		label, success = "STUN", "reachable"
		if ip, err := netip.ParseAddr(check.Local); err == nil {
			label += " " + family(ip)
		}
	case networkdoctor.Directory:
		label, success = "Node directory", "verified"
	}
	info := success
	if check.Status != networkdoctor.Passed {
		reason := readable(check.Reason)
		if check.HTTPStatus != 0 {
			reason = fmt.Sprintf("HTTP %d, %s", check.HTTPStatus, reason)
		}
		info = string(check.Status) + " (" + reason + ")"
	} else if check.Target != "" {
		info += fmt.Sprintf(" (%d ms)", check.DurationMS)
	}
	if check.Target != "" {
		info += "  " + safeLabel(check.Target)
	}
	switch check.Source {
	case networkdoctor.SavedRelay:
		info += fmt.Sprintf("  [saved #%d]", check.ProfileNumber)
	case networkdoctor.OfficialRelay:
		info += "  [official]"
	case networkdoctor.DirectorySTUN:
		info += "  [directory]"
	case networkdoctor.BuiltinSTUN:
		info += "  [built-in]"
	}
	return label, info
}

func family(ip netip.Addr) string {
	if ip.Is4() {
		return "IPv4"
	}
	return "IPv6"
}

func safeLabel(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '�'
		}
		return r
	}, s)
}

func readable(reason networkdoctor.Reason) string {
	switch reason {
	case networkdoctor.NoCandidate:
		return "no eligible address"
	case networkdoctor.NoSTUN:
		return "no suitable STUN endpoint"
	case networkdoctor.NoRelay:
		return "no eligible relay"
	case networkdoctor.NoEnabledRelay:
		return "no saved relay enabled, check " + command.Name + " relay list"
	case networkdoctor.UDPUnavailable:
		return "UDP socket unavailable"
	case networkdoctor.SnapshotUnavailable:
		return "could not inspect interfaces or routes"
	case networkdoctor.SettingsUnavailable:
		return "could not read saved settings"
	case networkdoctor.SettingsInvalid:
		return "invalid saved settings"
	case networkdoctor.NetworkInvalid:
		return "invalid network configuration"
	case networkdoctor.TrustStateUnreadable:
		return "could not read the local directory cache"
	case networkdoctor.TrustStateInvalid:
		return "invalid local directory history"
	case networkdoctor.DirectoryExpired:
		return "local directory expired"
	case networkdoctor.DirectoryRefreshFailed:
		return "directory refresh failed"
	case networkdoctor.DirectoryRejected:
		return "directory update rejected"
	case networkdoctor.DirectoryUnavailable:
		return "no usable signed directory"
	case networkdoctor.WebSocketRouteMissing:
		return "check the advertised relay base URL"
	case networkdoctor.WebSocketRejected:
		return "WebSocket upgrade rejected"
	default:
		return strings.ReplaceAll(string(reason), "_", " ")
	}
}

func managerState(reason string) string {
	switch reason {
	case "not_found":
		return "not found, system policy unknown"
	case "unsupported":
		return "inspection unavailable on this platform"
	case "permission_denied":
		return "permission denied"
	}
	return strings.ReplaceAll(reason, "_", " ")
}
