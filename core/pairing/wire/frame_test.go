package wire

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/windshare/windshare/core/pairing"
)

func TestServiceContract(t *testing.T) {
	data, err := os.ReadFile("../../testvectors/pairing-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Cases []struct {
			Name, Direction, Hex string
			Valid                bool
		}
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	slot, err := pairing.ParseSlot("042")
	if err != nil {
		t.Fatal(err)
	}
	lease := Lease{slot, [32]byte(bytes.Repeat([]byte{0xab}, 32))}
	id := AttemptID(bytes.Repeat([]byte{0xcd}, 16))
	route := Route{lease, id}
	const op Request = 0x01020304
	point := bytes.Repeat([]byte{0x11}, 32)
	tag := bytes.Repeat([]byte{0x22}, 32)
	payload := bytes.Repeat([]byte{0x33}, 80)
	recovery := append([]byte{0, 0, 0, 7}, tag...)
	must := func(encoded []byte, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	commands := map[string][]byte{
		"single":      must(Register(op, Single)),
		"reusable":    must(Register(op, Reusable)),
		"activate":    must(lease.Activate(op)),
		"renew":       must(lease.Renew(op)),
		"resume":      must(lease.Resume(op, 3)),
		"release":     must(lease.Release(op)),
		"answer":      must(route.Answer(point)),
		"deliver":     must(route.Deliver(payload)),
		"supply":      must(route.SupplyProof(tag)),
		"refuse":      must(route.Refuse(Busy)),
		"finish":      must(route.Finish()),
		"join":        must(Join(slot, point)),
		"rejoin":      must(Rejoin(slot, id)),
		"prove":       must(Prove(tag)),
		"recover":     must(Recover(recovery)),
		"acknowledge": must(Acknowledge(tag)),
	}
	events := map[string]any{
		"reserved":      Reserved{Request: op, Lease: lease},
		"live":          Live{op, 45},
		"released":      Released{op},
		"lost":          Rejected{op, LeaseLost},
		"full":          Rejected{op, Full},
		"forbidden":     Rejected{op, Forbidden},
		"generation":    Rejected{op, GenerationMismatch},
		"throttled":     Rejected{op, Throttled},
		"incoming":      Incoming{Route: route, Point: point},
		"proof":         Proof{Route: route, Proof: tag},
		"departed":      Departed{Route: route},
		"reconnecting":  Reconnecting{Route: route},
		"request":       RecoveryRequest{Route: route, Request: recovery},
		"receipt":       Receipt{Route: route, Receipt: tag},
		"answered":      Answer{Attempt: id, Point: point},
		"delivered":     Delivery{Payload: payload},
		"recoveryProof": RecoveryProof{Proof: tag},
		"unavailable":   Refused{Unavailable},
		"busy":          Refused{Busy},
		"rateLimited":   Refused{RateLimited},
	}
	for _, tc := range vectors.Cases {
		raw, err := hex.DecodeString(tc.Hex)
		if err != nil {
			t.Fatal(err)
		}
		sender, se := ParseSenderEvent(raw)
		join, je := ParseJoinEvent(raw)
		if (se == nil) != (tc.Valid && tc.Direction == "toSender") || (je == nil) != (tc.Valid && tc.Direction == "toJoin") {
			t.Fatalf("%s: unexpected sender/join validity %v/%v", tc.Name, se, je)
		}
		if !tc.Valid {
			continue
		}
		if command, ok := commands[tc.Name]; ok {
			if !bytes.Equal(command, raw) {
				t.Fatalf("%s: encoding mismatch", tc.Name)
			}
			delete(commands, tc.Name)
			continue
		}
		clear(raw)
		var got any = sender
		if join != nil {
			got = join
		}
		if got == nil || !reflect.DeepEqual(got, events[tc.Name]) {
			t.Fatalf("%s: decoded event mismatch or aliased input", tc.Name)
		}
		delete(events, tc.Name)
	}
	if len(commands)+len(events) > 0 {
		t.Fatal("missing wire vectors")
	}
}

func TestFrameBoundsAndRedaction(t *testing.T) {
	slot, _ := pairing.ParseSlot("999")
	lease := Lease{slot, [32]byte{1}}
	route := Route{lease, AttemptID{1}}
	invalid := func(raw []byte, err error) {
		t.Helper()
		if !errors.Is(err, ErrFrame) || raw != nil {
			t.Fatal("invalid frame emitted")
		}
	}
	invalid(Register(0, Single))
	invalid(Register(1, 0))
	invalid(Lease{}.Activate(1))
	invalid(lease.Resume(1, 0))
	invalid(lease.Resume(0, 1))
	invalid(Route{}.Finish())
	invalid(route.Answer(nil))
	invalid(route.Deliver(make([]byte, pairing.MinDeliveryBytes-1)))
	invalid(route.Deliver(make([]byte, pairing.MaxDeliveryBytes+1)))
	invalid(route.SupplyProof(nil))
	invalid(route.Refuse(4))
	invalid(Join(slot, nil))
	invalid(Join(pairing.Slot{}, make([]byte, 32)))
	invalid(Rejoin(slot, AttemptID{}))
	invalid(Prove(nil))
	invalid(Recover(make([]byte, 36)))
	invalid(Acknowledge(nil))
	for _, n := range []int{pairing.MinDeliveryBytes, pairing.MaxDeliveryBytes} {
		raw, err := route.Deliver(make([]byte, n))
		if err != nil || len(raw) != headerBytes+routeBytes+n {
			t.Fatal("delivery budget mismatch")
		}
	}
	for _, data := range [][]byte{nil, {version}, {version, 0x50, 0, 0, 0, 0}, make([]byte, MaxSenderEvent+1), make([]byte, MaxJoinEvent+1)} {
		if _, err := ParseJoinEvent(data); err == nil {
			t.Fatal("accepted malformed join event")
		}
		if _, err := ParseSenderEvent(data); err == nil {
			t.Fatal("accepted malformed sender event")
		}
	}
	for _, v := range []any{lease, route, Reserved{Lease: lease}, Delivery{Payload: []byte("sensitive")}, Proof{Route: route, Proof: []byte("sensitive")}} {
		encoded, err := json.Marshal(v)
		if err != nil || (string(encoded) != "null" && string(encoded) != "{}") {
			t.Fatal("unexpected serialization")
		}
		if !bytes.HasPrefix([]byte(fmt.Sprintf("%#v", v)), []byte("[pairing ")) {
			t.Fatal("exposed frame through diagnostics")
		}
	}
}
