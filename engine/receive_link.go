package engine

import (
	"errors"
	"fmt"

	"github.com/windshare/windshare/core/link"
)

// ReceiveLinkInput keeps the separate key explicit so it cannot silently
// override a different key embedded in the URL.
type ReceiveLinkInput struct {
	URL         string
	SeparateKey string
}

var (
	ErrInvalidReceiveLink = errors.New("invalid receive link")
	ErrReceiveKeyRequired = errors.New("receive link requires a key")
	ErrInvalidReceiveKey  = errors.New("invalid receive key")
	ErrReceiveKeyMismatch = errors.New("receive key does not match link")
	ErrReceiveKeyConflict = errors.New("receive link keys conflict")
)

// ResolveReceiveLink performs no I/O: clients can ask for a missing key before
// creating a task or acquiring output authority. Failures are classified by
// which user input requires correction while keeping protocol causes available
// through errors.Is for diagnostics.
//
// link.ErrUnknownSuite is intentionally classified as an invalid link or key
// rather than an unsupported version: capability fragments carry an unframed
// single-byte suite tag without a magic header or checksum, so mistyped
// base64url inputs (ordinary words, share IDs, or leading-character typos)
// decode to unrecognized leading bytes and would misreport a version mismatch.
func ResolveReceiveLink(input ReceiveLinkInput) (link.Link, error) {
	capability, urlErr := link.Parse(input.URL)
	if input.SeparateKey == "" {
		if urlErr == nil {
			return capability, nil
		}
		if errors.Is(urlErr, link.ErrMissingFragment) {
			return link.Link{}, fmt.Errorf("%w: %w", ErrReceiveKeyRequired, urlErr)
		}
		return link.Link{}, fmt.Errorf("%w: %w", ErrInvalidReceiveLink, urlErr)
	}

	// Validate the URL before merging SeparateKey so a broken URL or corrupt
	// embedded fragment is never misattributed to the separately supplied key.
	if urlErr != nil && !errors.Is(urlErr, link.ErrMissingFragment) {
		return link.Link{}, fmt.Errorf("%w: %w", ErrInvalidReceiveLink, urlErr)
	}

	capability, err := link.Merge(input.URL, input.SeparateKey)
	if err == nil {
		return capability, nil
	}
	switch {
	case errors.Is(err, link.ErrKeyConflict):
		return link.Link{}, fmt.Errorf("%w: %w", ErrReceiveKeyConflict, err)
	case errors.Is(err, link.ErrKeyMismatch):
		return link.Link{}, fmt.Errorf("%w: %w", ErrReceiveKeyMismatch, err)
	default:
		return link.Link{}, fmt.Errorf("%w: %w", ErrInvalidReceiveKey, err)
	}
}
