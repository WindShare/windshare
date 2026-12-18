// Package filereview separates the desktop's bounded presentation from the
// operation's complete set of recoverable files.
package filereview

import (
	"hash/maphash"
	"slices"

	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/recovery"
)

const SummaryLimit = 8

type Item struct {
	ConcurrentDestination receivecontract.ReviewTarget `json:"concurrent_destination,omitzero"`
	ReviewTarget          receivecontract.ReviewTarget `json:"review_target,omitzero"`
	RestartID             string                       `json:"restart_id,omitempty"`
	Path                  string                       `json:"path"`
	Kind                  string                       `json:"kind"`
}

// Only inventories that overflow the summary need a paging identity.
type Pages struct {
	Revision uint64 `json:"revision"`
	Total    int    `json:"total"`
}

type PageRequest struct {
	Revision uint64 `json:"revision"`
	Offset   int    `json:"offset"`
}

// The history row and its live owner share one immutable inventory.
type Inventory struct {
	items      recovery.BlockedItems
	pages      Pages
	reviewOnly bool
}

var revisionSeed = maphash.MakeSeed()

func New(root string, op receivecontract.OperationID, items recovery.BlockedItems) Inventory {
	inv := Inventory{items: slices.Clone(items)}
	if len(items) > SummaryLimit {
		// Background scans of unrelated tasks must not reset the user's page.
		// This fingerprint only detects stale pages, never authorizes a restart.
		var h maphash.Hash
		h.SetSeed(revisionSeed)
		h.WriteString(root)
		maphash.WriteComparable(&h, op)
		for _, item := range items {
			maphash.WriteComparable(&h, item)
		}
		inv.pages = Pages{Revision: h.Sum64(), Total: len(items)}
	}
	return inv
}

// ReviewOnly keeps locations available while the operation cannot confirm
// checkpoint revisions. Never mutate the history row's shared inventory or
// let a cached page with active restart buttons represent this view.
func (inv Inventory) ReviewOnly() Inventory {
	if !inv.reviewOnly && inv.pages.Total > 0 {
		inv.pages.Revision = ^inv.pages.Revision
	}
	inv.reviewOnly = true
	return inv
}

func (inv Inventory) Includes(path string) bool {
	return slices.ContainsFunc(inv.items, func(item recovery.BlockedItem) bool {
		return item.PathKnown && item.ArtifactPath == path
	})
}

func (inv Inventory) CanRestart(id string) bool {
	return !inv.reviewOnly && inv.items.CanRestart(id)
}

func (inv Inventory) Summary() ([]Item, Pages) {
	return inv.page(0), inv.pages
}

func (inv Inventory) Page(req PageRequest) []Item {
	if req.Revision != inv.pages.Revision || req.Offset < SummaryLimit ||
		req.Offset >= inv.pages.Total || req.Offset%SummaryLimit != 0 {
		return nil
	}
	return inv.page(req.Offset)
}

func (inv Inventory) page(offset int) []Item {
	count := min(SummaryLimit, len(inv.items)-offset)
	if count == 0 {
		return nil
	}
	items := make([]Item, count)
	for i, blocked := range inv.items[offset : offset+count] {
		if inv.reviewOnly {
			blocked.RestartID = ""
		}
		items[i] = Item{
			Path:                  blocked.ArtifactPath,
			ReviewTarget:          blocked.ReviewTarget,
			ConcurrentDestination: blocked.ConcurrentDestination,
			RestartID:             blocked.RestartID,
			Kind:                  blocked.Reason.String(),
		}
	}
	return items
}
