package reachability

import (
	"context"
	"errors"
)

// Selector is optionally implemented by a Gateway to scope itself to matching
// endpoints. Gateways that do not implement Selector are treated as applicable
// to every endpoint.
//
// Applicable must be pure and non-blocking because Authority builds each
// resource's gateway plan while holding its state lock.
type Selector interface {
	Applicable(Request) bool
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
	var order []Gateway
	for _, g := range gateways {
		if s, ok := g.(Selector); ok && !s.Applicable(req) {
			continue
		}
		order = append(order, g)
	}
	return gatewayPlan{order: order}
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
