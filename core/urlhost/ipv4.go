package urlhost

import (
	"net/netip"
	"strconv"
	"strings"
)

const ipv4Parts = 4

// ParseIPv4 applies the WHATWG URL IPv4 parser to a host that EndsInNumber.
// Browsers and Rust's url crate rewrite every accepted spelling (127.1,
// 0x7f.0.0.1, 2130706433, 192.0.2.1.) to its dotted-quad form and refuse the
// rest of these hosts, such as relay.123 or 192.0.2.256.
//
// Callers must first check EndsInNumber(hostname) and call ParseIPv4 only if it
// returns true; other hosts are domain names. If the hostname is not a valid
// IPv4 spelling, including when EndsInNumber is false, ParseIPv4 returns
// ErrInvalidHost and the zero netip.Addr.
func ParseIPv4(hostname string) (netip.Addr, error) {
	parts := strings.Split(hostname, ".")
	if len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > ipv4Parts {
		return netip.Addr{}, ErrInvalidHost
	}
	numbers := make([]uint64, len(parts))
	for index, part := range parts {
		number, ok := parseIPv4Number(part)
		if !ok || index < len(parts)-1 && number > 0xff {
			return netip.Addr{}, ErrInvalidHost
		}
		numbers[index] = number
	}
	// The final number fills every byte the preceding parts left unspecified.
	last := numbers[len(numbers)-1]
	if last >= 1<<(8*(ipv4Parts+1-len(numbers))) {
		return netip.Addr{}, ErrInvalidHost
	}
	address := uint32(last)
	for index, number := range numbers[:len(numbers)-1] {
		address |= uint32(number) << (8 * (ipv4Parts - 1 - index))
	}
	return netip.AddrFrom4([4]byte{byte(address >> 24), byte(address >> 16), byte(address >> 8), byte(address)}), nil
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
