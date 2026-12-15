package share

import (
	"maps"
	"slices"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
)

// Share snapshots and directory reports have independent retention budgets.
const maxShareOmissionExamples = 16

// SourceOmissionExample keeps directory identity separate from the compact,
// potentially ambiguous display label. Full native paths stay in scan events.
type SourceOmissionExample struct {
	Directory  catalog.DirectoryID
	ParentHint string
	catalog.SourceOmission
}

// SourceOmissionSummary aggregates skipped source items across committed
// directories discovered so far for authoritative snapshot projection.
type SourceOmissionSummary struct {
	Count        uint64
	ReasonCounts catalog.SourceOmissionCounts
	Examples     []SourceOmissionExample
}

// Startup never waits and retains failure as well as successful first readiness.
func (c *Controller) Startup() (Ready, error, bool) {
	select {
	case <-c.readyDone:
		return cloneReady(c.ready), c.readyErr, true
	default:
		return Ready{}, nil, false
	}
}

func (c *Controller) bindRelayStatus(read func() relayset.SenderStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return
	}
	c.relayStatus, c.hasRelayStatus = read, true
}

// RelayStatus reads the relay owner independently of observation delivery.
func (c *Controller) RelayStatus() (relayset.SenderStatus, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.relayStatus != nil {
		return c.relayStatus(), true
	}
	return c.finalRelayStatus, c.hasRelayStatus
}

// RecordSourceOmissions records one committed directory's omissions at most
// once per non-zero DirectoryID, keeping samples bounded for UI summaries.
func (c *Controller) RecordSourceOmissions(summary catalog.SourceOmissions) bool {
	if summary.Count == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return false
	}
	if !summary.Directory.IsZero() {
		if c.omittedDirs == nil {
			c.omittedDirs = make(map[catalog.DirectoryID]struct{})
		}
		if _, recorded := c.omittedDirs[summary.Directory]; recorded {
			return false
		}
		c.omittedDirs[summary.Directory] = struct{}{}
	}
	c.omissions.add(summary)
	return true
}

func addOmittedCount(total, additional uint64) uint64 {
	return total + min(additional, ^uint64(0)-total)
}

func (s *SourceOmissionSummary) add(summary catalog.SourceOmissions) {
	s.Count = addOmittedCount(s.Count, summary.Count)
	if s.ReasonCounts == nil && len(summary.ReasonCounts) != 0 {
		s.ReasonCounts = make(catalog.SourceOmissionCounts)
	}
	for reason, count := range summary.ReasonCounts {
		s.ReasonCounts[reason] = addOmittedCount(s.ReasonCounts[reason], count)
	}

	// Keep one representative per cause before repeats so a late cause
	// can evict a repeat without erasing evidence of an earlier one.
	seen := make(map[catalog.SourceOmissionReason]bool)
	for _, sample := range s.Examples {
		seen[sample.Reason] = true
	}
	for _, item := range summary.Samples {
		sample := SourceOmissionExample{Directory: summary.Directory, ParentHint: summary.ParentHint, SourceOmission: item}
		if seen[sample.Reason] {
			if len(s.Examples) < maxShareOmissionExamples {
				s.Examples = append(s.Examples, sample)
			}
			continue
		}
		if len(seen) == maxShareOmissionExamples {
			break
		}
		if len(s.Examples) == maxShareOmissionExamples {
			s.Examples = s.Examples[:maxShareOmissionExamples-1]
		}
		s.Examples = slices.Insert(s.Examples, len(seen), sample)
		seen[sample.Reason] = true
	}
}

// SourceOmissions returns the authoritative omission summary when any item has
// been skipped across discovered directories.
func (c *Controller) SourceOmissions() (SourceOmissionSummary, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.omissions.Count == 0 {
		return SourceOmissionSummary{}, false
	}
	return SourceOmissionSummary{
		Count:        c.omissions.Count,
		ReasonCounts: maps.Clone(c.omissions.ReasonCounts),
		Examples:     slices.Clone(c.omissions.Examples),
	}, true
}
