package reachability

import (
	"context"
	"errors"
)

// A protocol may be inapplicable on one endpoint and a compatibility fallback
// on another. Keep the original route order within each preference.
type Preference uint8

const (
	Inapplicable Preference = iota
	Preferred
	Compatibility
)

// Selector is optionally implemented by a Gateway to scope itself to matching
// endpoints and declare fallback priority. Gateways that do not implement
// Selector are treated as Preferred for every endpoint.
//
// Preference must be pure and non-blocking because Authority builds each
// resource's gateway plan while holding its state lock.
type Selector interface {
	Preference(Request) Preference
}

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
	var preferred, compatibility []Gateway
	for _, g := range gateways {
		priority := Preferred
		if s, ok := g.(Selector); ok {
			priority = s.Preference(req)
		}
		switch priority {
		case Preferred:
			preferred = append(preferred, g)
		case Compatibility:
			compatibility = append(compatibility, g)
		}
	}
	return gatewayPlan{order: append(preferred, compatibility...)}
}

// A refresh may rewind a search, while ordinary failures advance the plan.
// A canceled probe for surviving demand retries the same gateway next pass.
func (r *resource) failCreation(stillNeeded bool, err error) {
	switch {
	case r.refreshPending:
		r.plan.next = 0
	case stillNeeded && errors.Is(err, context.Canceled):
		// A shorter equivalent demand may have canceled an in-flight probe.
		r.plan.next = max(0, r.plan.next-1)
	}
	r.refreshPending = false
}
