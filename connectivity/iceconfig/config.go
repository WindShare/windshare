// Package iceconfig describes immutable ICE discovery inputs for a gathering generation.
package iceconfig

import (
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/windshare/windshare/core/networkendpoint"
)

const (
	MaximumURLs     = 8
	MaximumURLBytes = 512
	defaultSTUNPort = "3478"
)

var ErrConfiguration = errors.New("invalid ICE connection configuration")

// STUNServer is a UDP discovery endpoint with its default port already applied.
type STUNServer struct {
	Host string
	Port uint16
}

// Connection is a snapshot consumed by one gathering generation.
type Connection struct {
	discovery []STUNServer
}

func NewDirect(discovery []string) (Connection, error) {
	if len(discovery) > MaximumURLs {
		return Connection{}, ErrConfiguration
	}
	servers := make([]STUNServer, len(discovery))
	for i, raw := range discovery {
		server, err := parseSTUNServer(raw)
		if err != nil {
			return Connection{}, ErrConfiguration
		}
		servers[i] = server
	}
	return Connection{discovery: servers}, nil
}

func parseSTUNServer(raw string) (STUNServer, error) {
	if len(raw) > MaximumURLBytes || !strings.HasPrefix(raw, "stun:") {
		return STUNServer{}, ErrConfiguration
	}
	authority := strings.TrimPrefix(raw, "stun:")
	if authority == "" {
		return STUNServer{}, ErrConfiguration
	}
	candidate := raw
	if strings.HasPrefix(authority, "[") {
		if strings.HasSuffix(authority, "]") {
			candidate = raw + ":" + defaultSTUNPort
		}
	} else if !strings.ContainsRune(authority, ':') {
		candidate = raw + ":" + defaultSTUNPort
	}
	normalized, err := networkendpoint.NormalizeSTUN(candidate)
	if err != nil {
		return STUNServer{}, ErrConfiguration
	}
	host, portText, err := net.SplitHostPort(strings.TrimPrefix(normalized, "stun:"))
	if err != nil {
		return STUNServer{}, ErrConfiguration
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return STUNServer{}, ErrConfiguration
	}
	return STUNServer{Host: host, Port: uint16(port)}, nil
}

func (c Connection) DiscoveryServers() []STUNServer { return slices.Clone(c.discovery) }
