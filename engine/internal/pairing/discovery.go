package pairing

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

const (
	discoveryTimeout  = 5 * time.Second
	maxDiscoveryBytes = 64 << 10
)

// Source freezes the user's frontend and selected local profiles at publication.
// Neither the winning relay nor a community advertisement grants authority.
type Source struct {
	Frontend string
	Relays   relayprofile.Intent
}

func (source Source) bind(route networkendpoint.PickupRoute, endpoint networkendpoint.Pairing) Service {
	if !route.Pinned() {
		for _, profile := range source.Relays.Candidates() {
			if profile.AccessKey == "" {
				continue
			}
			if device, err := Native(profile); err == nil && device.endpoint == endpoint {
				return device
			}
		}
	}
	return Service{endpoint: endpoint}
}

type Directory struct {
	network   networkendpoint.PickupNetwork
	transport http.RoundTripper
}

func NewDirectory(config *networkconfig.Config) Directory {
	if config == nil {
		return Directory{}
	}
	return Directory{network: networkendpoint.PickupNetwork{
		Primary: config.LinkHost, Backup: config.BackupEntry, Service: config.PairingURL,
	}}
}

func (d Directory) Route(frontend string) (networkendpoint.PickupRoute, error) {
	route, err := d.network.Route(frontend)
	if err != nil {
		return networkendpoint.PickupRoute{}, ErrService
	}
	return route, nil
}

func (d Directory) Lookup(ctx context.Context, frontend string) (networkendpoint.Pairing, error) {
	route, err := d.Route(frontend)
	if err != nil {
		return networkendpoint.Pairing{}, err
	}
	return d.Resolve(ctx, route)
}

func (d Directory) Resolve(ctx context.Context, route networkendpoint.PickupRoute) (networkendpoint.Pairing, error) {
	if ctx == nil {
		return networkendpoint.Pairing{}, ErrService
	}
	if err := ctx.Err(); err != nil {
		return networkendpoint.Pairing{}, err
	}
	var document []byte
	if route.DiscoveryURL != "" {
		var err error
		document, err = d.fetch(ctx, route.DiscoveryURL)
		if err != nil {
			return networkendpoint.Pairing{}, err
		}
	}
	endpoint, err := route.Resolve(document)
	if err != nil {
		return networkendpoint.Pairing{}, ErrService
	}
	return endpoint, nil
}

func (d Directory) fetch(parent context.Context, address string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, discoveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, ErrService
	}
	req.Header.Set("Cache-Control", "no-cache")
	client := http.Client{Transport: d.transport, CheckRedirect: refuseRedirect}
	response, err := client.Do(req)
	if err != nil {
		return nil, discoveryFailure(parent)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return nil, ErrBusy
	case http.StatusNotFound, http.StatusGone:
		return nil, ErrService
	default:
		return nil, ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxDiscoveryBytes+1))
	if err != nil {
		return nil, discoveryFailure(parent)
	}
	if len(data) > maxDiscoveryBytes {
		return nil, ErrService
	}
	return data, nil
}

func discoveryFailure(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrUnavailable
}
