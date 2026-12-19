package networkcommand

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"unicode"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine/networkdoctor"
	"github.com/windshare/windshare/internal/firewall"
	"github.com/windshare/windshare/internal/platformsetup"
)

const DoctorHelp = "Local inspection only. --probe opens temporary UDP/TCP sockets and contacts trusted directory, STUN and relay services."

type doctorReport struct {
	Network  networkdoctor.Report `json:"network"`
	Managers []firewall.Manager   `json:"firewall,omitempty"`
	*jsonReport
}

func (runner Runner) runDoctor(ctx context.Context, options networkOptions) command.ExitCode {
	ctx, cancel := context.WithTimeout(ctx, networkdoctor.Timeout)
	defer cancel()
	if options.probe && !options.jsonOutput {
		runner.writeLine("Opening temporary UDP/TCP sockets and checking trusted directory, STUN and relay services. No share will be created.")
	}
	// Windows rule enumeration can be slow even when disconnected. Let network
	// checks use their own budget and join both before writing a single report.
	done := make(chan networkdoctor.Report, 1)
	go func() { done <- runner.Doctor.Run(ctx, options.probe) }()
	var rules *platformsetup.Report
	if runner.InspectRules != nil {
		rules = runner.InspectRules(ctx)
	}
	var report doctorReport
	if rules != nil {
		windows := newJSONReport(*rules, nil)
		report.jsonReport = &windows
	} else {
		report.Managers = firewall.Inspect(ctx)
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
	if report.Network.Error != "" || ctx.Err() != nil || rules != nil && (rules.InspectionError != "" || rules.PreferenceError != "") {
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
		state := readable(manager.State)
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
	if report.Error != "" {
		runner.writeLine("  Inspection: %s", readable(report.Error))
	}
	if len(report.Addresses) == 0 && report.Error == "" {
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
	runner.writeLine("\nConnectivity")
	for _, check := range report.Checks {
		label, info := formatCheck(check)
		runner.writeLine("  %-18s %s", label, info)
	}
	runner.writeLine("  Relay checks cover the WebSocket handshake only. Sharing authorization is untested.")
}

func formatCheck(check networkdoctor.Check) (string, string) {
	var label, success string
	switch check.Kind {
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
		label = "Node directory"
	}
	info := success
	if check.Status != networkdoctor.Passed {
		info = string(check.Status) + " (" + readable(check.Reason) + ")"
	} else if check.Target != "" {
		info += fmt.Sprintf(" (%d ms)", check.DurationMS)
	}
	if check.Target != "" {
		info += "  " + safeLabel(check.Target)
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

func readable(reason string) string {
	switch reason {
	case "no_candidate":
		return "no eligible address"
	case "no_stun":
		return "no suitable STUN endpoint"
	case "no_relay":
		return "no eligible relay"
	case "udp_unavailable":
		return "UDP socket unavailable"
	case "configuration_unavailable":
		return "could not load trusted settings or select relays"
	case "directory_unavailable":
		return "no usable signed directory"
	case "not_found":
		return "not found, system policy unknown"
	case "unsupported":
		return "inspection unavailable on this platform"
	case "permission_denied":
		return "permission denied"
	}
	return strings.ReplaceAll(reason, "_", " ")
}
