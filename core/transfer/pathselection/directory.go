// Package pathselection resolves explicit catalog paths from authenticated directory listings.
package pathselection

import (
	"slices"
	"sort"
	"strings"

	"github.com/windshare/windshare/core/catalog"
)

// Missing describes an absent target. A nonzero omission count is evidence
// about its first missing component, never proof of which item was skipped.
type Missing struct {
	Path             string
	PossibleOmission DirectoryOmission
}

type DirectoryOmission struct {
	DirectoryPath   string
	OmittedChildren uint64
}

// Directory indexes just the next components requested in this listing.
// Its zero value is sufficient for whole-share and opaque selections.
type Directory struct {
	path      string
	prefixLen int
	targets   []string
	children  map[string]child
}

type child struct {
	path     string
	selected bool
	kind     catalog.NodeKind
}

// Compare against the directory boundary without allocating path + "/" for
// each candidate directory. "a.txt" sorts between "a" and "a/b" and belongs
// outside the range, as does the exact target "a".
func compareDescendant(target, path string) int {
	if path == "" {
		return 0
	}
	rest, ok := strings.CutPrefix(target, path)
	if !ok {
		return strings.Compare(target, path)
	}
	if rest == "" {
		return -1
	}
	return int(rest[0]) - int('/')
}

func HasDescendant(sorted []string, path string) bool {
	_, found := slices.BinarySearchFunc(sorted, path, compareDescendant)
	return found
}

// NewDirectory borrows the sorted canonical paths for one directory walk.
func NewDirectory(sorted []string, path string) Directory {
	start, found := slices.BinarySearchFunc(sorted, path, compareDescendant)
	if !found {
		return Directory{}
	}
	rest := sorted[start:]
	end := sort.Search(len(rest), func(i int) bool { return compareDescendant(rest[i], path) > 0 })
	targets := rest[:end]
	d := Directory{path: path, targets: targets, children: make(map[string]child)}
	if path != "" {
		d.prefixLen = len(path) + 1
	}
	for _, target := range targets {
		name, nested := d.component(target)
		// The exact target sorts before all its descendants. Slicing the
		// original path avoids reconstructing prefixes for every catalog entry.
		if _, exists := d.children[name]; !exists {
			d.children[name] = child{path: target[:d.prefixLen+len(name)], selected: !nested}
		}
	}
	return d
}

func (d Directory) component(target string) (string, bool) {
	name, _, nested := strings.Cut(target[d.prefixLen:], "/")
	return name, nested
}

// Observe returns the requested child path (empty for unrelated entries) and
// whether it was selected directly. Only the shape probe needs the full entry.
func (d Directory) Observe(entry catalog.Entry) (path string, selected bool) {
	child, ok := d.children[entry.Name()]
	if !ok {
		return "", false
	}
	child.kind = entry.Kind()
	d.children[entry.Name()] = child
	return child.path, child.selected
}

// Resolution accumulates only absences proved by complete directory generations.
// Discard it if a later part of the walk fails or exceeds its budget.
type Resolution struct {
	missing []Missing
}

func (r *Resolution) Commit(d Directory, omittedChildren uint64) {
	for _, target := range d.targets {
		name, nested := d.component(target)
		switch d.children[name].kind {
		case catalog.NodeKindUnknown:
			missing := Missing{Path: target}
			if omittedChildren != 0 {
				missing.PossibleOmission = DirectoryOmission{DirectoryPath: d.path, OmittedChildren: omittedChildren}
			}
			r.missing = append(r.missing, missing)
		case catalog.NodeKindFile:
			// A file proves descendants impossible, regardless of skipped siblings.
			if nested {
				r.missing = append(r.missing, Missing{Path: target})
			}
		}
	}
}

func (r Resolution) HasMissing() bool { return len(r.missing) != 0 }

// Finish transfers ownership in canonical order independent of directory replay order.
func (r *Resolution) Finish() []Missing {
	missing := r.missing
	r.missing = nil
	slices.SortFunc(missing, func(a, b Missing) int { return strings.Compare(a.Path, b.Path) })
	return missing
}
