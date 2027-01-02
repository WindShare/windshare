package wire

import "encoding/binary"

const (
	register = 0x01
	activate = 0x02
	renew    = 0x03
	resume   = 0x04
	release  = 0x05

	reserved = 0x41
	live     = 0x42
	released = 0x43
	rejected = 0x44
)

type Mode byte

const (
	Single   Mode = 1
	Reusable Mode = 2
)

type Rejection byte

const (
	LeaseLost          Rejection = 1
	Full               Rejection = 2
	Forbidden          Rejection = 3
	GenerationMismatch Rejection = 4
	Throttled          Rejection = 5
)

// Request numbers increase strictly within a sender connection. A response
// belongs to one operation, never to the most recently opened offer.
type Request uint32

func (id Request) command(kind byte) []byte {
	return binary.BigEndian.AppendUint32([]byte{version, kind}, uint32(id))
}

func Register(id Request, mode Mode) ([]byte, error) {
	if id == 0 || (mode != Single && mode != Reusable) {
		return nil, ErrFrame
	}
	return append(id.command(register), byte(mode)), nil
}

func (l Lease) control(kind byte, id Request) ([]byte, error) {
	if id == 0 || l == (Lease{}) {
		return nil, ErrFrame
	}
	return l.appendTo(id.command(kind)), nil
}

func (l Lease) Activate(id Request) ([]byte, error) { return l.control(activate, id) }
func (l Lease) Renew(id Request) ([]byte, error)    { return l.control(renew, id) }
func (l Lease) Release(id Request) ([]byte, error)  { return l.control(release, id) }

// Count every resume sent, including those whose response was lost. A
// delayed resume from an old socket cannot displace its replacement.
func (l Lease) Resume(id Request, epoch uint32) ([]byte, error) {
	if epoch == 0 {
		return nil, ErrFrame
	}
	data, err := l.control(resume, id)
	if err != nil {
		return nil, err
	}
	return binary.BigEndian.AppendUint32(data, epoch), nil
}

type SenderEvent interface{ senderEvent() }

type Reserved struct {
	opaque
	Request Request
	Lease   Lease
}
type Live struct {
	Request    Request
	TTLSeconds uint16
}
type Released struct{ Request Request }
type Rejected struct {
	Request Request
	Reason  Rejection
}

func (Reserved) senderEvent() {}
func (Live) senderEvent()     {}
func (Released) senderEvent() {}
func (Rejected) senderEvent() {}

type ControlReply interface {
	SenderEvent
	RequestID() Request
}

func (e Reserved) RequestID() Request { return e.Request }
func (e Live) RequestID() Request     { return e.Request }
func (e Released) RequestID() Request { return e.Request }
func (e Rejected) RequestID() Request { return e.Request }

func ParseSenderEvent(data []byte) (SenderEvent, error) {
	if len(data) < headerBytes+requestBytes || len(data) > MaxSenderEvent || data[0] != version {
		return nil, ErrFrame
	}
	kind, body := data[1], data[headerBytes:]
	if kind >= incoming && kind <= receipt {
		return parseRouted(kind, body)
	}
	id := Request(binary.BigEndian.Uint32(body))
	if id == 0 {
		return nil, ErrFrame
	}
	body = body[requestBytes:]
	switch kind {
	case reserved:
		lease, err := readLease(body)
		if err == nil {
			return Reserved{Request: id, Lease: lease}, nil
		}
	case live:
		if len(body) == 2 && binary.BigEndian.Uint16(body) > 0 {
			return Live{id, binary.BigEndian.Uint16(body)}, nil
		}
	case released:
		if len(body) == 0 {
			return Released{id}, nil
		}
	case rejected:
		if len(body) == 1 && Rejection(body[0]) >= LeaseLost && Rejection(body[0]) <= Throttled {
			return Rejected{id, Rejection(body[0])}, nil
		}
	}
	return nil, ErrFrame
}
