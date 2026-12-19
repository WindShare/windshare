// Package networkdoctor examines this host independently of any share or download.
// A successful check only describes the tested socket or remote service.
package networkdoctor

import (
	"context"
	"net/netip"
	"time"

	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayconfig"
)

const Timeout = 10 * time.Second

type Doctor struct {
	Source   networkstate.Source
	Network  func() (*networkconfig.Config, error)
	Settings func() (relayconfig.Config, error)
}

type Address struct {
	Interface    string     `json:"interface"`
	Index        int        `json:"index"`
	IP           netip.Addr `json:"ip"`
	DefaultRoute bool       `json:"default_route"`
}

type Report struct {
	Addresses []Address `json:"addresses"`
	Active    bool      `json:"active"`
	Checks    []Check   `json:"checks,omitempty"`
	Error     string    `json:"error,omitempty"`
}

type Status string

const (
	Passed  Status = "passed"
	Failed  Status = "failed"
	Skipped Status = "skipped"
)

type Check struct {
	Kind       string `json:"kind"`
	Status     Status `json:"status"`
	Reason     string `json:"reason,omitempty"`
	Target     string `json:"target,omitempty"`
	Local      string `json:"local,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

const (
	UDP       = "udp_bind"
	TCP       = "tcp_listen"
	STUN      = "stun"
	Relay     = "relay_websocket"
	Directory = "directory"
)

func (d Doctor) Run(ctx context.Context, active bool) Report {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	report := Report{Active: active, Addresses: []Address{}}
	snapshot, _, err := networkstate.NewMonitor(d.Source, 0).Poll(ctx, time.Now())
	if err != nil {
		report.Error = "snapshot_unavailable"
	} else {
		report.Addresses = addresses(snapshot)
	}
	if active && ctx.Err() == nil {
		plan, err := d.plan(ctx)
		if err != nil {
			report.Error = "configuration_unavailable"
		} else {
			report.Checks = plan.run(ctx, report.Addresses)
		}
	}
	if ctx.Err() != nil {
		report.Error = failure(ctx.Err())
	}
	return report
}

func addresses(snapshot networkstate.Snapshot) []Address {
	all, routes := snapshot.Addresses(), snapshot.Routes()
	selected := hostaddress.Candidates(all, routes)
	result := make([]Address, 0, len(selected))
	for _, candidate := range selected {
		item := Address{IP: candidate.IP, Index: candidate.InterfaceIndex}
		for _, addr := range all {
			if addr.InterfaceIndex == item.Index && addr.IP == item.IP {
				item.Interface = addr.InterfaceName
				break
			}
		}
		for _, route := range routes {
			if route.InterfaceIndex == item.Index && ((route.Family == 4 && item.IP.Is4()) || (route.Family == 6 && item.IP.Is6())) {
				item.DefaultRoute = true
				break
			}
		}
		result = append(result, item)
	}
	return result
}
