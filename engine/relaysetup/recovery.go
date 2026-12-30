package relaysetup

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/internal/relaymount"
)

// Two dialers persisted the same literal base for different mounts. The
// receipt still identifies its issuing console and grant, but its spelling
// alone cannot authorize installation at either mount.
func (authority claimAuthority) unverifiedMount() bool {
	return relaymount.Inspect(authority.RelayURL).Ambiguous()
}

// An unresolved receipt has its own recovery row. Only an exact reference
// to that row may discard it or retry its revocation.
func receiptKey(address string) string {
	if relaymount.Inspect(address).Ambiguous() {
		return address
	}
	endpoint, _ := networkendpoint.NormalizeRelay(address) // validated at load
	return endpoint.DialURL
}

// Recovery is a private, on-demand view. Neither credentials nor the authority
// to contact a console should enter preferences or recurring task snapshots.
type Recovery struct {
	Relays         []RelayRecovery `json:"relays"`
	DamagedRecords []string        `json:"damaged_records,omitempty"`
}

type RelayRecovery struct {
	RelayURL          string             `json:"relay_url"`
	Installation      *InstallationOffer `json:"installation,omitempty"`
	RevocationPending bool               `json:"revocation_pending"`
}

func (service *Service) Recovery() (Recovery, error) {
	if service.dependencies.Store == nil {
		return Recovery{}, errors.New("relay configuration storage is unavailable")
	}
	saved, err := service.dependencies.Store.Load()
	if err != nil {
		return Recovery{}, err
	}
	view := Recovery{Relays: make([]RelayRecovery, 0, len(saved.installations)), DamagedRecords: saved.invalidRecords}
	// Use the same mount identity as setup and the exact spelling of an
	// existing preference. Desktop callers never have to normalize addresses.
	rows := make(map[string]int)
	row := func(receipt claimAuthority) *RelayRecovery {
		key := receiptKey(receipt.RelayURL)
		if index, ok := rows[key]; ok {
			return &view.Relays[index]
		}
		address := receipt.RelayURL
		if !receipt.unverifiedMount() {
			address = saved.SavedAddress(address)
		}
		index := len(view.Relays)
		rows[key] = index
		view.Relays = append(view.Relays, RelayRecovery{RelayURL: address})
		return &view.Relays[index]
	}
	for _, pending := range saved.installations {
		offer := pending.options(saved.relayRevision(pending.RelayURL))
		row(pending.claimAuthority).Installation = &offer
	}
	for _, work := range saved.revocations {
		// An active attempt needs no user intervention. The host refreshes
		// recovery after it settles, including if setup has moved elsewhere.
		if _, active := service.revoking.Load(work); !active {
			row(work.claimAuthority).RevocationPending = true
		}
	}
	slices.SortFunc(view.Relays, func(a, b RelayRecovery) int { return strings.Compare(a.RelayURL, b.RelayURL) })
	return view, nil
}

// A UI retry applies to known receipts for this relay. Damaged records cannot
// be attributed to it and are reported separately by Recovery.
func (service *Service) RetryRevocations(ctx context.Context, address string) error {
	saved, err := service.records(address)
	if err != nil {
		return err
	}
	return service.retryRevocations(ctx, saved, Request{URL: address})
}
