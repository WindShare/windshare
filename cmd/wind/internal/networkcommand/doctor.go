package networkcommand

import (
	"cmp"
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

const DoctorHelp = "Local by default. --probe opens temporary UDP/TCP sockets and contacts relays and public STUN services in either mode. Automatic mode may refresh the node directory. --redact hides addresses and host details. Exit 0 means inspection completed. Probes may fail or be skipped."

type doctorReport struct {
	Redacted bool               `json:"redacted,omitempty"`
	Network  networkView        `json:"network"`
	Managers []firewall.Manager `json:"firewall,omitempty"`
	*jsonReport
}

func (runner Runner) runDoctor(ctx context.Context, options networkOptions) command.ExitCode {
	ctx, cancel := context.WithTimeout(ctx, networkdoctor.Timeout)
	defer cancel()
	if options.probe && !options.jsonOutput {
		runner.writeLine("Checking temporary sockets, STUN and relay connections. Public STUN may be used in either relay mode. No share will be created.")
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
	report := doctorReport{Redacted: options.redact}
	if rules != nil {
		if options.redact {
			rules = redactedRules(*rules)
		}
		windows := newJSONReport(*rules, nil)
		report.jsonReport = &windows
	} else if runner.InspectManagers != nil {
		report.Managers = runner.InspectManagers(ctx)
	}
	network := <-done
	report.Network = presentNetwork(network, options.redact)
	if options.jsonOutput {
		if err := command.WriteJSON(runner.JSONOutput, report); err != nil {
			runner.writeLine("doctor network: %v", err)
			return command.ExitFailure
		}
	} else {
		runner.displayReport(report, rules)
	}
	// An unreachable service is evidence, not a failure to run the command.
	if network.HasErrors() || ctx.Err() != nil || rules != nil && (rules.InspectionError != "" || rules.PreferenceError != "") {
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
		probe := "--probe"
		if report.Redacted {
			probe += " --redact"
		}
		runner.writeLine("\nRun %s doctor network %s to test sockets, STUN and relay connections.", command.Name, probe)
	}
	runner.writeLine("A direct connection requires a peer. Use -v on a transfer to see its actual path.")
}

func (runner Runner) displayNetwork(report networkView) {
	runner.writeLine("Network")
	if len(report.Addresses) == 0 && !slices.ContainsFunc(report.Checks, func(c checkView) bool {
		return c.Kind == networkdoctor.Interfaces || c.Kind == networkdoctor.Inspection
	}) {
		runner.writeLine("  No eligible direct connection addresses.")
	}
	preferred := map[string]netip.Addr{}
	for _, a := range report.Addresses {
		if _, shown := preferred[a.Family]; shown {
			continue
		}
		preferred[a.Family] = a.IP
		state := ""
		if a.DefaultRoute {
			state = ", default route"
		}
		if !a.IP.IsValid() {
			runner.writeLine("  %-18s address hidden%s", a.Family, state)
			continue
		}
		name := safeLabel(a.Interface)
		if name == "" {
			name = fmt.Sprintf("interface %d", a.Index)
		}
		runner.writeLine("  %-18s %s (%s%s)", a.Family, a.IP, name, state)
	}
	if extra := len(report.Addresses) - len(preferred); extra > 0 {
		runner.writeLine("  %d additional candidate address(es) in --json.", extra)
	}
	if len(report.Checks) == 0 {
		return
	}
	if report.Active {
		runner.writeLine("\nConnectivity")
	}
	switch report.RelayScope {
	case networkdoctor.EnabledSavedOnly:
		runner.writeLine("  Relays: enabled saved entries only.")
	case networkdoctor.SavedAndInitialOfficial:
		runner.writeLine("  Relays: enabled saved entries and the first group of official nodes. Community and standby nodes excluded.")
	}
	var probedRelay bool
	for _, check := range report.Checks {
		probedRelay = probedRelay || check.Kind == networkdoctor.Relay && check.Source != ""
		label, info := formatCheck(check)
		if check.Local != "" && check.Local != preferred[check.Family].String() {
			info += "  from " + safeLabel(check.Local)
		}
		runner.writeLine("  %-18s %s", label, info)
	}
	if probedRelay {
		runner.writeLine("  Relay checks cover the WebSocket handshake only. Sharing authorization is untested.")
	}
}

func formatCheck(check checkView) (string, string) {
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
	case networkdoctor.Directory:
		label, success = "Node directory", "verified"
	}
	if check.Family != "" {
		label += " " + check.Family
	}
	info := success
	if check.Status != networkdoctor.Passed {
		reason := readable(check.Reason)
		if status := cmp.Or(check.ProxyStatus, check.HTTPStatus); status != 0 {
			reason = fmt.Sprintf("HTTP %d, %s", status, reason)
		}
		info = string(check.Status) + " (" + reason + ")"
	} else if check.Kind == networkdoctor.STUN || check.Kind == networkdoctor.Relay {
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
	case networkdoctor.NoRelayProbeTarget:
		return "no enabled saved or initial official relay to check"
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
	case networkdoctor.ProxyAuth:
		return "proxy authentication required, check your credentials and authentication method"
	case networkdoctor.ProxyCertificate:
		return "could not verify the HTTPS proxy certificate, check the certificate and system clock"
	case networkdoctor.ProxyConfig:
		return "invalid proxy settings, check HTTP_PROXY, HTTPS_PROXY or ALL_PROXY"
	case networkdoctor.ProxyDNSFailed:
		return "could not resolve the proxy hostname, check the proxy address and DNS settings"
	case networkdoctor.ProxyConnection:
		return "could not connect through the proxy, check your network and proxy settings"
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
