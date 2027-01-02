package pairing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine/internal/share"
)

// The relay controls only routing and loss. Both endpoints run the real
// protocol so a second authentication cannot impersonate a recovery.
type pickupFixture struct {
	client   Client
	request  PickupRequest
	id       wire.AttemptID
	sender   pairing.Sender
	waiting  pairing.PendingReceipt
	payload  []byte
	retained link.Link
}

func newPickupFixture(t *testing.T) *pickupFixture {
	t.Helper()
	pool, source := testPool(t)
	code, err := pairing.ParseCode("002 031 004")
	if err != nil {
		t.Fatal(err)
	}
	binding, err := pairing.NewContext(pool.Directory.network.Service, code.Slot())
	if err != nil {
		t.Fatal(err)
	}
	sender, err := pairing.NewSender(binding, code)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sender.Destroy)
	f := &pickupFixture{client: Client{Directory: pool.Directory}, sender: sender, id: wire.AttemptID{1}}
	f.request = PickupRequest{Code: code, Frontend: source.Frontend, Accept: func(got link.Link) bool {
		if f.retained.ReadSecret != nil {
			t.Fatal("accepted twice")
		}
		f.retained = got
		return true
	}}
	t.Cleanup(func() { f.waiting.Destroy() })
	return f
}

const (
	joinCommand    = 0x81
	proveCommand   = 0x83
	recoverCommand = 0x84
	receiptCommand = 0x85
	answerEvent    = 0xc1
	deliveryEvent  = 0xc2
	recoveryEvent  = 0xc3
	refusalEvent   = 0xc4
)

func (f *pickupFixture) initial(t *testing.T) *pipe {
	t.Helper()
	first := newPipe()
	var attempt pairing.SenderAttempt
	t.Cleanup(func() { attempt.Destroy() })
	first.reply = func(frame []byte) []byte {
		switch frame[1] {
		case joinCommand:
			slot := f.request.Code.Slot().Digits()
			if !bytes.HasPrefix(frame[frameHeader:], []byte(slot)) {
				t.Fatal("wrong public slot")
			}
			point, pending, err := f.sender.Answer(frame[frameHeader+len(slot):])
			if err != nil {
				t.Fatal(err)
			}
			attempt = pending
			return append(append([]byte{1, answerEvent}, f.id[:]...), point...)
		case proveCommand:
			auth, err := attempt.Authenticate(frame[frameHeader:])
			if err != nil {
				t.Fatal(err)
			}
			capability, err := link.NewSenderAuthenticated(bytes.Repeat([]byte{9}, link.ReadSecretBytes),
				make([]byte, ed25519.PublicKeySize), []string{"https://files.example"})
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := auth.Prepare(capability)
			if err != nil {
				t.Fatal(err)
			}
			f.payload, f.waiting, err = prepared.Commit()
			if err != nil {
				t.Fatal(err)
			}
			return append([]byte{1, deliveryEvent}, f.payload...)
		default:
			t.Fatalf("unexpected command %x", frame[1])
			return nil
		}
	}
	f.client.connect = func(context.Context, networkendpoint.Pairing) (socket, error) {
		if first.closed.Load() {
			t.Fatal("unexpected reconnect")
		}
		return first, nil
	}
	return first
}

func TestPickupRecoversOnlyTheCommittedDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPickupFixture(t)
		first := f.initial(t)
		reply := first.reply
		first.reply = func(frame []byte) []byte {
			event := reply(frame)
			if frame[1] == proveCommand {
				return nil // Wait for the first WSP4 read deadline.
			}
			return event
		}
		var previous *pipe
		var throttled time.Time
		const cooldown = 6 * time.Second
		var dials, recoveries, receipts int
		f.client.connect = func(_ context.Context, endpoint networkendpoint.Pairing) (socket, error) {
			if endpoint.BaseURL != f.client.Directory.network.Service || previous != nil && !previous.closed.Load() {
				t.Fatal("recovery changed service or kept the previous route")
			}
			dials++
			switch dials {
			case 1:
				previous = first
				return first, nil
			case 2:
				throttled = time.Now()
				return nil, &busyUpgrade{retryAfter: cooldown}
			case 3:
				if time.Since(throttled) < cooldown {
					t.Fatal("ignored Retry-After")
				}
				previous = newPipe()
				previous.incoming <- []byte{1, refusalEvent, byte(wire.Unavailable)}
				return previous, nil
			case 4, 5:
			default:
				t.Fatal("too many dials")
			}
			conn := newPipe()
			previous = conn
			rejoin, _ := wire.Rejoin(f.request.Code.Slot(), f.id)
			conn.reply = func(frame []byte) []byte {
				switch {
				case bytes.Equal(frame, rejoin):
					return append([]byte{1, recoveryEvent}, f.waiting.RecoveryProof()...)
				case frame[1] == recoverCommand:
					recoveries++
					payload := f.waiting.Recover(frame[frameHeader:])
					if !bytes.Equal(payload, f.payload) {
						t.Fatal("stale or invalid recovery request")
					}
					if recoveries == 1 {
						conn.incoming <- nil
						return nil
					}
					return append([]byte{1, deliveryEvent}, payload...)
				case frame[1] == receiptCommand:
					receipts++
					if receipts == 1 {
						return append([]byte{1, deliveryEvent}, f.payload...)
					}
					if !f.waiting.Confirm(frame[frameHeader:]) {
						t.Fatal("receipt did not authenticate the delivery")
					}
				default:
					t.Fatal("new authentication or changed attempt")
				}
				return nil
			}
			return conn, nil
		}
		send, err := f.client.Receive(t.Context(), f.request)
		if err != nil || receipts != 0 || recoveries != 2 || f.retained.ReadSecret == nil {
			t.Fatal("adoption", err, receipts, recoveries)
		}
		send(t.Context())
		writes := previous.recorded()
		if receipts != 2 || !bytes.Equal(writes[2], writes[3]) || !previous.closed.Load() || f.retained.ReadSecret[0] != 9 {
			t.Fatal("lost access or incorrect receipt replay")
		}
	})
}

func TestPickupChecksIntentBeforeSpendingAndBeforeAdoption(t *testing.T) {
	f := newPickupFixture(t)
	first := f.initial(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.request.CanAccept = func() bool {
		if len(first.recorded()) != 0 {
			cancel()
		}
		return true
	}
	if send, err := f.client.Receive(ctx, f.request); !errors.Is(err, context.Canceled) || send != nil ||
		!first.closed.Load() || len(first.recorded()) != 1 {
		t.Fatal("cancelled pickup sent WSP3", err)
	}

	second := f.initial(t)
	f.request.CanAccept = nil
	var secret []byte
	f.request.Accept = func(got link.Link) bool { secret = got.ReadSecret; return false }
	send, err := f.client.Receive(t.Context(), f.request)
	if !errors.Is(err, ErrUncertain) || !errors.Is(err, ErrBlocked) || send != nil ||
		len(second.recorded()) != 2 || !second.closed.Load() || !bytes.Equal(secret, make([]byte, link.ReadSecretBytes)) {
		t.Fatal("rejected handoff retained authority or acknowledged delivery", err)
	}
}

type stalledReceipt struct{ *pipe }

func (c stalledReceipt) Write(ctx context.Context, kind websocket.MessageType, data []byte) error {
	if data[1] != receiptCommand {
		return c.pipe.Write(ctx, kind, data)
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestPickupConfirmationCannotHoldOrRevokeAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPickupFixture(t)
		conn := f.initial(t)
		f.client.connect = func(context.Context, networkendpoint.Pairing) (socket, error) {
			return stalledReceipt{conn}, nil
		}
		send, err := f.client.Receive(t.Context(), f.request)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		go send(t.Context())
		synctest.Wait()
		if conn.closed.Load() || time.Since(start) != 0 || f.retained.ReadSecret == nil {
			t.Fatal("could not start JOIN while WSP5 was in flight")
		}
		time.Sleep(writeTimeout)
		synctest.Wait()
		if !conn.closed.Load() || f.retained.ReadSecret[0] != 9 || f.waiting.RecoveryProof() == nil {
			t.Fatal("receipt timeout leaked socket, revoked access or confirmed delivery")
		}
	})
}

func TestPickupRecoveryCannotExtendOriginalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dials := 0
		var p pickup
		p.connect = func(ctx context.Context, _ networkendpoint.Pairing) (socket, error) {
			dials++
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(dialTimeout):
				return nil, ErrUnavailable
			}
		}
		start := time.Now()
		send, err := p.receiveDelivery(t.Context(), submitted{}, PickupRequest{})
		if send != nil || !errors.Is(err, ErrUncertain) || !errors.Is(err, context.DeadlineExceeded) || dials < 2 || time.Since(start) != share.PairingReceiptTimeout {
			t.Fatal("recovery exceeded its original budget", err, dials, time.Since(start))
		}
		p.connect = func(context.Context, networkendpoint.Pairing) (socket, error) {
			return nil, &busyUpgrade{retryAfter: time.Hour}
		}
		start = time.Now()
		_, err = p.receiveDelivery(t.Context(), submitted{}, PickupRequest{})
		if !errors.Is(err, ErrUncertain) || !errors.Is(err, ErrBusy) || time.Since(start) != rejoinDelays[0] {
			t.Fatal("waited for an impossible recovery", err, time.Since(start))
		}
	})
}
