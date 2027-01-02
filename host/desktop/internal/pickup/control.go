// Package pickup binds desktop commands to one published share. The engine
// remains the sole owner of credentials, leases and delivery decisions.
package pickup

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/engine"
)

type Sender interface {
	PickupEntry() (engine.PickupEntry, error)
	StartPairing(engine.PairingMode) (uint64, error)
	PairingStatus() engine.PairingStatus
	PairingCode(uint64) (pairing.Code, error)
	ClosePairing(uint64)
}

const (
	Open     = "open"
	Read     = "read"
	Close    = "close"
	Single   = "single"
	Reusable = "reusable"
)

var (
	ErrInactive    = errors.New("pickup is no longer available")
	ErrUnsupported = errors.New("pickup is not supported by this entry")
	errInvalid     = errors.New("invalid pickup command")
)

type Input struct {
	Action     string `json:"action"`
	Generation uint64 `json:"generation"`
	Mode       string `json:"mode,omitempty"`
}

// A private reply can be serialized, but formatting it for diagnostics
// still uses the credential's redacted representation.
type Credential struct{ code pairing.Code }

func (c Credential) MarshalJSON() ([]byte, error) { return json.Marshal(c.code.Digits()) }

type Control struct{ current *receipt }

type receipt struct {
	requestID  string
	input      Input
	entry      engine.PickupEntry
	generation uint64
}

// Under the application lock, compare the generation seen by the panel
// before reserving its successor. Only the latest receipt is needed:
// any older replay has an obsolete predecessor, even after closing.
func (c *Control) Execute(task Sender, id string, in Input) (*Credential, error) {
	var generation uint64
	if r := c.current; r != nil {
		if id == r.requestID {
			if in == r.input {
				return nil, nil
			}
			return nil, errInvalid
		}
		generation = r.generation
	}
	if id == "" || generation != in.Generation {
		return nil, ErrInactive
	}
	if in.Action == Open {
		return nil, c.open(task, id, in)
	}
	if generation == 0 || in.Mode != "" {
		return nil, errInvalid
	}
	switch in.Action {
	case Close:
		task.ClosePairing(generation)
		return nil, nil
	case Read:
		code, err := task.PairingCode(generation)
		if err != nil {
			return nil, ErrInactive
		}
		return &Credential{code}, nil
	default:
		return nil, errInvalid
	}
}

func (c *Control) open(task Sender, id string, in Input) error {
	entry, err := task.PickupEntry()
	if err != nil {
		return ErrUnsupported
	}
	var mode engine.PairingMode
	switch in.Mode {
	case Single:
		mode = engine.SinglePickup
	case Reusable:
		if entry.RepeatAccess != engine.RepeatWithAccount && entry.RepeatAccess != engine.RepeatByDeployment {
			return ErrUnsupported
		}
		mode = engine.ReusablePickup
	default:
		return errInvalid
	}
	generation, err := task.StartPairing(mode)
	if err != nil {
		return ErrInactive
	}
	c.current = &receipt{id, in, entry, generation}
	return nil
}

type View struct {
	Generation       uint64                `json:"generation"`
	Mode             string                `json:"mode"`
	Phase            engine.PairingPhase   `json:"phase"`
	PageURL          string                `json:"page_url"`
	RepeatAccess     engine.RepeatAccess   `json:"repeat_access"`
	Suspended        bool                  `json:"suspended,omitempty"`
	ExpiresAtMS      int64                 `json:"expires_at_ms,omitempty"`
	IdleExpiresAtMS  int64                 `json:"idle_expires_at_ms,omitempty"`
	Confirmed        uint64                `json:"confirmed"`
	LastDelivery     engine.DeliveryResult `json:"last_delivery,omitempty"`
	LastDeliveryAtMS int64                 `json:"last_delivery_at_ms,omitempty"`
	Problem          engine.PairingProblem `json:"problem,omitempty"`
}

func (c Control) View(task Sender) *View {
	r := c.current
	if r == nil {
		return nil
	}
	s := task.PairingStatus()
	if s.Generation != r.generation {
		return nil
	}
	return &View{
		Generation: s.Generation, Mode: r.input.Mode, Phase: s.Phase,
		PageURL: r.entry.PageURL, RepeatAccess: r.entry.RepeatAccess,
		Suspended: s.Suspended, ExpiresAtMS: millis(s.ExpiresAt), IdleExpiresAtMS: millis(s.IdleExpiresAt),
		Confirmed: s.Confirmed, LastDelivery: s.LastDelivery, LastDeliveryAtMS: millis(s.LastDeliveryAt),
		Problem: s.Problem,
	}
}

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}
