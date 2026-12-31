package relayv2

import (
	"context"
	"crypto/rand"
	"net/http"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

// ProbeWebSocket exercises the normal upgrade route with a fresh routing hint.
// The configured path and query may carry routing credentials. Send them only
// to the original endpoint. No account headers, REGISTER or JOIN are added.
func ProbeWebSocket(ctx context.Context, address string, transport http.RoundTripper, observe func(DialStage)) error {
	var hint v2.ShareID
	rand.Read(hint[:])
	endpoint, err := v2.RelayEndpointForShare(address, hint)
	if err != nil {
		return err
	}
	options := DialOptions{HTTPClient: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	socket, err := options.upgrade(traceDial(ctx, observe), endpoint.DialURL, address)
	if err != nil {
		return err
	}
	_ = socket.CloseNow()
	return nil
}
