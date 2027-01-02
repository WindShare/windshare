package cli

import (
	"errors"
	"io"
	"net/url"
	"time"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/engine"
)

var (
	errShareCapabilityEncoding = errors.New("share capability encoding failed")
	errShareCapabilityOutput   = errors.New("share capability output failed")
)

const (
	browserTraceQueryParameter = "trace"
	browserTraceQueryEnabled   = "1"
)

// Browser presentation options do not grant capabilities or alter protocol identity.
type shareLinkPresentation struct {
	frontURL     string
	splitKey     bool
	browserTrace bool
}

func buildShareCapabilityPayload(capability link.Link, presentation shareLinkPresentation) ([]byte, error) {
	var address, key string
	var err error
	if presentation.splitKey {
		address, key, err = capability.SplitURL(presentation.frontURL)
	} else {
		address, err = capability.URL(presentation.frontURL)
	}
	if err != nil {
		return nil, err
	}
	if presentation.browserTrace {
		page, err := url.Parse(address)
		if err != nil {
			return nil, err
		}
		query := page.Query()
		query.Set(browserTraceQueryParameter, browserTraceQueryEnabled)
		page.RawQuery = query.Encode()
		address = page.String()
	}
	if presentation.splitKey {
		return []byte("Bare link: " + address + "\nKey: " + key + "\n"), nil
	}
	return []byte("Link: " + address + "\n"), nil
}

func publishPickup(stdout io.Writer, page string, code pairing.Code, status engine.PairingStatus) error {
	mode := "reusable while sharing (keep this device online and awake)"
	if status.Mode == engine.SinglePickup {
		mode = "one-time, expires at " + status.ExpiresAt.Local().Format(time.TimeOnly)
	}
	payload := []byte("Pickup page: " + page + "\nPickup code: " + code.Display() + "\nPickup mode: " + mode + "\n")
	defer clear(payload)
	return publishShareCapability(stdout, payload)
}

func publishShareCapability(writer io.Writer, payload []byte) error {
	if writer == nil || len(payload) == 0 {
		return io.ErrShortWrite
	}
	written, err := writer.Write(payload)
	if err != nil {
		return err
	}
	if written != len(payload) {
		return io.ErrShortWrite
	}
	return nil
}
