package hostaddress

import (
	"slices"

	"github.com/windshare/windshare/connectivity/networkstate"
)

// Plan freezes the selection and the network facts that can invalidate it.
type Plan struct {
	Selection
	facts networkstate.State
}

func PlanFor(snapshot networkstate.Snapshot) Plan {
	facts := snapshot.State()
	selection, routes := selectCandidates(facts.Addresses, facts.Routes)
	// Only surplus host-only addresses are disposable. Even addresses outside
	// ICE (such as IPv6 link-local) can still be needed for gateway discovery.
	facts.Addresses = slices.DeleteFunc(facts.Addresses, func(a networkstate.Address) bool {
		c := Candidate{IP: a.IP, InterfaceIndex: a.InterfaceIndex}
		return c != selection.HostOnly && routes.hostOnly(c)
	})
	return Plan{Selection: selection, facts: facts}
}

func (p Plan) Equivalent(other Plan) bool {
	return p.HostOnly == other.HostOnly && slices.Equal(p.Primary, other.Primary) &&
		p.facts.Equivalent(other.facts)
}
