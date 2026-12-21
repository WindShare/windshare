package reachability

import (
	"context"
	"errors"
)

// A protocol may be inapplicable on one endpoint and a useful fallback on
// another. Keep the original route order within each preference.
type Preference uint8

const (
	Inapplicable Preference = iota
	Preferred
	Alternate
	Compatibility
)

// Gateways without a selector are already scoped by their caller. Preference
// must be pure since the authority builds the plan under its state lock.
type selector interface{ Preference(Request) Preference }

type gatewayPlan struct {
	order []Gateway
	next  int
}

func (p gatewayPlan) exhausted() bool { return p.next >= len(p.order) }

func (p *gatewayPlan) take() Gateway {
	g := p.order[p.next]
	p.next++
	return g
}

func planGateways(gateways []Gateway, req Request) gatewayPlan {
	var preferred, alternate, compatibility []Gateway
	for _, g := range gateways {
		priority := Preferred
		if s, ok := g.(selector); ok {
			priority = s.Preference(req)
		}
		switch priority {
		case Preferred:
			preferred = append(preferred, g)
		case Alternate:
			alternate = append(alternate, g)
		case Compatibility:
			compatibility = append(compatibility, g)
		}
	}
	return gatewayPlan{order: append(append(preferred, alternate...), compatibility...)}
}

// A refresh may rewind a search, but only ordinary failures may advance it
// in this pass. An unsafe create retires the plan until the resource is gone.
func (r *resource) failCreation(stillNeeded bool, err error) {
	switch {
	case errors.Is(err, ErrNoFallback):
		r.plan = gatewayPlan{}
	case r.refreshPending:
		r.plan.next = 0
	case stillNeeded && errors.Is(err, context.Canceled):
		// A shorter equivalent demand may have canceled an in-flight probe.
		r.plan.next--
	}
	r.refreshPending = false
}
