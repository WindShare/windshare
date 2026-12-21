package gateway

import (
	"context"
	"encoding/binary"
	"net/netip"
	"slices"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

// Times are seconds from the initial 120-second grant. Refreshing demand
// on each pass keeps the simulated transfer live across lease boundaries.
type renewalClock struct {
	age       int
	authority *r.Authority
}

func (c *renewalClock) start(t *testing.T, gateways ...r.Gateway) {
	t.Helper()
	c.authority = r.New(r.Config{Now: func() time.Time { return time.Unix(int64(c.age), 0) }, Gateways: gateways})
	t.Cleanup(func() { c.authority.Close(context.Background()) })
	c.step(t, -2)
	c.step(t, 0)
	c.step(t, 60)
	if facts := c.authority.Facts(); len(facts) != 1 || !facts[0].ExpiresAt.Equal(time.Unix(120, 0)) {
		t.Fatal("lost reply changed publication authority", facts)
	}
}

func (c *renewalClock) step(t *testing.T, age int) {
	t.Helper()
	c.age = age
	until := time.Unix(int64(age), 0).Add(r.DefaultDemandTTL)
	if err := c.authority.SetDemand(r.Demand{ID: "path", Endpoint: request().Endpoint, Content: true, Until: until}); err != nil {
		t.Fatal(err)
	}
	c.authority.Reconcile(t.Context(), nil)
}

func TestDatagramRenewalEvidence(t *testing.T) {
	for _, protocol := range []string{"PCP", "NAT-PMP"} {
		for _, tc := range []struct {
			name     string
			resumeAt int
		}{
			{"timeout", 180}, {"malformed", 180}, {"explicit rejection", 120},
			{"before send", 120}, {"confirmed deletion", 66},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				var clock renewalClock
				var deletes, backupProbes int
				var writes []int
				wire := wireFor(protocol)
				client := datagramGateway(protocol, func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					if len(body) == 2 {
						if clock.age == 60 && tc.name == "before send" {
							return nil, context.DeadlineExceeded
						}
						return pmpResponse(body), nil
					}
					if binary.BigEndian.Uint32(body[wire.requested:]) == 0 {
						deletes++
						if tc.name == "confirmed deletion" {
							return wire.reply(body), nil
						}
						return nil, context.DeadlineExceeded
					}
					writes = append(writes, clock.age)
					if clock.age != 60 {
						return wire.reply(body), nil
					}
					switch tc.name {
					case "explicit rejection":
						reply := wire.reply(body)
						reply[3] = 2
						return reply, nil
					case "malformed":
						return []byte{1}, nil
					case "before send":
						return nil, errDatagramNotSent
					default:
						return nil, context.DeadlineExceeded
					}
				})
				backup := &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(2), Exchange: func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error) {
					backupProbes++
					return nil, r.ErrUnavailable
				}}
				clock.start(t, client, backup)
				a := clock.authority
				a.Withdraw("path")
				a.Reconcile(t.Context(), nil)
				clock.age = 63
				a.Reconcile(t.Context(), nil)
				if deletes != 1 {
					t.Fatal("release count", deletes)
				}
				beforeResume := len(writes)
				clock.step(t, 64)
				if tc.resumeAt > 66 {
					clock.step(t, 66)
					if backupProbes != 1 {
						t.Fatal("held mapping blocked independent fallback", backupProbes)
					}
					clock.step(t, tc.resumeAt-1)
					if len(a.Facts()) != 0 || len(writes) != beforeResume {
						t.Fatal("premature creation", writes, a.Facts())
					}
				}
				clock.step(t, tc.resumeAt)
				if len(a.Facts()) != 1 || len(writes) != beforeResume+1 || writes[beforeResume] != tc.resumeAt {
					t.Fatal("missed recovery after exclusion", writes, a.Facts())
				}
			})
		}
	}
}

func TestDatagramReapplyUsesOriginalIdentityOnce(t *testing.T) {
	for _, protocol := range []string{"PCP", "NAT-PMP"} {
		for _, result := range []string{"recovered", "timeout"} {
			t.Run(protocol+"/"+result, func(t *testing.T) {
				var clock renewalClock
				wire := wireFor(protocol)
				var writes []int
				var identities int
				client := datagramGateway(protocol, func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					if len(body) == 2 {
						return pmpResponse(body), nil
					}
					if binary.BigEndian.Uint32(body[wire.requested:]) == 0 {
						return wire.reply(body), nil
					}
					writes = append(writes, clock.age)
					if clock.age == 120 && protocol == "NAT-PMP" && binary.BigEndian.Uint16(body[6:8]) != 55000 {
						t.Error("lost suggested external port")
					}
					if clock.age == 60 || (clock.age == 120 && result == "timeout") {
						return nil, context.DeadlineExceeded
					}
					return wire.reply(body), nil
				})
				if p, ok := client.(*PCP); ok {
					p.Nonce = func(n []byte) (int, error) { identities++; n[0] = byte(identities); return len(n), nil }
				}
				clock.start(t, client)
				clock.step(t, 120)
				if !slices.Equal(writes, []int{0, 60, 120}) || (protocol == "PCP" && identities != 1) {
					t.Fatal("lost mapping identity", writes, identities)
				}
				if result == "recovered" {
					if len(clock.authority.Facts()) != 1 {
						t.Fatal("reapply did not restore the mapping")
					}
					return
				}
				clock.step(t, 122)
				clock.step(t, 239)
				if len(writes) != 3 || len(clock.authority.Facts()) != 0 {
					t.Fatal("kept renewing an expired term", writes)
				}
				clock.step(t, 240)
				if len(writes) != 4 || len(clock.authority.Facts()) != 1 {
					t.Fatal("lost bounded recovery", writes)
				}
			})
		}
	}
}
