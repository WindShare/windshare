package relayv2

import (
	"context"
	"crypto/rand"
	"net/http"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

// ProbeWebSocket exercises the normal upgrade route with a fresh routing hint.
// It neither registers a share nor sends a JOIN, credentials or application data.
// Do not forward a configured URL's admission query through a redirect.
func ProbeWebSocket(ctx context.Context, address string, observe func(DialStage)) error {
	var hint v2.ShareID
	rand.Read(hint[:])
	endpoint, err := v2.RelayEndpointForShare(address, hint)
	if err != nil {
		return err
	}
	options := DialOptions{HTTPClient: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	socket, err := options.upgrade(traceDial(ctx, observe), endpoint.DialURL, address)
	if err != nil {
		return err
	}
	_ = socket.CloseNow()
	return nil
}
