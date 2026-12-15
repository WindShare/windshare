package catalog

import (
	"fmt"
	"slices"
	"strings"

	"github.com/windshare/windshare/core/internal/unicode15"
)

type SiblingConflictKind string

const (
	ConflictCaseFold      SiblingConflictKind = "case_fold"
	ConflictNormalization SiblingConflictKind = "normalization"
	ConflictDuplicate     SiblingConflictKind = "duplicate"
	ConflictMixed         SiblingConflictKind = "mixed"
)

const (
	// Spelling detail and problem slots have independent limits. A single
	// wide group must leave room to report other conflicts in the directory.
	maxCollisionSpellings     = 16
	maxCollisionScalarPreview = 4
)

type siblingCollision struct {
	count      uint64
	kind       SiblingConflictKind
	otherNames []string
}

func (o SourceOmission) ConflictKind() SiblingConflictKind {
	if o.collision == nil {
		return ""
	}
	return o.collision.kind
}

// ConflictingNames excludes the representative already in Name.
func (o SourceOmission) ConflictingNames() []string {
	if o.collision == nil {
		return nil
	}
	return slices.Clone(o.collision.otherNames)
}

// SharesSpelling supports path hints when different directories contain
// matching names. A partner may be the only spelling common to both samples.
func (o SourceOmission) SharesSpelling(other SourceOmission) bool {
	matches := func(name string) bool {
		return other.Name == name || other.collision != nil && slices.Contains(other.collision.otherNames, name)
	}
	return matches(o.Name) || o.collision != nil && slices.ContainsFunc(o.collision.otherNames, matches)
}

// NewSiblingCollisionOmission accepts the native spellings of one known
// collision in display order. Directory admission already has their NFC forms.
func NewSiblingCollisionOmission(first, second string, rest ...string) SourceOmission {
	return siblingCollisionOmission(2+len(rest), func(i int) (string, string) {
		var name string
		switch i {
		case 0:
			name = first
		case 1:
			name = second
		default:
			name = rest[i-2]
		}
		return name, unicode15.NormalizeNFC(name)
	})
}

type collisionNameAt func(int) (raw, nfc string)

func siblingCollisionOmission(size int, nameAt collisionNameAt) SourceOmission {
	first, canonical := nameAt(0)
	limit := min(size, maxCollisionSpellings)
	group := &siblingCollision{
		count: uint64(size), kind: collisionKind(size, nameAt),
		otherNames: make([]string, 0, limit-1),
	}
	var detail strings.Builder
	if size == 2 {
		detail.WriteString("collides with sibling ")
	} else {
		detail.WriteString("collides with siblings ")
	}
	// A normalization pair can occur anywhere in a mixed group, including
	// between two spellings that both differ in case from the representative.
	byNFC := map[string]string{canonical: first}
	for i := 1; i < limit; i++ {
		name, nfc := nameAt(i)
		group.otherNames = append(group.otherNames, name)
		if i > 1 {
			detail.WriteString(", ")
		}
		fmt.Fprintf(&detail, "%q", name)
		if other, ok := byNFC[nfc]; !ok {
			byNFC[nfc] = name
		} else if other != name {
			left, right := differingRuneSpan([]rune(other), []rune(name))
			fmt.Fprintf(&detail, " (%s vs %s)", formatScalarSpan(left), formatScalarSpan(right))
		}
	}
	if size > maxCollisionSpellings {
		fmt.Fprintf(&detail, " and %d more", size-maxCollisionSpellings)
	}
	if group.kind == ConflictDuplicate {
		detail.Reset()
		fmt.Fprintf(&detail, "duplicate sibling %q", first)
	}
	return SourceOmission{Name: first, Reason: SourceOmissionNameCollision, collision: group, Detail: detail.String()}
}

// Inspect all members, including those beyond the spelling preview. Two
// decomposed names can still differ only by case.
func collisionKind(size int, nameAt collisionNameAt) SiblingConflictKind {
	first, canonical := nameAt(0)
	var folded, normalized bool
	for i := 1; i < size; i++ {
		name, nfc := nameAt(i)
		if name == first {
			continue
		}
		if nfc == canonical {
			normalized = true
		} else {
			folded = true
			if first != canonical || name != nfc {
				normalized = normalized || unicode15.FullCaseFold(first) != unicode15.FullCaseFold(name)
			}
		}
		if folded && normalized {
			return ConflictMixed
		}
	}
	if folded {
		return ConflictCaseFold
	}
	if normalized {
		return ConflictNormalization
	}
	return ConflictDuplicate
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
