package spake2

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sync"

	"filippo.io/edwards25519"
)

var ErrPassword = errors.New("spake2: unavailable password")

// Binding is fixed by the pickup profile before any network messages arrive.
type Binding struct {
	IdentityA, IdentityB string
	AAD                  [sha256.Size]byte
}

// Copies share one erasure decision. Destroy prevents new snapshots. An
// attempt already in flight has its own lifetime and must be cancelled
// separately by the offer owner.
type Password struct{ state *passwordState }

type passwordState struct {
	mu      sync.Mutex
	w       edwards25519.Scalar
	binding Binding
}

func NewPassword(w *edwards25519.Scalar, binding Binding) Password {
	state := &passwordState{binding: binding}
	state.w.Set(w)
	return Password{state}
}

func (p Password) snapshot() (*exchange, error) {
	if p.state == nil {
		return nil, ErrPassword
	}
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	if p.state.w.Equal(edwards25519.NewScalar()) == 1 {
		return nil, ErrPassword
	}
	return &exchange{w: p.state.w, binding: p.state.binding}, nil
}

func (p Password) Destroy() {
	if p.state != nil {
		p.state.mu.Lock()
		p.state.w = edwards25519.Scalar{}
		p.state.mu.Unlock()
	}
}

func (Password) Format(state fmt.State, _ rune) { _, _ = io.WriteString(state, "[spake2]") }
