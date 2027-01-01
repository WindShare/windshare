package wire

import (
	"bytes"

	"github.com/windshare/windshare/core/pairing"
)

const (
	join            = 0x81
	rejoin          = 0x82
	prove           = 0x83
	recoverDelivery = 0x84
	acknowledge     = 0x85

	answered      = 0xc1
	delivered     = 0xc2
	recoveryProof = 0xc3
	refused       = 0xc4
)

// One /join socket carries exactly one attempt. Its first frame includes
// WSP1 so there is no public lookup or extra round trip before WSP2.
func Join(slot pairing.Slot, point []byte) ([]byte, error) {
	if slot == (pairing.Slot{}) || len(point) != pointBytes {
		return nil, ErrFrame
	}
	return append(frame(join, []byte(slot.Digits())), point...), nil
}

// Rejoin requests only cB. Releasing WSP4 still requires a fresh MAC.
func Rejoin(slot pairing.Slot, id AttemptID) ([]byte, error) {
	if slot == (pairing.Slot{}) || id == (AttemptID{}) {
		return nil, ErrFrame
	}
	return append(frame(rejoin, []byte(slot.Digits())), id[:]...), nil
}

func Prove(proof []byte) ([]byte, error) {
	if len(proof) != tagBytes {
		return nil, ErrFrame
	}
	return frame(prove, proof), nil
}

func Recover(request []byte) ([]byte, error) {
	if !validRequest(request) {
		return nil, ErrFrame
	}
	return frame(recoverDelivery, request), nil
}

func Acknowledge(receipt []byte) ([]byte, error) {
	if len(receipt) != tagBytes {
		return nil, ErrFrame
	}
	return frame(acknowledge, receipt), nil
}

type JoinEvent interface{ joinEvent() }

type Answer struct {
	opaque
	Attempt AttemptID
	Point   []byte
}
type Delivery struct {
	opaque
	Payload []byte
}
type RecoveryProof struct {
	opaque
	Proof []byte
}
type Refused struct{ Reason Refusal }

func (Answer) joinEvent()        {}
func (Delivery) joinEvent()      {}
func (RecoveryProof) joinEvent() {}
func (Refused) joinEvent()       {}

func ParseJoinEvent(data []byte) (JoinEvent, error) {
	if len(data) < headerBytes || len(data) > MaxJoinEvent || data[0] != version {
		return nil, ErrFrame
	}
	body := data[headerBytes:]
	switch data[1] {
	case answered:
		if len(body) == attemptBytes+pointBytes {
			id := AttemptID(body)
			if id != (AttemptID{}) {
				return Answer{Attempt: id, Point: bytes.Clone(body[attemptBytes:])}, nil
			}
		}
	case delivered:
		if validDelivery(body) {
			return Delivery{Payload: bytes.Clone(body)}, nil
		}
	case recoveryProof:
		if len(body) == tagBytes {
			return RecoveryProof{Proof: bytes.Clone(body)}, nil
		}
	case refused:
		if len(body) == 1 && Refusal(body[0]).valid() {
			return Refused{Refusal(body[0])}, nil
		}
	}
	return nil, ErrFrame
}
