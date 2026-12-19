package catalog

import (
	"strings"

	"github.com/windshare/windshare/core/internal/unicode15"
)

// OmissionParents retains share-relative context for local feedback. The root
// and early branches can distinguish otherwise identical directory tails.
// Private storage lets issues and snapshots share it without retaining a locator.
type OmissionParents struct {
	names []string
	depth int
}

const retainedLevelsPerEnd = 4

// NewOmissionParents accepts a selected root name and slash-separated descendants.
func NewOmissionParents(root, relative string) OmissionParents {
	if relative == "" {
		return OmissionParents{names: []string{parentLabel(root)}, depth: 1}
	}
	depth := 2 + strings.Count(relative, "/")
	names := make([]string, 0, min(depth, 2*retainedLevelsPerEnd))
	names = append(names, parentLabel(root))
	level := 1
	for name := range strings.SplitSeq(relative, "/") {
		if level < retainedLevelsPerEnd || depth-level <= retainedLevelsPerEnd {
			names = append(names, parentLabel(name))
		}
		level++
	}
	return OmissionParents{names: names, depth: depth}
}

func (p OmissionParents) Depth() int { return p.depth }

// Ancestor counts from the immediate parent at distance zero. An empty label
// denotes an omitted level or one outside the selected root.
func (p OmissionParents) Ancestor(distance int) string {
	level := p.depth - 1 - distance
	switch {
	case level < 0 || distance < 0:
		return ""
	case level < retainedLevelsPerEnd:
		return p.names[level]
	case distance < retainedLevelsPerEnd:
		return p.names[len(p.names)-1-distance]
	default:
		return ""
	}
}

func parentLabel(name string) string {
	const edgeRunes = 16
	name = unicode15.NormalizeNFC(name)
	runes := []rune(name)
	if len(runes) <= 2*edgeRunes {
		// A substring can otherwise pin the entire native path in a snapshot.
		return strings.Clone(name)
	}
	return string(runes[:edgeRunes]) + "…" + string(runes[len(runes)-edgeRunes:])
}
