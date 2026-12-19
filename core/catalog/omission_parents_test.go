package catalog

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestOmissionParentsRetainOnlyBoundedPathEdges(t *testing.T) {
	for depth := 1; depth <= MaxPathDepth; depth++ {
		names := make([]string, depth)
		for i := range names {
			names[i] = fmt.Sprintf("level-%d", i)
		}
		parents := NewOmissionParents(names[0], strings.Join(names[1:], "/"))
		if parents.Depth() != depth || len(parents.names) > 2*retainedLevelsPerEnd {
			t.Fatalf("depth %d: %+v", depth, parents)
		}
		for level, name := range names {
			distance := depth - level - 1
			if level >= retainedLevelsPerEnd && distance >= retainedLevelsPerEnd {
				name = ""
			}
			if got := parents.Ancestor(distance); got != name {
				t.Fatalf("depth %d, ancestor %d = %q, want %q", depth, distance, got, name)
			}
		}
	}
}

func TestOmissionParentsBoundLongUnicodeComponents(t *testing.T) {
	long := "起" + strings.Repeat("山", 300) + "末"
	parents := NewOmissionParents(long, long)
	for distance := range parents.Depth() {
		got := parents.Ancestor(distance)
		if !utf8.ValidString(got) || !strings.HasPrefix(got, "起") || !strings.HasSuffix(got, "末") ||
			!strings.Contains(got, "…") || utf8.RuneCountInString(got) > 33 {
			t.Fatalf("unbounded or broken parent label: %q", got)
		}
	}
}

func TestDisplayNameEquivalenceIncludesPartnersAndPreservesInvalidBytes(t *testing.T) {
	group := NewSiblingCollisionOmission("CAFÉ", "cafe\u0301")
	name := SourceOmission{Name: "café"}
	if !group.SharesDisplayName(name) || !name.SharesDisplayName(group) {
		t.Fatal("missed canonically equivalent collision partner")
	}
	if (SourceOmission{Name: "\xff"}).SharesDisplayName(SourceOmission{Name: "\xfe"}) {
		t.Fatal("different invalid byte sequences have no shared Unicode spelling")
	}
}
