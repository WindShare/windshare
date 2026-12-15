package osfs

import (
	"io/fs"
	"os"
	"path/filepath"

	"github.com/windshare/windshare/core/catalog"
)

// selectedObjectKey narrows identity candidates before os.SameFile. One object
// stat twice in a row reports the same values, so equal objects share a key;
// unequal objects that happen to collide are separated by os.SameFile. A
// selected directory modified between its stat and an ancestor lstat can miss
// its match; the share then proceeds exactly as it did before this check.
type selectedObjectKey struct {
	modTime int64
	size    int64
	mode    fs.FileMode
}

func selectedObjectKeyOf(info fs.FileInfo) selectedObjectKey {
	return selectedObjectKey{modTime: info.ModTime().UnixNano(), size: info.Size(), mode: info.Mode()}
}

type selectedObject struct {
	index int
	info  fs.FileInfo
}

// selectedOverlapIndex finds selected roots that would deliver the same
// content twice. Selected roots become siblings under one synthetic root, so a
// root that another selected directory's scan reaches, or one object selected
// through two paths, would arrive under two receiver paths.
type selectedOverlapIndex struct {
	labels      []string
	roots       []selectedRoot
	directories map[selectedObjectKey][]selectedObject
	ancestors   map[string]int            // directory path -> selected root, or a negative marker
	links       map[string]string         // linked ancestor -> resolved path, or ""
	listings    map[string]map[string]int // directory -> sibling key counts, nil if unlistable
	paths       map[string]int            // selected directory open target -> root
	lstats      int                       // uncached ancestor lstats, bounded for walks
}

const (
	ancestorNoContainer = -1
	ancestorLink        = -2
)

// overlapWalkBudget bounds the uncached ancestor lstats (a few milliseconds)
// spent on roots whose lexical parents name no selected directory, which can
// overlap only through symlinked parents, case folding or bind mounts. Past it
// those roots are shared as before; lexically nested roots are always checked.
// A variable only so tests can exhaust it.
var overlapWalkBudget = 1024

// overlapStep is one name a directory scan must admit to reach a nested root:
// name inside the directory parent.
type overlapStep struct{ parent, name string }

// overlapCandidate is a selected directory found above a root, with how many
// steps (counted from the root) the scan needs to reach the root from it.
type overlapCandidate struct{ container, steps int }

// findSelectedRootOverlap reports overlapping selections in one pass: every
// root inside the first container found (outermost container per root), so a
// glob such as "proj proj/*" is reported once rather than one item per retry.
//
// Directory identity, not spelling, decides: symlinked parents,
// case-insensitive volumes and resolved top-level links all reach the same
// directory. A root's ancestors are walked lexically until a symlink, which is
// resolved before the walk continues, so a root reached through a link inside
// a selected directory (which the scan skips) is not reported, while a
// symlinked prefix such as macOS /tmp costs one resolution for all roots.
// Lexical nesting is found by path comparison alone and then verified, so
// the common case costs no ancestor syscalls; the identity walk is bounded by
// overlapWalkBudget.
// Before reporting, each name between the container and the root is checked
// the way the scan admits it (representable name, no sibling name collision,
// listable parent), so roots under subtrees the scan omits are still shared.
//
// One object selected through two paths counts only when both reach it by
// the same physical path: a symlinked duplicate is rejected, while hard links
// are distinct directory entries with their own names and stay allowed.
//
// Cost: single-root shares do nothing. Without a selected directory, only
// files whose resolved names match are stat'ed. Otherwise each selected
// directory is stat'ed once, lexical candidates are lstat'ed and listed only
// on the path from the container to the root, and the identity walk lstats at
// most overlapWalkBudget distinct ancestors in total.
// Stat failures only skip the check: the roots are already open.
func findSelectedRootOverlap(labels []string, roots []selectedRoot) *catalog.SelectionOverlapError {
	if len(roots) < 2 || len(labels) != len(roots) {
		return nil
	}
	index := selectedOverlapIndex{labels: labels, roots: roots}
	if overlap := index.sameObject(); overlap != nil {
		return overlap
	}
	if len(index.directories) == 0 {
		return nil
	}
	index.ancestors, index.links = make(map[string]int), make(map[string]string)
	index.listings = make(map[string]map[string]int)
	index.paths = make(map[string]int, len(index.roots))
	for _, objects := range index.directories {
		for _, object := range objects {
			index.paths[filepath.Clean(roots[object.index].target)] = object.index
		}
	}
	var overlap *catalog.SelectionOverlapError
	first := ancestorNoContainer
	for nested := range roots {
		container := index.containerOf(nested)
		if container < 0 || (first >= 0 && container != first) {
			continue
		}
		if overlap == nil {
			first = container
			overlap = &catalog.SelectionOverlapError{ContainerLabel: labels[container]}
		}
		overlap.NestedCount++
		if len(overlap.NestedLabels) < catalog.MaxSelectionOverlapSamples {
			overlap.NestedLabels = append(overlap.NestedLabels, labels[nested])
		}
	}
	return overlap
}

// sameObject reports two roots that reach one object and indexes selected
// directories by identity. Paths to one object end in the same resolved name
// (the open target of a selected link is its resolved path), so only roots
// sharing that name are compared.
func (index *selectedOverlapIndex) sameObject() *catalog.SelectionOverlapError {
	byName := make(map[string][]int, len(index.roots))
	for position, root := range index.roots {
		if root.directory {
			info, err := os.Stat(root.target)
			if err != nil || !info.IsDir() {
				continue
			}
			if index.directories == nil {
				index.directories = make(map[selectedObjectKey][]selectedObject)
			}
			key := selectedObjectKeyOf(info)
			index.directories[key] = append(index.directories[key], selectedObject{index: position, info: info})
		}
		name := filepath.Base(root.target)
		byName[name] = append(byName[name], position)
	}
	for _, positions := range byName {
		if len(positions) < 2 {
			continue
		}
		infos := make([]fs.FileInfo, len(positions))
		for slot, position := range positions {
			if info, err := os.Stat(index.roots[position].target); err == nil {
				infos[slot] = info
			}
		}
		for second := 1; second < len(positions); second++ {
			for first := range second {
				if index.reachSameObject(positions[first], infos[first], positions[second], infos[second]) {
					return &catalog.SelectionOverlapError{
						ContainerLabel: index.labels[positions[first]],
						NestedLabels:   []string{index.labels[positions[second]]}, NestedCount: 1, Same: true,
					}
				}
			}
		}
	}
	return nil
}

func (index *selectedOverlapIndex) reachSameObject(first int, firstInfo fs.FileInfo, second int, secondInfo fs.FileInfo) bool {
	if firstInfo == nil || secondInfo == nil || firstInfo.IsDir() != secondInfo.IsDir() || !os.SameFile(firstInfo, secondInfo) {
		return false
	}
	if firstInfo.IsDir() {
		return true
	}
	firstParent, firstErr := filepath.EvalSymlinks(filepath.Dir(index.roots[first].target))
	secondParent, secondErr := filepath.EvalSymlinks(filepath.Dir(index.roots[second].target))
	return firstErr == nil && secondErr == nil && firstParent == secondParent
}

// containerOf returns the outermost selected directory other than nested
// whose scan would reach root nested, or a negative value. Preferring the
// outermost container reports "a a/b a/b/c" under a at once.
func (index *selectedOverlapIndex) containerOf(nested int) int {
	if container := index.lexicalContainerOf(nested); container >= 0 {
		return container
	}
	return index.walkContainerOf(nested)
}

// lexicalContainerOf finds selected directories among the root's lexical
// parents by path alone, then verifies the outermost first: no symlink between
// the root and the container (else the walk decides), the same directory
// object, and every name admitted by the scan.
func (index *selectedOverlapIndex) lexicalContainerOf(nested int) int {
	target := index.roots[nested].target
	dir := filepath.Dir(target)
	steps := []overlapStep{{parent: dir, name: filepath.Base(target)}}
	var candidates []overlapCandidate
	for {
		if container, selected := index.paths[dir]; selected && container != nested {
			candidates = append(candidates, overlapCandidate{container: container, steps: len(steps)})
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		steps = append(steps, overlapStep{parent: parent, name: filepath.Base(dir)})
		dir = parent
	}
	for position := len(candidates) - 1; position >= 0; position-- {
		candidate := candidates[position]
		if index.lexicalPathVerified(steps[:candidate.steps], candidate.container) && index.scanReaches(steps[:candidate.steps]) {
			return candidate.container
		}
	}
	return ancestorNoContainer
}

func (index *selectedOverlapIndex) lexicalPathVerified(steps []overlapStep, container int) bool {
	for position, step := range steps {
		found := index.ancestor(step.parent)
		if found == ancestorLink || (position == len(steps)-1 && found != container) {
			return false
		}
	}
	return true
}

// walkContainerOf walks the root's physical parents by identity. It gives up,
// sharing the root as before, once the walk budget is spent.
func (index *selectedOverlapIndex) walkContainerOf(nested int) int {
	target := index.roots[nested].target
	dir := filepath.Dir(target)
	steps := []overlapStep{{parent: dir, name: filepath.Base(target)}}
	var candidates []overlapCandidate
	resolved := false
	for dir != "" {
		if _, cached := index.ancestors[dir]; !cached && index.lstats >= overlapWalkBudget {
			return ancestorNoContainer
		}
		container := index.ancestor(dir)
		if container == ancestorLink {
			// A resolved path has no links left; meeting one again (or an
			// unresolvable link) ends the walk instead of risking a loop.
			if resolved {
				break
			}
			dir, resolved = index.resolveLink(dir), true
			continue
		}
		if container >= 0 && container != nested {
			candidates = append(candidates, overlapCandidate{container: container, steps: len(steps)})
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		steps = append(steps, overlapStep{parent: parent, name: filepath.Base(dir)})
		dir = parent
	}
	for position := len(candidates) - 1; position >= 0; position-- {
		if index.scanReaches(steps[:candidates[position].steps]) {
			return candidates[position].container
		}
	}
	return ancestorNoContainer
}

// scanReaches reports whether a directory scan admits every step, mirroring
// the scan's omissions: unrepresentable names, sibling name collisions (every
// member is omitted) and directories it cannot list. Other omissions (links,
// special files) cannot appear: the walk resolves links and roots are files or
// directories. The scan's depth limit is not modelled.
func (index *selectedOverlapIndex) scanReaches(steps []overlapStep) bool {
	for _, step := range steps {
		if _, err := catalog.CanonicalName(step.name); err != nil {
			return false
		}
		if index.listing(step.parent)[catalog.SiblingNameKey(step.name)] != 1 {
			return false
		}
	}
	return true
}

func (index *selectedOverlapIndex) listing(dir string) map[string]int {
	if keys, seen := index.listings[dir]; seen {
		return keys
	}
	var keys map[string]int
	if handle, err := os.Open(dir); err == nil {
		names, readErr := handle.Readdirnames(-1)
		_ = handle.Close()
		if readErr == nil {
			keys = make(map[string]int, len(names))
			for _, name := range names {
				keys[catalog.SiblingNameKey(name)]++
			}
		}
	}
	index.listings[dir] = keys
	return keys
}

func (index *selectedOverlapIndex) ancestor(dir string) int {
	if container, seen := index.ancestors[dir]; seen {
		return container
	}
	container := ancestorNoContainer
	index.lstats++
	if info, err := os.Lstat(dir); err == nil {
		// Symlinks, and reparse points Go reports as irregular, lead
		// elsewhere: resolve them rather than trusting the lexical parent.
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			container = ancestorLink
		} else {
			for _, candidate := range index.directories[selectedObjectKeyOf(info)] {
				if os.SameFile(candidate.info, info) {
					container = candidate.index
					break
				}
			}
		}
	}
	index.ancestors[dir] = container
	return container
}

func (index *selectedOverlapIndex) resolveLink(dir string) string {
	if resolved, seen := index.links[dir]; seen {
		return resolved
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		resolved = ""
	}
	index.links[dir] = resolved
	return resolved
}
