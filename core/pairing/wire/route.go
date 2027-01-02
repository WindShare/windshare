package wire

import "bytes"

const (
	answer      = 0x10
	deliver     = 0x11
	supplyProof = 0x12
	refuse      = 0x13
	finish      = 0x14

	incoming        = 0x50
	proof           = 0x51
	departed        = 0x52
	reconnecting    = 0x53
	recoveryRequest = 0x54
	receipt         = 0x55
)

func (r Route) command(kind byte, body []byte) ([]byte, error) {
	if r.Lease == (Lease{}) || r.Attempt == (AttemptID{}) {
		return nil, ErrFrame
	}
	data := make([]byte, 0, headerBytes+routeBytes+len(body))
	data = r.Lease.appendTo(append(data, version, kind))
	data = append(data, r.Attempt[:]...)
	return append(data, body...), nil
}

func (r Route) Answer(point []byte) ([]byte, error) {
	if len(point) != pointBytes {
		return nil, ErrFrame
	}
	return r.command(answer, point)
}

func (r Route) Deliver(payload []byte) ([]byte, error) {
	if !validDelivery(payload) {
		return nil, ErrFrame
	}
	return r.command(deliver, payload)
}

func (r Route) SupplyProof(proof []byte) ([]byte, error) {
	if len(proof) != tagBytes {
		return nil, ErrFrame
	}
	return r.command(supplyProof, proof)
}

func (r Route) Refuse(reason Refusal) ([]byte, error) {
	if !reason.valid() {
		return nil, ErrFrame
	}
	return r.command(refuse, []byte{byte(reason)})
}

// Finish frees the route only after sender-side verification of WSP5.
// A forged receipt must not evict a recoverable delivery.
func (r Route) Finish() ([]byte, error) { return r.command(finish, nil) }

type Incoming struct {
	opaque
	Route Route
	Point []byte
}
type Proof struct {
	opaque
	Route Route
	Proof []byte
}
type Departed struct {
	opaque
	Route Route
}
type Reconnecting struct {
	opaque
	Route Route
}
type RecoveryRequest struct {
	opaque
	Route   Route
	Request []byte
}
type Receipt struct {
	opaque
	Route   Route
	Receipt []byte
}

func (Incoming) senderEvent()        {}
func (Proof) senderEvent()           {}
func (Departed) senderEvent()        {}
func (Reconnecting) senderEvent()    {}
func (RecoveryRequest) senderEvent() {}
func (Receipt) senderEvent()         {}

type RoutedEvent interface {
	SenderEvent
	Routing() Route
}

func (e Incoming) Routing() Route        { return e.Route }
func (e Proof) Routing() Route           { return e.Route }
func (e Departed) Routing() Route        { return e.Route }
func (e Reconnecting) Routing() Route    { return e.Route }
func (e RecoveryRequest) Routing() Route { return e.Route }
func (e Receipt) Routing() Route         { return e.Route }

func parseRouted(kind byte, body []byte) (SenderEvent, error) {
	if len(body) < routeBytes {
		return nil, ErrFrame
	}
	lease, err := readLease(body[:leaseBytes])
	attempt := AttemptID(body[leaseBytes:])
	if err != nil || attempt == (AttemptID{}) {
		return nil, ErrFrame
	}
	route := Route{Lease: lease, Attempt: attempt}
	body = body[routeBytes:]
	switch kind {
	case incoming:
		if len(body) == pointBytes {
			return Incoming{Route: route, Point: bytes.Clone(body)}, nil
		}
	case proof:
		if len(body) == tagBytes {
			return Proof{Route: route, Proof: bytes.Clone(body)}, nil
		}
	case departed:
		if len(body) == 0 {
			return Departed{Route: route}, nil
		}
	case reconnecting:
		if len(body) == 0 {
			return Reconnecting{Route: route}, nil
		}
	case recoveryRequest:
		if validRequest(body) {
			return RecoveryRequest{Route: route, Request: bytes.Clone(body)}, nil
		}
	case receipt:
		if len(body) == tagBytes {
			return Receipt{Route: route, Receipt: bytes.Clone(body)}, nil
		}
	}
	return nil, ErrFrame
}
