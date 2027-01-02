// Package pairing connects explicit pickup offers and receivers to an online
// routing service. The share authorizes delivery and the receiver owns adoption.
package pairing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/internal/httpretry"
)

const nativeMount = "/v2/pairing"

var (
	ErrLoginRequired = errors.New("pairing: sign in to enable repeated pickups")
	errGeneration    = errors.New("pairing: signing generation changed")
	ErrService       = errors.New("pairing: invalid service binding")
	ErrUnavailable   = errors.New("pairing: service unavailable")
	ErrDenied        = errors.New("pairing: access denied")
	ErrBusy          = errors.New("pairing: service busy")
	ErrLost          = errors.New("pairing: lease lost")
)

// The admission key participates in connection identity and cannot be
// supplied independently of the deployment that owns it.
type Service struct {
	endpoint networkendpoint.Pairing
	bearer   string
}

func (Service) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, "[pairing service]") }
func (s Service) BaseURL() string          { return s.endpoint.BaseURL }

func Anonymous(address string) (Service, error) {
	endpoint, err := networkendpoint.NormalizePairing(address)
	if err != nil {
		return Service{}, ErrService
	}
	return Service{endpoint: endpoint}, nil
}

// Native derives the sibling endpoint exclusively from the authorized
// profile. Discovery cannot redirect a device credential. A routing query
// or a mount changed by pairing canonicalization has no exact binding.
func Native(profile relayprofile.Candidate) (Service, error) {
	if profile.Validate() != nil ||
		networkendpoint.ExplicitRelayBase(profile.PublicURL) != profile.PublicURL {
		return Service{}, ErrService
	}
	relay, err := networkendpoint.NormalizeRelay(profile.PublicURL)
	if err != nil {
		return Service{}, ErrService
	}
	base, err := networkendpoint.RelayHTTPBase(relay.DialURL)
	if err != nil || base.RawQuery != "" {
		return Service{}, ErrService
	}
	address := base.String() + nativeMount
	service, err := Anonymous(address)
	if err != nil || service.BaseURL() != address {
		return Service{}, ErrService
	}
	service.bearer = profile.AccessKey
	return service, nil
}

type socket interface {
	Read(context.Context) (websocket.MessageType, []byte, error)
	Write(context.Context, websocket.MessageType, []byte) error
	CloseNow() error
}

const dialTimeout = 8 * time.Second

// A shared dial must expose neither the HTTP request nor the response body.
// Registration only needs ErrBusy, while a lease owner can use the cooldown.
type busyUpgrade struct {
	status     int
	retryAfter time.Duration
}

func (*busyUpgrade) Error() string { return ErrBusy.Error() }
func (*busyUpgrade) Unwrap() error { return ErrBusy }

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func dial(ctx context.Context, service Service) (socket, error) {
	var header http.Header
	if service.bearer != "" {
		header = http.Header{"Authorization": {"Bearer " + service.bearer}}
	}
	return upgrade(ctx, service.endpoint.SenderURL, header, wire.MaxSenderEvent)
}

// The receiver has neither a Service nor a reference to the sender pool.
// Even a rejoin on our own deployment is a fresh anonymous connection.
func dialJoin(ctx context.Context, endpoint networkendpoint.Pairing) (socket, error) {
	conn, err := upgrade(ctx, endpoint.JoinURL, nil, wire.MaxJoinEvent)
	if errors.Is(err, errGeneration) {
		// Only registration can ask for a different signing generation.
		return nil, ErrUnavailable
	}
	return conn, err
}

func upgrade(ctx context.Context, address string, header http.Header, limit int64) (socket, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	opts := websocket.DialOptions{
		HTTPClient: &http.Client{CheckRedirect: refuseRedirect},
		HTTPHeader: header,
	}
	ws, response, err := websocket.Dial(ctx, address, &opts)
	if err != nil {
		if response != nil {
			switch response.StatusCode {
			case http.StatusConflict:
				if response.Header.Get("X-Windshare-Error") == "generation_mismatch" {
					return nil, errGeneration
				}
			case http.StatusForbidden, http.StatusUnauthorized:
				return nil, ErrDenied
			case http.StatusTooManyRequests, http.StatusServiceUnavailable:
				return nil, &busyUpgrade{status: response.StatusCode, retryAfter: httpretry.UpgradeDelay(response, time.Now())}
			}
		}
		// Transport errors can quote headers, addresses or close reasons.
		return nil, ErrUnavailable
	}
	ws.SetReadLimit(limit)
	return ws, nil
}
