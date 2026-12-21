// Package networkdoctor examines this host independently of any share or download.
// A successful check only describes the tested socket or remote service.
package networkdoctor

import (
	"context"
	"net/netip"
	"time"

	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/hoststun"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
)

// Directory discovery precedes the concurrent connectivity checks. Reserve
// time for local inspection so a cold directory cannot starve the probes.
const Timeout = networkdirectory.RefreshTimeout + hoststun.Timeout + time.Second

type Doctor struct {
	source   networkstate.Source
	Network  func() (*networkconfig.Config, error)
	Settings func() (relayconfig.Config, error)
}

type Address struct {
	Interface    string     `json:"interface"`
	Index        int        `json:"index"`
	IP           netip.Addr `json:"ip"`
	DefaultRoute bool       `json:"default_route"`
}

func (d Doctor) Run(ctx context.Context, active bool) Report {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	report := Report{Active: active, Addresses: []Address{}}
	var sockets socketauthority.AddressPlan
	snapshot, _, err := networkstate.NewMonitor(d.source, 0).Poll(ctx, time.Now())
	if err == nil {
		report.Addresses, sockets = addresses(snapshot)
	} else if ctx.Err() == nil {
		report.Checks = append(report.Checks, inspectionError(Interfaces, SnapshotUnavailable))
	}
	if active && ctx.Err() == nil {
		plan := d.plan(ctx)
		report.RelayScope = plan.scope
		report.Checks = append(report.Checks, plan.run(ctx, sockets, err)...)
	}
	if err := ctx.Err(); err != nil {
		report.Checks = append(report.Checks, inspectionError(Inspection, failure(err)))
	}
	return report
}

func addresses(snapshot networkstate.Snapshot) ([]Address, socketauthority.AddressPlan) {
	all, routes := snapshot.Addresses(), snapshot.Routes()
	selected := hostaddress.Candidates(all, routes)
	candidates := selected.Primary
	if selected.HostOnly.IP.IsValid() {
		candidates = append(candidates, selected.HostOnly)
	}
	result := make([]Address, 0, len(candidates))
	for _, candidate := range candidates {
		item := Address{IP: candidate.IP, Index: candidate.InterfaceIndex}
		for _, addr := range all {
			if addr.InterfaceIndex == item.Index && addr.IP == item.IP {
				item.Interface = addr.InterfaceName
				break
			}
		}
		for _, route := range routes {
			if route.AppliesTo(item.Index, item.IP) {
				item.DefaultRoute = true
				break
			}
		}
		result = append(result, item)
	}
	return result, selected.SocketPlan()
}
