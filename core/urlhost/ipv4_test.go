package urlhost_test

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/urlhost"
)

// Expected dotted-quad addresses and rejections for numeric-ending hosts follow
// the WHATWG URL parser (checked with Node's new URL).
func TestParseIPv4(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
	}{
		{"0x", "0.0.0.0"},
		{"0X7F", "0.0.0.127"},
		{"1.0x", "1.0.0.0"},
		{"0", "0.0.0.0"},
		{"00", "0.0.0.0"},
		{"08", ""},
		{"09.1", ""},
		{"4294967295", "255.255.255.255"},
		{"4294967296", ""},
		{"1.2.3.256", ""},
		{"1.2.65535", "1.2.255.255"},
		{"1.2.65536", ""},
		{"1..2", ""},
		{"1.2.3.4.5", ""},
		{strings.Repeat("9", 1000), ""},
		{"+1", ""},
		{"1_0", ""},
		{"1.2.3.4..", ""},
		{"", ""},
		{".", ""},

		{"127.1", "127.0.0.1"},
		{"1.16777215", "1.255.255.255"},
		{"1.16777216", ""},
		{"010.0.0.1", "8.0.0.1"},
		{"192.0.2.1.", "192.0.2.1"},
		{"255.255.255.255", "255.255.255.255"},
		{"256.0.0.1", ""},
		{"-1", ""},
		{"0x+1", ""},
		{"0x1_0", ""},
		{"0xffffffff", "255.255.255.255"},
		{"0x100000000", ""},
		{"example.com", ""},
	} {
		name := test.input
		if len(name) > 32 {
			name = name[:8] + "...(long)"
		}
		t.Run(name, func(t *testing.T) {
			got, err := urlhost.ParseIPv4(test.input)
			if test.want == "" {
				if !errors.Is(err, urlhost.ErrInvalidHost) || got != (netip.Addr{}) {
					t.Fatalf("ParseIPv4(%q) = (%v, %v), want (invalid address, ErrInvalidHost)", test.input, got, err)
				}
				return
			}
			if err != nil || got != netip.MustParseAddr(test.want) {
				t.Fatalf("ParseIPv4(%q) = (%v, %v), want %s", test.input, got, err, test.want)
			}
		})
	}
}
