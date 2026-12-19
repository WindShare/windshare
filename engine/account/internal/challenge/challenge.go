// Package challenge models authority prompts independently of local storage and UI.
package challenge

import "time"

const (
	Email           = "email"
	Work            = "proof_of_work"
	maximumWorkBits = 32
	maximumIDBytes  = 64
)

type Descriptor struct {
	ID               string `json:"id"`
	Mode             string `json:"mode"`
	Bits             uint8  `json:"bits"`
	ExpiresAt        uint64 `json:"expires_at"`
	DeliveryRevision uint64 `json:"delivery_revision,omitempty"`
}

func (d Descriptor) ValidWork() bool {
	return d.Mode == Work && d.DeliveryRevision == 0 && d.ID != "" && len(d.ID) <= maximumIDBytes &&
		d.Bits > 0 && d.Bits <= maximumWorkBits
}

func (d Descriptor) IsDelivery() bool {
	return d.Mode == Email && d.ID != "" && len(d.ID) <= maximumIDBytes && d.Bits == 0 && d.DeliveryRevision != 0
}

type EmailState uint8

const (
	NoEmail EmailState = iota
	AwaitingDelivery
	Delivered
	Expired
)

func (d Descriptor) EmailState(now time.Time) EmailState {
	switch {
	case d.Mode != Email || d.Bits != 0:
		return NoEmail
	case d.ID == "" && d.DeliveryRevision == 0:
		return AwaitingDelivery
	case !d.IsDelivery():
		return NoEmail
	case d.ExpiresAt <= uint64(now.Unix()):
		return Expired
	default:
		return Delivered
	}
}

func (d Descriptor) HasEmailCode(now time.Time) bool { return d.EmailState(now) == Delivered }
