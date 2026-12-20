package networkcommand

import (
	"net/netip"
	"slices"

	"github.com/windshare/windshare/engine/networkdoctor"
	"github.com/windshare/windshare/internal/platformsetup"
)

// Both renderers consume the same evidence. Keep address family and routing
// facts useful even when the report will be shared outside the host.
type networkView struct {
	RelayScope networkdoctor.RelayScope `json:"relay_scope,omitempty"`
	Addresses  []addressView            `json:"addresses"`
	Active     bool                     `json:"active"`
	Checks     []checkView              `json:"checks,omitempty"`
}

type addressView struct {
	Family       string     `json:"family"`
	DefaultRoute bool       `json:"default_route"`
	IP           netip.Addr `json:"ip,omitzero"`
	Interface    string     `json:"interface,omitempty"`
	Index        int        `json:"index,omitempty"`
}

type checkView struct {
	networkdoctor.Check
	Family string `json:"family,omitempty"`
}

func presentNetwork(report networkdoctor.Report, redact bool) networkView {
	view := networkView{RelayScope: report.RelayScope, Active: report.Active, Addresses: make([]addressView, 0, len(report.Addresses))}
	for _, a := range report.Addresses {
		item := addressView{Family: family(a.IP), DefaultRoute: a.DefaultRoute}
		if !redact {
			item.IP, item.Interface, item.Index = a.IP, a.Interface, a.Index
		}
		view.Addresses = append(view.Addresses, item)
	}
	for _, c := range report.Checks {
		item := checkView{Check: c}
		if ip, err := netip.ParseAddr(c.Local); err == nil {
			item.Family = family(ip)
		}
		if redact {
			item.Local, item.Target = "", ""
		}
		view.Checks = append(view.Checks, item)
	}
	return view
}

// Windows inspection errors and rule selectors can include arbitrary host
// details. Keep the presence of an error so exit status remains explainable.
func redactedRules(report platformsetup.Report) *platformsetup.Report {
	hide := func(value string) string {
		if value == "" {
			return ""
		}
		return "[redacted]"
	}
	report.Executable = hide(report.Executable)
	report.Preference.Executable = hide(report.Preference.Executable)
	report.InspectionError = hide(report.InspectionError)
	report.PreferenceError = hide(report.PreferenceError)
	report.Findings = slices.Clone(report.Findings)
	for i := range report.Findings {
		f := &report.Findings[i]
		f.Network.Interface = hide(f.Network.Interface)
		f.Rules = slices.Clone(f.Rules)
		for j := range f.Rules {
			r := &f.Rules[j]
			r.Name, r.Restrictions = hide(r.Name), hide(r.Restrictions)
		}
	}
	return &report
}
