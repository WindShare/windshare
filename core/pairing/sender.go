package pairing

import (
	"errors"
	"fmt"
	"io"

	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

var (
	ErrInvalidRequest = errors.New("pairing: invalid receiver request")
	ErrAuthentication = errors.New("pairing: receiver authentication failed")
	ErrInactive       = errors.New("pairing: inactive protocol state")
)

// Sender shares one password derivation across independent attempts for a code.
// Copies of each handle share its lifetime. Destroy never revokes a successor.
type Sender struct{ password spake2.Password }

func NewSender(ctx Context, code Code) (Sender, error) {
	password, err := derivePassword(ctx, code)
	if err != nil {
		return Sender{}, err
	}
	return Sender{password}, nil
}

// Answer accepts WSP1 and returns WSP2. The offer owner must reserve an
// attempt before sending WSP2 and enforce its own deadlines and concurrency.
func (s Sender) Answer(pA []byte) ([]byte, SenderAttempt, error) {
	pB, response, err := s.password.Answer(pA)
	switch {
	case errors.Is(err, spake2.ErrPeerPoint):
		return nil, SenderAttempt{}, ErrInvalidRequest
	case errors.Is(err, spake2.ErrPassword):
		return nil, SenderAttempt{}, ErrInactive
	case err != nil:
		return nil, SenderAttempt{}, err
	}
	return pB, SenderAttempt{*response}, nil
}

// Destroy prevents new attempts. The offer owner separately cancels any
// attempts already in flight, including a concurrent Answer that won the race.
func (s Sender) Destroy() { s.password.Destroy() }

// SenderAttempt allows one verification, even when several callbacks
// receive the same WSP3 or the first proof is malformed.
type SenderAttempt struct{ response spake2.Response }

// Authenticate consumes WSP3. Only ErrAuthentication represents a failed
// verification. ErrInactive means a duplicate or cancelled callback.
func (a SenderAttempt) Authenticate(cA []byte) (AuthenticatedAttempt, error) {
	cB, key, err := a.response.Confirm(cA)
	switch {
	case errors.Is(err, spake2.ErrExchange):
		return AuthenticatedAttempt{}, ErrInactive
	case errors.Is(err, spake2.ErrConfirmation):
		return AuthenticatedAttempt{}, ErrAuthentication
	case err != nil:
		return AuthenticatedAttempt{}, err
	}
	return AuthenticatedAttempt{&authenticatedSession{cB, key}}, nil
}

func (a SenderAttempt) Destroy() { a.response.Destroy() }

// AuthenticatedAttempt proves receiver authentication independently of
// local capability encoding and the offer owner's final authorization.
type AuthenticatedAttempt struct{ session *authenticatedSession }

type authenticatedSession struct {
	proof []byte
	key   *spake2.SharedKey
}

// Taking the session key also grants exclusive ownership of its proof.
// A racing Destroy must leave both buffers to the winning callback.
func (a AuthenticatedAttempt) take() (proof, key []byte) {
	if a.session == nil {
		return nil, nil
	}
	key = a.session.key.TakeBytes()
	if key == nil {
		return nil, nil
	}
	return a.session.proof, key
}

func (a AuthenticatedAttempt) Destroy() {
	proof, key := a.take()
	clear(proof)
	clear(key)
}

func (Sender) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing sender]")
}

func (SenderAttempt) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing attempt]")
}

func (AuthenticatedAttempt) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing authenticated attempt]")
}
