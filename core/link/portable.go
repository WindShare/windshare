package link

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"slices"
	"strings"

	"github.com/windshare/windshare/core/networkendpoint"
)

// A single budget bounds incoming plaintext before any URL parsing. A long signed
// admission query can use the space that other relay bases leave unused.
const MaximumPortableBytes = 16 << 10

// v1 | raw suite key | raw share ID | relay count | alias count | relays | aliases.
// Counts are bytes. Each string is prefixed by its big-endian uint16 byte length.
// Keeping the key binary lets the caller erase the plaintext after sealing it.
const (
	portableVersion     = 1
	portableIDOffset    = 1 + keyBytes
	portableCountOffset = portableIDOffset + SenderAuthenticatedShareIDBytes
	portableHeaderBytes = portableCountOffset + 2
	hintLengthBytes     = 2
)

// EncodePortable returns secret plaintext for delivery inside an authenticated,
// encrypted channel. Resolve URL shorthand with Parse or Merge at its origin first.
func (l Link) EncodePortable() ([]byte, error) {
	id, err := l.validatePortable()
	if err != nil {
		return nil, err
	}
	hints := slices.Concat(l.Relays, l.NodeAliases)
	size := portableHeaderBytes
	for i, hint := range hints {
		// Match URL publication on browsers that disagree on literal | and ^.
		// Neither byte can occur in a validated authority, query or alias.
		hints[i] = browserPathEscapes.Replace(hint)
		size += hintLengthBytes + len(hints[i])
	}
	if size > MaximumPortableBytes {
		return nil, ErrMalformedLink
	}
	out := make([]byte, 1, size)
	out[0] = portableVersion
	out = l.appendKey(out)
	out = append(out, id...)
	out = append(out, byte(len(l.Relays)), byte(len(l.NodeAliases)))
	for _, hint := range hints {
		out = binary.BigEndian.AppendUint16(out, uint16(len(hint)))
		out = append(out, hint...)
	}
	return out, nil
}

// DecodePortable takes no page context. The returned capability survives
// clearing the delivery buffer, including when a JOIN has to be retried.
func DecodePortable(data []byte) (Link, error) {
	if len(data) < portableHeaderBytes || len(data) > MaximumPortableBytes || data[0] != portableVersion {
		return Link{}, ErrMalformedLink
	}
	if data[1] != SuiteSenderAuthenticated {
		return Link{}, ErrUnknownSuite
	}
	relays, aliases, err := decodePortableRoutes(data[portableCountOffset:])
	if err != nil {
		return Link{}, err
	}
	key := data[1:portableIDOffset]
	l := Link{
		Suite: key[0], ReadSecret: key[1 : 1+ReadSecretBytes], PKHash: key[1+ReadSecretBytes:],
		ShareID: base64.RawURLEncoding.EncodeToString(data[portableIDOffset:portableCountOffset]),
		Relays:  relays, NodeAliases: aliases,
	}
	if _, err := l.validatePortable(); err != nil {
		return Link{}, err
	}
	l.ReadSecret, l.PKHash = bytes.Clone(l.ReadSecret), bytes.Clone(l.PKHash)
	return l, nil
}

func decodePortableRoutes(data []byte) ([]string, []string, error) {
	relayCount, aliasCount := int(data[0]), int(data[1])
	if relayCount+aliasCount > MaximumRelayHints {
		return nil, nil, ErrMalformedLink
	}
	data = data[2:]
	hints := make([]string, relayCount+aliasCount)
	for i := range hints {
		if len(data) < hintLengthBytes {
			return nil, nil, ErrMalformedLink
		}
		n := int(binary.BigEndian.Uint16(data))
		data = data[hintLengthBytes:]
		if n > len(data) {
			return nil, nil, ErrMalformedLink
		}
		hints[i] = string(data[:n])
		data = data[n:]
		if strings.ContainsAny(hints[i], "|^") {
			return nil, nil, ErrMalformedLink
		}
	}
	if len(data) != 0 {
		return nil, nil, ErrMalformedLink
	}
	return hints[:relayCount:relayCount], hints[relayCount:], nil
}

func (l Link) validatePortable() ([]byte, error) {
	id, err := l.validatedShareID()
	if err != nil {
		return nil, err
	}
	if len(l.Relays)+len(l.NodeAliases) == 0 {
		return nil, ErrMalformedLink
	}
	if err := validateHints(l.Relays, l.NodeAliases); err != nil {
		return nil, err
	}
	remaining := MaximumPortableBytes - portableHeaderBytes
	for _, raw := range l.Relays {
		remaining -= hintLengthBytes + len(raw)
		if remaining < 0 {
			return nil, ErrMalformedLink
		}
		relay, err := networkendpoint.NormalizeRelay(raw)
		if err != nil || networkendpoint.HasShareRoute(relay.DialURL) {
			// The raw address and even a parser's error may include credentials.
			return nil, ErrMalformedLink
		}
	}
	return id, nil
}
