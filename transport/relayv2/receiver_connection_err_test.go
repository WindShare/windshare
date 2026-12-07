package relayv2

import (
	"context"
	"errors"
	"testing"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/core/framechannel"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

func TestReceiverConnectionErrReportsSessionRetirementBeforeLinkClose(t *testing.T) {
	socket := newScriptedSocket()
	var shareID v2.ShareID
	shareID[0] = 7
	sessionID := relaySessionID(9)

	delivery, err := (v2.DescriptorDelivery{RelaySessionID: sessionID, Object: []byte("descriptor")}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	socket.respond(delivery)

	receiver, err := DialReceiver(context.Background(), ReceiverConfig{
		RelayBaseURL: "https://relay.example",
		ShareID:      shareID,
		Dial:         DialOptions{SocketDialer: socket.dial},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = receiver.Close() }()
	assertWriteMagic(t, socket, "WS2J")

	if err := receiver.Err(); err != nil {
		t.Fatalf("healthy receiver.Err() = %v, want nil", err)
	}

	// Simulate relay retiring the session when the sender disappears while
	// keeping the receiver WebSocket open until settlement drains.
	notice, err := (v2.SettlementNotice{RelaySessionID: sessionID}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	socket.respond(notice)

	for range receiver.Channel().Recv() {
	}
	if receiver.Channel().State() != framechannel.Closed {
		t.Fatalf("channel state after SettlementNotice = %v, want Closed", receiver.Channel().State())
	}
	if err := receiver.link.Err(); err != nil {
		t.Fatalf("expected socket link to still be open before teardown, got %v", err)
	}
	if err := receiver.Err(); !errors.Is(err, ErrSessionRetired) {
		t.Fatalf("receiver.Err() before link close = %v, want %v", err, ErrSessionRetired)
	}

	// A subsequent link-level protocol failure must still win over the earlier
	// retryable session retirement.
	socket.reads <- scriptedMessage{kind: websocket.MessageText, data: []byte("not-binary")}
	<-receiver.Done()
	if err := receiver.Err(); !errors.Is(err, ErrProtocol) {
		t.Fatalf("receiver.Err() after link protocol violation = %v, want %v", err, ErrProtocol)
	}
}

func TestReceiverConnectionErrPreservesSessionRetirementAcrossSocketClose(t *testing.T) {
	dialTestReceiver := func(t *testing.T, shareByte, sessionByte byte) (*scriptedSocket, *ReceiverConnection, v2.RelaySessionID) {
		t.Helper()
		socket := newScriptedSocket()
		var shareID v2.ShareID
		shareID[0] = shareByte
		sessionID := relaySessionID(sessionByte)
		delivery, err := (v2.DescriptorDelivery{RelaySessionID: sessionID, Object: []byte("descriptor")}).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		socket.respond(delivery)
		receiver, err := DialReceiver(context.Background(), ReceiverConfig{
			RelayBaseURL: "https://relay.example",
			ShareID:      shareID,
			Dial:         DialOptions{SocketDialer: socket.dial},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertWriteMagic(t, socket, "WS2J")
		return socket, receiver, sessionID
	}

	t.Run("normal post-settlement websocket close keeps ErrSessionRetired", func(t *testing.T) {
		socket, receiver, sessionID := dialTestReceiver(t, 9, 13)
		defer func() { _ = receiver.Close() }()

		notice, err := (v2.SettlementNotice{RelaySessionID: sessionID}).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		socket.respond(notice)
		for range receiver.Channel().Recv() {
		}
		assertWriteMagic(t, socket, v2.SettlementAckMagic)

		// Mirror the relay's collect_session path: closing the WebSocket after
		// SettlementAck produces a routine SocketError on the link, which must
		// not erase ErrSessionRetired from ReceiverConnection.Err().
		_ = socket.Close(websocket.StatusNormalClosure, "")
		<-receiver.Done()
		if _, isSocketErr := errors.AsType[*SocketError](receiver.link.Err()); !isSocketErr {
			t.Fatalf("receiver.link.Err() = %v, want *SocketError", receiver.link.Err())
		}
		if err := receiver.Err(); !errors.Is(err, ErrSessionRetired) {
			t.Fatalf("receiver.Err() after normal socket close = %v, want %v", err, ErrSessionRetired)
		}
	})

	t.Run("local close after SettlementNotice keeps ErrSessionRetired", func(t *testing.T) {
		socket, receiver, sessionID := dialTestReceiver(t, 10, 14)

		notice, err := (v2.SettlementNotice{RelaySessionID: sessionID}).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		socket.respond(notice)
		for range receiver.Channel().Recv() {
		}
		if err := receiver.Close(); err != nil {
			t.Fatal(err)
		}
		<-receiver.Done()
		if err := receiver.Err(); !errors.Is(err, ErrSessionRetired) {
			t.Fatalf("receiver.Err() after local close post-SettlementNotice = %v, want %v", err, ErrSessionRetired)
		}
	})

	t.Run("socket close without SettlementNotice reports ErrClosed not ErrSessionRetired", func(t *testing.T) {
		socket, receiver, _ := dialTestReceiver(t, 11, 15)
		defer func() { _ = receiver.Close() }()

		_ = socket.Close(websocket.StatusNormalClosure, "")
		<-receiver.Done()
		err := receiver.Err()
		if !errors.Is(err, ErrClosed) || errors.Is(err, ErrSessionRetired) {
			t.Fatalf("receiver.Err() without SettlementNotice = %v, want ErrClosed without ErrSessionRetired", err)
		}
	})
}

func TestReceiverConnectionErrRemainsNilOnLocalClose(t *testing.T) {
	var nilConn *ReceiverConnection
	if err := nilConn.Err(); err != nil {
		t.Fatalf("nil ReceiverConnection.Err() = %v, want nil", err)
	}

	socket := newScriptedSocket()
	var shareID v2.ShareID
	shareID[0] = 8
	sessionID := relaySessionID(11)
	delivery, err := (v2.DescriptorDelivery{RelaySessionID: sessionID, Object: []byte("descriptor")}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	socket.respond(delivery)

	receiver, err := DialReceiver(context.Background(), ReceiverConfig{
		RelayBaseURL: "https://relay.example",
		ShareID:      shareID,
		Dial:         DialOptions{SocketDialer: socket.dial},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertWriteMagic(t, socket, "WS2J")

	if err := receiver.Channel().Close(); err != nil {
		t.Fatal(err)
	}
	if err := receiver.Err(); err != nil {
		t.Fatalf("receiver.Err() after local Channel.Close() = %v, want nil", err)
	}

	if err := receiver.Close(); err != nil {
		t.Fatal(err)
	}
	<-receiver.Done()
	if err := receiver.Err(); err != nil {
		t.Fatalf("receiver.Err() after local ReceiverConnection.Close() = %v, want nil", err)
	}
}
