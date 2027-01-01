package spake2

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	"filippo.io/edwards25519"
)

func checkErased(t *testing.T, e *exchange) {
	t.Helper()
	zero := edwards25519.NewScalar()
	if e.w.Equal(zero) != 1 || e.private.Equal(zero) != 1 {
		t.Fatal("attempt retained scalar material")
	}
}

func TestPasswordLifetime(t *testing.T) {
	password := fixturePassword(t)
	assertPrivate(t, password)
	assertPrivate(t, &password)
	alias := password
	pA, a, err := password.Start()
	if err != nil {
		t.Fatal(err)
	}
	pB, b, err := password.Answer(pA)
	if err != nil {
		t.Fatal(err)
	}

	original := password.state.w
	var wg sync.WaitGroup
	wg.Go(alias.Destroy)
	snapshot, err := password.snapshot()
	wg.Wait()
	if err == nil {
		if snapshot.w.Equal(&original) != 1 {
			t.Fatal("partial snapshot during destruction")
		}
		snapshot.destroy()
	} else if !errors.Is(err, ErrPassword) || snapshot != nil {
		t.Fatal("unexpected snapshot after destruction")
	}
	if password.state.w.Equal(edwards25519.NewScalar()) != 1 {
		t.Fatal("password survived destruction")
	}
	for _, closed := range []Password{password, alias, {}} {
		if out, next, err := closed.Start(); !errors.Is(err, ErrPassword) || out != nil || next != nil {
			t.Fatal("started with a closed password")
		}
		if out, next, err := closed.Answer(pA); !errors.Is(err, ErrPassword) || out != nil || next != nil {
			t.Fatal("answered with a closed password")
		}
	}

	// Closing an offer cannot mutate an already owned attempt. The offer
	// owner separately decides whether an authenticated attempt may commit.
	secrets := *a.slot.Load()
	cA, pending, err := a.Initiate(pB)
	if err != nil {
		t.Fatal(err)
	}
	checkErased(t, secrets)
	cB, keyB, err := b.Confirm(cA)
	if err != nil {
		t.Fatal(err)
	}
	keyA, err := pending.Confirm(cB)
	if err != nil || !bytes.Equal(keyA.TakeBytes(), keyB.TakeBytes()) {
		t.Fatal("closing the password corrupted a live attempt")
	}
}

func TestAttemptDisposal(t *testing.T) {
	p := fixturePassword(t)
	pA, a, err := p.Start()
	if err != nil {
		t.Fatal(err)
	}
	assertPrivate(t, a)
	secrets := *a.slot.Load()
	copyA := *a
	copyA.Destroy()
	checkErased(t, secrets)
	if _, _, err := a.Initiate(pointN().Bytes()); !errors.Is(err, ErrExchange) {
		t.Fatal("disposed receiver accepted a point")
	}

	for _, cancel := range []bool{true, false} {
		_, b, err := p.Answer(pA)
		if err != nil {
			t.Fatal(err)
		}
		assertPrivate(t, b)
		state := b.slot.Load()
		copyB := *b
		if cancel {
			copyB.Destroy()
		} else if cB, key, err := copyB.Confirm(nil); !errors.Is(err, ErrConfirmation) || cB != nil || key != nil {
			t.Fatal("missing confirmation accepted")
		}
		for _, buf := range [][]byte{state.expected, state.ke, state.cB} {
			if !bytes.Equal(buf, make([]byte, len(buf))) {
				t.Fatal("failed attempt retained confirmation material")
			}
		}
		if _, _, err := b.Confirm(state.expected); !errors.Is(err, ErrConfirmation) {
			t.Fatal("sender survived cancellation or failure")
		}
	}
}

func TestDuplicateCallbacksConsumeOnce(t *testing.T) {
	p := fixturePassword(t)
	pA, a, err := p.Start()
	if err != nil {
		t.Fatal(err)
	}
	pB, b, err := p.Answer(pA)
	if err != nil {
		t.Fatal(err)
	}
	cA, pending := consumeOnce(t, *a, ErrExchange, func(copy Receiver) ([]byte, *Pending, error) {
		return copy.Initiate(pB)
	})
	cB, keyB := consumeOnce(t, *b, ErrConfirmation, func(copy Response) ([]byte, *SharedKey, error) {
		return copy.Confirm(cA)
	})
	keyA, err := pending.Confirm(cB)
	if err != nil || !bytes.Equal(keyA.TakeBytes(), keyB.TakeBytes()) {
		t.Fatal("duplicate callback corrupted the winning exchange")
	}
}

func consumeOnce[S, T any](t *testing.T, state S, consumed error, step func(S) ([]byte, *T, error)) ([]byte, *T) {
	t.Helper()
	type result struct {
		proof []byte
		next  *T
		err   error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			proof, next, err := step(state)
			results <- result{proof, next, err}
		}()
	}
	winner, duplicate := <-results, <-results
	if winner.err != nil {
		winner, duplicate = duplicate, winner
	}
	if winner.err != nil || winner.next == nil || !errors.Is(duplicate.err, consumed) || duplicate.proof != nil || duplicate.next != nil {
		t.Fatal("expected exactly one successful callback")
	}
	return winner.proof, winner.next
}

func TestConcurrentAttempts(t *testing.T) {
	p := fixturePassword(t)
	type attempt struct {
		pA, pB, cA []byte
		pending    *Pending
		response   *Response
	}
	var attempts [2]attempt
	var wg sync.WaitGroup
	for i := range attempts {
		wg.Go(func() {
			pA, a, err := p.Start()
			if err != nil {
				t.Error(err)
				return
			}
			pB, b, err := p.Answer(pA)
			if err != nil {
				t.Error(err)
				return
			}
			cA, pending, err := a.Initiate(pB)
			if err != nil {
				t.Error(err)
				return
			}
			attempts[i] = attempt{pA, pB, cA, pending, b}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	first, second := attempts[0], attempts[1]
	if bytes.Equal(first.pA, second.pA) || bytes.Equal(first.pB, second.pB) {
		t.Fatal("reused an ephemeral public point")
	}
	first.pending.Destroy()
	if proof, key, err := first.response.Confirm(second.cA); !errors.Is(err, ErrConfirmation) || proof != nil || key != nil {
		t.Fatal("accepted another attempt's proof")
	}
	if _, _, err := first.response.Confirm(first.cA); !errors.Is(err, ErrConfirmation) {
		t.Fatal("retried a failed confirmation")
	}
	cB, keyB, err := second.response.Confirm(second.cA)
	if err != nil {
		t.Fatal(err)
	}
	keyA, err := second.pending.Confirm(cB)
	if err != nil || !bytes.Equal(keyA.TakeBytes(), keyB.TakeBytes()) {
		t.Fatal("one failure affected an independent attempt")
	}
}
