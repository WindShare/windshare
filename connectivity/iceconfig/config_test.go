package iceconfig

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestImmutableDiscoveryConfiguration(t *testing.T) {
	discovery := []string{"stun:stun.example", "stun:[2001:db8::1]:65535"}
	connection, err := NewDirect(discovery)
	if err != nil {
		t.Fatal(err)
	}
	wantServers := []STUNServer{{Host: "stun.example", Port: 3478}, {Host: "2001:db8::1", Port: 65535}}

	discovery[0] = "changed by caller"
	connection.DiscoveryServers()[0] = STUNServer{}
	if got := connection.DiscoveryServers(); !slices.Equal(got, wantServers) {
		t.Fatalf("discovery servers = %v, want %v", got, wantServers)
	}
}

func TestInvalidDiscoveryEndpoint(t *testing.T) {
	for _, raw := range []string{
		"turn:relay.example",
		"stun:stun.example:0",
		"stun:stun.example:-1",
		"stun:stun.example:69014",
		"stun:" + strings.Repeat("a", MaximumURLBytes),
	} {
		if _, err := NewDirect([]string{raw}); !errors.Is(err, ErrConfiguration) {
			t.Errorf("NewDirect(%q) error = %v, want ErrConfiguration", raw, err)
		}
	}
}

func TestDirectDiscoveryNormalizesCanonicalSTUNEndpoints(t *testing.T) {
	cases := []struct {
		raw  string
		want STUNServer
	}{
		{raw: "stun:stun.example", want: STUNServer{Host: "stun.example", Port: 3478}},
		{raw: "stun:STUN.Example:03478", want: STUNServer{Host: "stun.example", Port: 3478}},
		{raw: "stun:192.0.2.1", want: STUNServer{Host: "192.0.2.1", Port: 3478}},
		{raw: "stun:127.0.0.1:54321", want: STUNServer{Host: "127.0.0.1", Port: 54321}},
		{raw: "stun:localhost", want: STUNServer{Host: "localhost", Port: 3478}},
		{raw: "stun:[2001:db8::1]", want: STUNServer{Host: "2001:db8::1", Port: 3478}},
		{raw: "stun:[2001:db8:0:0::1]:3478", want: STUNServer{Host: "2001:db8::1", Port: 3478}},
		{raw: "stun:[::1]:54321", want: STUNServer{Host: "::1", Port: 54321}},
		{raw: "stun:[::ffff:192.0.2.1]", want: STUNServer{Host: "192.0.2.1", Port: 3478}},
		{raw: "stun:[::ffff:192.0.2.1]:3478", want: STUNServer{Host: "192.0.2.1", Port: 3478}},
	}
	for _, tc := range cases {
		connection, err := NewDirect([]string{tc.raw})
		if err != nil {
			t.Errorf("NewDirect(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		got := connection.DiscoveryServers()
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("NewDirect(%q) = %+v, want [%+v]", tc.raw, got, tc.want)
		}
	}
}

func TestDirectDiscoveryRejectsMalformedSTUNEndpoints(t *testing.T) {
	for _, raw := range []string{
		"",
		"stun:",
		"stun::3478",
		"stuns:stun.example:5349",
		"STUN:stun.example:3478",
		"stun://stun.example:3478",
		"stun:stun.example/path",
		"stun:stun.example:3478/path",
		"stun:user@stun.example:3478",
		"stun:@stun.example:3478",
		"stun:stun.example:3478#secret",
		"stun:stun.example?",
		"stun:stun.example:3478?transport=udp",
		"stun:stun.example:3478?transport=tcp",
		"stun:stun.example:+3478",
		"stun:stun.example:",
		"stun:[2001:db8::1]:",
		"stun:stun.example:abc",
		"stun:[not-an-ip]:3478",
		"stun:[192.0.2.1]:3478",
		"stun:[2001:db8::1%25eth0]:3478",
		"stun:2001:db8::1",
		"stun:127.1:3478",
		"stun:2130706433:3478",
		"stun:relay.123:3478",
		"stun:host_name:3478",
		"stun:-host:3478",
		"stun: stun.example:3478",
		"stun:stun.example\\other:3478",
	} {
		connection, err := NewDirect([]string{raw})
		if !errors.Is(err, ErrConfiguration) {
			t.Errorf("NewDirect(%q) = %+v, err = %v, want ErrConfiguration", raw, connection.DiscoveryServers(), err)
		}
	}
}

func TestTURNConfigurationOwnsCredentialsAndRejectsDiscoveryURLs(t *testing.T) {
	const endpoint = "turns:[2001:db8::1]:443?transport=tcp"
	urls := []string{endpoint}
	config, err := NewTURNRelay(urls, "user", "password")
	if err != nil {
		t.Fatal(err)
	}
	urls[0] = "changed"
	first, user, password := config.Credentials()
	if first[0] != endpoint || user != "user" || password != "password" {
		t.Fatal("TURN credentials were not preserved")
	}
	first[0] = "changed"
	again, _, _ := config.Credentials()
	if again[0] != endpoint {
		t.Fatal("mutable TURN configuration")
	}
	if _, err := NewTURNRelay([]string{"stun:localhost"}, "user", "password"); err == nil {
		t.Fatal("accepted STUN")
	}
	if _, err := NewTURNRelay(again, "", "password"); err == nil {
		t.Fatal("accepted missing credentials")
	}
}
