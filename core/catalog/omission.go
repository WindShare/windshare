package catalog

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/internal/unicode15"
)

const (
	// MaxDirectoryOmissionSamples bounds local feedback for one committed directory.
	MaxDirectoryOmissionSamples = 16
	maxCollisionScalarPreview   = 4
)

type SourceOmissionReason string

const (
	SourceOmissionNone             SourceOmissionReason = ""
	SourceOmissionSymbolicLink     SourceOmissionReason = "symbolic_link"
	SourceOmissionReparsePoint     SourceOmissionReason = "reparse_point"
	SourceOmissionCloudPlaceholder SourceOmissionReason = "cloud_placeholder"
	SourceOmissionSpecialFile      SourceOmissionReason = "special_file"
	SourceOmissionName             SourceOmissionReason = "unrepresentable_name"
	// SourceOmissionNameCollision marks every member of a sibling group whose names
	// match under portable name matching; none can be preferred without guessing.
	SourceOmissionNameCollision     SourceOmissionReason = "name_collision"
	SourceOmissionAccessDenied      SourceOmissionReason = "access_denied"
	SourceOmissionPathTooDeep       SourceOmissionReason = "path_too_deep"
	SourceOmissionPathTooLong       SourceOmissionReason = "path_too_long"
	SourceOmissionNativePathTooLong SourceOmissionReason = "native_path_too_long"
)

func (reason SourceOmissionReason) Valid() bool {
	switch reason {
	case SourceOmissionSymbolicLink, SourceOmissionReparsePoint, SourceOmissionCloudPlaceholder,
		SourceOmissionSpecialFile, SourceOmissionName, SourceOmissionNameCollision, SourceOmissionAccessDenied:
		return true
	default:
		return reason.IsPathLimit()
	}
}

func (reason SourceOmissionReason) RequiresDetail() bool {
	return reason == SourceOmissionName || reason == SourceOmissionNameCollision
}

func (reason SourceOmissionReason) IsPathLimit() bool {
	return reason == SourceOmissionPathTooDeep || reason == SourceOmissionPathTooLong || reason == SourceOmissionNativePathTooLong
}

type SiblingConflictKind string

const (
	ConflictCaseFold      SiblingConflictKind = "case_fold"
	ConflictNormalization SiblingConflictKind = "normalization"
	ConflictDuplicate     SiblingConflictKind = "duplicate"
)

type SourceOmission struct {
	Name   string
	Reason SourceOmissionReason
	// ConflictingName retains the native spelling so localized clients can
	// show both sides even when only one member fits in the preview.
	ConflictingName string
	ConflictKind    SiblingConflictKind
	// Detail explains the rejected spelling or colliding partner, including code points when visually identical.
	Detail string
}

// portableSortKey follows the same canonicalization order as catalog admission, even
// when diagnostics preserve a pre-NFC spelling. Invalid native byte sequences
// have no Unicode identity and sort by their original bytes.
func (o SourceOmission) portableSortKey() string {
	if !utf8.ValidString(o.Name) {
		return o.Name
	}
	return siblingCollisionKey(unicode15.NormalizeNFC(o.Name))
}

func NewSiblingCollisionOmission(name, other string) SourceOmission {
	o := SourceOmission{Name: name, Reason: SourceOmissionNameCollision, ConflictingName: other}
	switch {
	case name == other:
		o.ConflictKind = ConflictDuplicate
		o.Detail = fmt.Sprintf("duplicate sibling %q", other)
	case unicode15.NormalizeNFC(name) == unicode15.NormalizeNFC(other):
		// Canonically equivalent spellings render alike. Localized clients need
		// the cause, while the CLI can also show the exact differing scalars.
		o.ConflictKind = ConflictNormalization
		left, right := differingRuneSpan([]rune(name), []rune(other))
		o.Detail = fmt.Sprintf("collides with sibling %q (%s vs %s)", other, formatScalarSpan(left), formatScalarSpan(right))
	default:
		o.ConflictKind = ConflictCaseFold
		o.Detail = fmt.Sprintf("collides with sibling %q", other)
	}
	return o
}

func differingRuneSpan(left, right []rune) ([]rune, []rune) {
	prefix := 0
	for prefix < len(left) && prefix < len(right) && left[prefix] == right[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(left)-prefix && suffix < len(right)-prefix &&
		left[len(left)-1-suffix] == right[len(right)-1-suffix] {
		suffix++
	}
	leftSpan := left[prefix : len(left)-suffix]
	rightSpan := right[prefix : len(right)-suffix]
	if len(leftSpan) == 0 || len(rightSpan) == 0 {
		return left, right
	}
	return leftSpan, rightSpan
}

func formatScalarSpan(scalars []rune) string {
	limit := min(len(scalars), maxCollisionScalarPreview)
	parts := make([]string, 0, limit+1)
	for index := range limit {
		parts = append(parts, fmt.Sprintf("%U", scalars[index]))
	}
	if len(scalars) > limit {
		parts = append(parts, "...")
	}
	return strings.Join(parts, " ")
}

// ScanOmissionReporter publishes the complete omission summary for one
// directory scan once admission and commit succeed. Admission contributes
// the full count of colliding siblings and only a bounded set of examples.
// Native paths and diagnostic correlation stay with the source.
type ScanOmissionReporter interface {
	ReportScanOmissions(collisionCount uint64, collisionSamples []SourceOmission)
}

type ScanOmissionReporterFunc func(collisionCount uint64, collisionSamples []SourceOmission)

func (report ScanOmissionReporterFunc) ReportScanOmissions(collisionCount uint64, collisionSamples []SourceOmission) {
	if report != nil {
		report(collisionCount, collisionSamples)
	}
}

// SourceOmissions is local source feedback after a stable directory scan.
// Native names and paths stay out of catalog wire metadata because some omitted
// names cannot be represented by the catalog grammar. Count measures immediate
// children; an omitted directory excludes its subtree without traversing it.
type SourceOmissions struct {
	Directory     DirectoryID
	Generation    DirectoryGeneration
	Attempt       ScanAttemptID
	DirectoryPath string
	// ParentHint is a bounded share-relative label for local feedback, never a locator.
	ParentHint   string
	Count        uint64
	ReasonCounts SourceOmissionCounts
	// Samples cover each reason before filling the remaining slots by name.
	// Display order within a directory is independent of enumeration order.
	Samples []SourceOmission
}

// SourceOmissionCounts covers every skipped child, including unsampled ones.
type SourceOmissionCounts map[SourceOmissionReason]uint64

func (counts SourceOmissionCounts) DiagnosticValue() diagnostics.Value {
	values := make([]diagnostics.Value, 0, len(counts))
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		values = append(values, diagnostics.Object(diagnostics.Fields{
			"reason": diagnostics.Text(string(reason)),
			"count":  diagnostics.Uint(counts[reason]),
		}))
	}
	return diagnostics.Array(values...)
}

// Observers must return promptly; presentation must not backpressure discovery.
type SourceOmissionObserver interface {
	ObserveSourceOmissions(SourceOmissions)
}

type SourceOmissionObserverFunc func(SourceOmissions)

func (observe SourceOmissionObserverFunc) ObserveSourceOmissions(value SourceOmissions) {
	if observe != nil {
		observe(value)
	}
}

// admitSortedSiblings withholds every sibling group whose names collide under
// portable matching in place, avoiding a duplicate NodeRecord slice while
// returning the memory bytes released from omitted records.
func admitSortedSiblings(
	records []NodeRecord,
	rawNames map[int]string,
) ([]NodeRecord, uint64, []SourceOmission, uint64) {
	if len(records) == 0 {
		return nil, 0, nil, 0
	}
	firstByKey := make(map[string]int, len(records))
	var collidingGroups map[string][]int
	var colliding []bool
	for index := range records {
		key := siblingCollisionKey(records[index].Entry().Name())
		first, exists := firstByKey[key]
		if !exists {
			firstByKey[key] = index
			continue
		}
		if collidingGroups == nil {
			collidingGroups = make(map[string][]int)
			colliding = make([]bool, len(records))
		}
		if !colliding[first] {
			colliding[first] = true
			collidingGroups[key] = append(collidingGroups[key], first)
		}
		colliding[index] = true
		collidingGroups[key] = append(collidingGroups[key], index)
	}
	if len(collidingGroups) == 0 {
		return records, 0, nil, 0
	}

	rawNameFor := func(index int) string {
		if raw, ok := rawNames[index]; ok {
			return raw
		}
		return records[index].Entry().Name()
	}

	keys := make([]string, 0, len(collidingGroups))
	for key := range collidingGroups {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	var omittedCount uint64
	var samples []SourceOmission
	for _, key := range keys {
		members := collidingGroups[key]
		slices.SortFunc(members, func(left, right int) int {
			return strings.Compare(rawNameFor(left), rawNameFor(right))
		})
		omittedCount += uint64(len(members))
		if len(samples) >= MaxDirectoryOmissionSamples {
			continue
		}
		firstName := rawNameFor(members[0])
		secondName := rawNameFor(members[1])
		samples = append(samples, NewSiblingCollisionOmission(firstName, secondName))
		for _, member := range members[1:] {
			if len(samples) >= MaxDirectoryOmissionSamples {
				break
			}
			samples = append(samples, NewSiblingCollisionOmission(rawNameFor(member), firstName))
		}
	}

	var omittedBytes uint64
	kept := 0
	for index := range records {
		if colliding[index] {
			omittedBytes += records[index].EstimatedMemoryBytes()
			continue
		}
		if kept != index {
			records[kept] = records[index]
		}
		kept++
	}
	clear(records[kept:])
	if kept == 0 {
		return nil, omittedCount, samples, omittedBytes
	}
	return records[:kept], omittedCount, samples, omittedBytes
}
