package urlhost

import (
	"net/netip"
	"strconv"
	"strings"
)

const ipv4Parts = 4

// WHATWG permits a single trailing dot and at most four parts. Cutting one
// part at a time bounds work on inputs with arbitrarily many separators.
func parseIPv4(hostname string) (netip.Addr, error) {
	var address [ipv4Parts]byte
	remaining := strings.TrimSuffix(hostname, ".")
	for index := range address {
		part, rest, more := strings.Cut(remaining, ".")
		number, ok := parseIPv4Number(part)
		if !ok || more && number > 0xff {
			return netip.Addr{}, ErrInvalidHost
		}
		if more {
			address[index] = byte(number)
			remaining = rest
			continue
		}
		// The final number fills every remaining byte, e.g. 127.1 is 127.0.0.1.
		for i := len(address) - 1; i >= index; i-- {
			address[i] = byte(number)
			number >>= 8
		}
		if number != 0 {
			return netip.Addr{}, ErrInvalidHost
		}
		return netip.AddrFrom4(address), nil
	}
	return netip.Addr{}, ErrInvalidHost
}

func parseIPv4Number(part string) (uint64, bool) {
	if part == "" {
		return 0, false
	}
	radix := 10
	switch {
	case len(part) >= len(hexNumberPrefix) && strings.EqualFold(part[:len(hexNumberPrefix)], hexNumberPrefix):
		part, radix = part[len(hexNumberPrefix):], 16
	case len(part) >= 2 && part[0] == '0':
		part, radix = part[1:], 8
	}
	if part == "" {
		return 0, true
	}
	// An explicit base rejects signs and digit separators. Values beyond 64 bits
	// exceed every IPv4 limit, so overflow is a failure as well.
	number, err := strconv.ParseUint(part, radix, 64)
	return number, err == nil
}
