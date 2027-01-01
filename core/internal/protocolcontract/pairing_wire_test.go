package protocolcontract

import (
	"encoding/hex"
	"strings"
	"testing"
)

// Keep the independent reference spelling short enough to audit. The Go
// client and Rust service verify opposite ends of each case.
func pairingWireCases(t *testing.T) []any {
	t.Helper()
	const (
		id         = "01020304"
		slot       = "303432"
		fromSender = "fromSender"
		toSender   = "toSender"
		fromJoin   = "fromJoin"
		toJoin     = "toJoin"
	)
	lease := slot + strings.Repeat("ab", 32)
	attempt := strings.Repeat("cd", 16)
	route := lease + attempt
	point := strings.Repeat("11", 32)
	tag := strings.Repeat("22", 32)
	payload := strings.Repeat("33", 80)
	recovery := "00000007" + tag
	var cases []any
	add := func(name, direction, frame string, valid bool) {
		if _, err := hex.DecodeString(frame); err != nil {
			t.Fatal(name, err)
		}
		cases = append(cases, map[string]any{"name": name, "direction": direction, "hex": frame, "valid": valid})
	}
	add("single", fromSender, "0101"+id+"01", true)
	add("reusable", fromSender, "0101"+id+"02", true)
	add("activate", fromSender, "0102"+id+lease, true)
	add("renew", fromSender, "0103"+id+lease, true)
	add("resume", fromSender, "0104"+id+lease+"00000003", true)
	add("release", fromSender, "0105"+id+lease, true)
	add("answer", fromSender, "0110"+route+point, true)
	add("deliver", fromSender, "0111"+route+payload, true)
	add("supply", fromSender, "0112"+route+tag, true)
	add("refuse", fromSender, "0113"+route+"02", true)
	add("finish", fromSender, "0114"+route, true)
	add("reserved", toSender, "0141"+id+lease, true)
	add("live", toSender, "0142"+id+"002d", true)
	add("released", toSender, "0143"+id, true)
	add("lost", toSender, "0144"+id+"01", true)
	add("full", toSender, "0144"+id+"02", true)
	add("forbidden", toSender, "0144"+id+"03", true)
	add("generation", toSender, "0144"+id+"04", true)
	add("throttled", toSender, "0144"+id+"05", true)
	add("incoming", toSender, "0150"+route+point, true)
	add("proof", toSender, "0151"+route+tag, true)
	add("departed", toSender, "0152"+route, true)
	add("reconnecting", toSender, "0153"+route, true)
	add("request", toSender, "0154"+route+recovery, true)
	add("receipt", toSender, "0155"+route+tag, true)
	add("join", fromJoin, "0181"+slot+point, true)
	add("rejoin", fromJoin, "0182"+slot+attempt, true)
	add("prove", fromJoin, "0183"+tag, true)
	add("recover", fromJoin, "0184"+recovery, true)
	add("acknowledge", fromJoin, "0185"+tag, true)
	add("answered", toJoin, "01c1"+attempt+point, true)
	add("delivered", toJoin, "01c2"+payload, true)
	add("recoveryProof", toJoin, "01c3"+tag, true)
	add("unavailable", toJoin, "01c401", true)
	add("busy", toJoin, "01c402", true)
	add("rateLimited", toJoin, "01c403", true)

	zeroAttempt := strings.Repeat("00", 16)
	zeroToken := strings.Repeat("00", 32)
	add("noRequest", fromSender, "01010000000001", false)
	add("noEpoch", fromSender, "0104"+id+lease+"00000000", false)
	add("unknownMode", fromSender, "0101"+id+"03", false)
	add("noToken", fromSender, "0103"+id+slot+zeroToken, false)
	add("noAttempt", fromSender, "0114"+lease+zeroAttempt, false)
	add("emptyDelivery", fromSender, "0111"+route+strings.Repeat("33", 60), false)
	add("invalidSlot", toSender, "0141"+id+"303a32"+tag, false)
	add("emptyToken", toSender, "0141"+id+slot+zeroToken, false)
	add("emptyAttempt", toSender, "0152"+lease+zeroAttempt, false)
	add("emptyRequest", toSender, "014300000000", false)
	add("emptyTTL", toSender, "0142"+id+"0000", false)
	add("unknownRejection", toSender, "0144"+id+"06", false)
	add("badSlot", fromJoin, "0181303a32"+point, false)
	add("extraDigits", fromJoin, "0181"+slot+"313233343536"+point, false)
	add("missingAttempt", fromJoin, "0182"+slot+zeroAttempt, false)
	add("zeroCounter", fromJoin, "018400000000"+tag, false)
	add("badVersion", toJoin, "02c3"+tag, false)
	add("emptyID", toJoin, "01c1"+zeroAttempt+point, false)
	add("shortDelivery", toJoin, "01c2"+strings.Repeat("33", 60), false)
	add("unknownRefusal", toJoin, "01c404", false)
	add("trailingBytes", toJoin, "01c3"+tag+"00", false)
	return cases
}
