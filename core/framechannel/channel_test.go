package framechannel

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestSendDispositionDefaultsToAcceptedWhenOwnershipIsUncertain(t *testing.T) {
	transportErr := errors.New("transport failed")
	for name, err := range map[string]error{
		"success":             nil,
		"raw failure":         transportErr,
		"wrapped raw failure": fmt.Errorf("send: %w", transportErr),
	} {
		t.Run(name, func(t *testing.T) {
			if got := SendDispositionOf(err); got != SendAccepted {
				t.Fatalf("disposition=%d, want accepted", got)
			}
		})
	}
}

func TestClassifiedSendFailurePreservesCauseAndDisposition(t *testing.T) {
	cause := errors.New("physical lane unavailable")
	for _, test := range []struct {
		name        string
		classify    func(error) error
		disposition SendDisposition
		marker      error
	}{
		{name: "rejected", classify: RejectSend, disposition: SendRejected, marker: ErrSendRejected},
		{name: "retired", classify: RetireSend, disposition: SendRetired, marker: ErrSendRetired},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := fmt.Errorf("adapter: %w", test.classify(cause))
			if got := SendDispositionOf(err); got != test.disposition {
				t.Fatalf("disposition=%d, want %d", got, test.disposition)
			}
			if !errors.Is(err, cause) || !errors.Is(err, test.marker) {
				t.Fatalf("classified error lost identity: %v", err)
			}
			if got := test.classify(err); got != err {
				t.Fatal("same classification wrapped an already-classified error")
			}
		})
	}
}

func TestClassifiedSendFailureProvidesFallbackCause(t *testing.T) {
	if err := RejectSend(nil); !errors.Is(err, ErrSendRejected) {
		t.Fatalf("nil rejection cause=%v", err)
	}
	if err := RetireSend(nil); !errors.Is(err, ErrSendRetired) {
		t.Fatalf("nil retirement cause=%v", err)
	}
}

func TestClassifiedSendFailureCannotBeReclassified(t *testing.T) {
	cause := errors.New("first authority")
	retired := RetireSend(cause)
	if got := RejectSend(retired); got != retired || SendDispositionOf(got) != SendRetired {
		t.Fatalf("retirement was reclassified: %v disposition=%d", got, SendDispositionOf(got))
	}
	rejected := RejectSend(cause)
	if got := RetireSend(rejected); got != rejected || SendDispositionOf(got) != SendRejected {
		t.Fatalf("rejection was reclassified: %v disposition=%d", got, SendDispositionOf(got))
	}
}

type stubCapabilityChannel struct {
	controlCalls int
}

func (*stubCapabilityChannel) Send(context.Context, Frame) error         { return nil }
func (*stubCapabilityChannel) SendTerminal(context.Context, Frame) error { return nil }
func (*stubCapabilityChannel) Recv() <-chan Frame                        { return nil }
func (*stubCapabilityChannel) State() ChannelState                       { return Open }
func (*stubCapabilityChannel) Close() error                              { return nil }

func (c *stubCapabilityChannel) SendControl(context.Context, Frame) error {
	c.controlCalls++
	return nil
}

type unwrappingStubChannel struct {
	Channel
}

func (w *unwrappingStubChannel) Unwrap() Channel {
	if w == nil {
		return nil
	}
	return w.Channel
}

type shadowingControlWrapper struct {
	Channel
	controlCalls int
}

func (w *shadowingControlWrapper) Unwrap() Channel { return w.Channel }
func (w *shadowingControlWrapper) SendControl(context.Context, Frame) error {
	w.controlCalls++
	return nil
}

type opaqueSendWrapper struct {
	Channel
}

type nonComparableCyclicWrapper struct {
	Channel
	tag []byte
}

func (w nonComparableCyclicWrapper) Unwrap() Channel { return w }

func TestResolveWalksUnwrapperChainAndRespectsBoundaries(t *testing.T) {
	base := &stubCapabilityChannel{}
	nested := &unwrappingStubChannel{Channel: &unwrappingStubChannel{Channel: base}}
	resolved, ok := Resolve[ControlSender](nested)
	if !ok || resolved != base {
		t.Fatalf("Resolve(nested) = (%v, %v), want base", resolved, ok)
	}

	shadow := &shadowingControlWrapper{Channel: nested}
	outerWrapped := &unwrappingStubChannel{Channel: shadow}
	resolved, ok = Resolve[ControlSender](outerWrapped)
	if !ok || resolved != shadow {
		t.Fatalf("Resolve(shadow) = (%v, %v), want outer shadow", resolved, ok)
	}

	opaque := &unwrappingStubChannel{Channel: &opaqueSendWrapper{Channel: base}}
	if got, ok := Resolve[ControlSender](opaque); ok || got != nil {
		t.Fatalf("Resolve bypassed non-unwrapping wrapper: (%v, %v)", got, ok)
	}

	var typedNil *unwrappingStubChannel
	for name, candidate := range map[string]any{
		"nil":            nil,
		"typed nil":      typedNil,
		"nil inner":      &unwrappingStubChannel{},
		"cyclic wrapper": nonComparableCyclicWrapper{Channel: &opaqueSendWrapper{}, tag: []byte("non-comparable")},
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := Resolve[ControlSender](candidate); ok || got != nil {
				t.Fatalf("Resolve(%s) = (%v, %v), want (nil, false)", name, got, ok)
			}
		})
	}
}
