package protocolcontract

import (
	"bytes"
	"testing"

	p "github.com/windshare/windshare/core/session/protocolsession"
)

func turnControlCases(t *testing.T) []any {
	t.Helper()
	var cases []any
	add := func(name string, sender bool, body []byte, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		role, other := p.RoleReceiver, p.RoleSender
		if sender {
			role, other = other, role
		}
		if err := p.ValidateSessionControlBody(role, p.MessageTURNControl, body); err != nil {
			t.Fatal(name, err)
		}
		if p.ValidateSessionControlBody(other, p.MessageTURNControl, body) == nil {
			t.Fatal(name, "accepted in opposite direction")
		}
		cases = append(cases, map[string]any{"name": name, "sender": sender, "bodyB64": b64(body)})
	}
	for _, d := range []p.TURNDemand{
		{RequestID: 1, Mode: p.TURNParallel},
		{RequestID: 2, Mode: p.TURNAll, ServiceIDs: []string{"home"}},
		{RequestID: 3, Mode: p.TURNAll, ServiceIDs: []string{"\ufeffhome\ufeff", "home\u0085relay", "caf?"}},
	} {
		b, err := p.EncodeTURNDemand(d)
		add("demand", false, b, err)
	}
	home := p.TURNGrant{ServiceID: "home", GrantID: p.TURNGrantID{1}, URLs: []string{"turn:localhost:3478", "turns:example.org:443?transport=tcp"}, Username: "guest", Password: "fixture", ValidForMS: 1800000, RenewAfterMS: 1770000}
	rebound := home
	rebound.Role = p.TURNRoleFallback
	rebound.ValidForMS, rebound.RenewAfterMS = 31_000, 1_000
	for _, g := range []p.TURNGrants{
		{RequestID: 1, Status: p.TURNOK, HasFallback: true},
		{RequestID: 2, Status: p.TURNOK, Grants: []p.TURNGrant{home}},
		{RequestID: 3, Status: p.TURNUnconfigured}, {RequestID: 4, Status: p.TURNRetryLater, HasFallback: true},
		{RequestID: 5, Status: p.TURNPartialRetryable, Grants: []p.TURNGrant{home}, Recheck: p.TURNRecheck{ParallelMS: 2000, FallbackMS: 120_000}},
		{RequestID: 6, Status: p.TURNOK, Recheck: p.TURNRecheck{FallbackMS: p.MaxTURNRecheckMS}},
		{RequestID: 7, Status: p.TURNOK, Grants: []p.TURNGrant{rebound}},
	} {
		b, err := p.EncodeTURNGrants(g)
		add("grants", true, b, err)
	}
	reject := func(name string, sender bool, wire []any) {
		t.Helper()
		body := canonical(t, wire)
		if _, err := p.DecodeTURNDemand(body); err == nil {
			t.Fatal(name, "accepted invalid demand")
		}
		if _, err := p.DecodeTURNGrants(body); err == nil {
			t.Fatal(name, "accepted invalid grants")
		}
		cases = append(cases, map[string]any{"name": name, "sender": sender, "bodyB64": b64(body), "valid": false})
	}
	reject("unknown demand mode", false, []any{3, 1, 1, 3, []string{}})
	for _, id := range []string{"\u0085home", "home\u0085", "home\u00a0", "cafe\u0301"} {
		reject("invalid service ID", false, []any{3, 1, 1, 2, []string{id}})
	}
	badRole := home
	badRole.Role = 2
	reject("unknown service role", true, []any{3, 2, 1, 1, false, p.TURNRecheck{}, []p.TURNGrant{badRole}})
	reject("unknown grant status", true, []any{3, 2, 1, 5, false, p.TURNRecheck{}, []p.TURNGrant{}})
	reject("partial without grants", true, []any{3, 2, 1, 4, true, p.TURNRecheck{}, []p.TURNGrant{}})
	reject("retry with grants", true, []any{3, 2, 1, 3, true, p.TURNRecheck{}, []p.TURNGrant{home}})
	reject("unconfigured with grants", true, []any{3, 2, 1, 2, false, p.TURNRecheck{}, []p.TURNGrant{home}})
	reject("unconfigured with fallback", true, []any{3, 2, 1, 2, true, p.TURNRecheck{}, []p.TURNGrant{}})
	reject("unconfigured with cooldown", true, []any{3, 2, 1, 2, false, p.TURNRecheck{ParallelMS: 1}, []p.TURNGrant{}})
	for _, delays := range [][]uint64{{0}, {0, 0, 0}, {p.MaxTURNRecheckMS + 1, 0}, {0, p.MaxTURNRecheckMS + 1}} {
		reject("invalid recheck windows", true, []any{3, 2, 1, 1, false, delays, []p.TURNGrant{}})
	}
	for _, times := range [][2]uint64{{1, 2}, {0, 1}, {1, 0}} {
		invalid := home
		invalid.ValidForMS, invalid.RenewAfterMS = times[0], times[1]
		reject("invalid renewal", true, []any{3, 2, 1, 1, false, p.TURNRecheck{}, []p.TURNGrant{invalid}})
	}
	return cases
}

func TestTURNRejectsAmbiguousWireValues(t *testing.T) {
	id := p.TURNGrantID{1}
	row := func(grantID p.TURNGrantID, endpoint string) []any {
		return []any{"home", grantID, []string{endpoint}, "user", "password", 0, 0, p.TURNRoleParallel}
	}
	grants := func(rows ...[]any) []any { return []any{3, 2, 1, 1, false, p.TURNRecheck{}, rows} }
	valid := row(id, "turn:localhost")
	for _, invalid := range []any{
		[]any{3, 1, 1, 1, []string{"home", "home"}}, []any{3, 3, 1, 1, []string{}},
		grants(valid, valid), grants(row(p.TURNGrantID{}, "turn:localhost")),
		grants(row(id, "turn:[::::]")), grants(row(id, "turns:bad_host:443")),
		grants(row(id, "turn:u@host")), grants(row(id, "turn:host:65536")),
	} {
		body, err := p.EncodeBody(invalid)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.DecodeTURNGrants(body); err == nil {
			t.Fatal("accepted invalid grants")
		}
		if _, err := p.DecodeTURNDemand(body); err == nil {
			t.Fatal("accepted invalid demand")
		}
	}
	if _, err := p.DecodeTURNGrants(bytes.Repeat([]byte{0}, p.MaxTURNBodyBytes+1)); err == nil {
		t.Fatal("accepted oversized grant message")
	}
}
