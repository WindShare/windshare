package osfs

import (
	"io/fs"
	"os"
	"path/filepath"

	"github.com/windshare/windshare/core/catalog"
)

// selectedObjectKey narrows identity candidates before os.SameFile. One object
// stat twice in a row reports the same values, so equal objects share a key;
// unequal objects that happen to collide are separated by os.SameFile.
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

// selectedOverlapIndex finds selected roots that would deliver the same bytes
// twice. Selected roots become siblings under one synthetic root, so a root
// inside another selected directory, or one object selected through two
// paths, would arrive twice under different receiver paths.
type selectedOverlapIndex struct {
	labels      []string
	roots       []selectedRoot
	directories map[selectedObjectKey][]selectedObject
	ancestors   map[string]int    // directory path -> containing root, or -1
	links       map[string]string // linked ancestor -> resolved path, or ""
}

const (
	ancestorNoContainer = -1
	ancestorLink        = -2
)

// findSelectedRootOverlap reports the first overlapping selection.
//
// Directory identity, not spelling, decides: symlinked parents,
// case-insensitive volumes and resolved top-level links all reach the same
// directory. A root's ancestors are walked lexically until a symlink, which is
// resolved before the walk continues, so a root reached through a link inside
// a selected directory (which the scan skips) is not reported, while a
// symlinked prefix such as macOS /tmp costs one resolution for all roots.
//
// Cost: single-root shares do nothing. Without a selected directory, only
// files whose resolved names match are stat'ed. Otherwise each selected
// directory is stat'ed once and each distinct ancestor is lstat'ed once.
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
	for nested, root := range roots {
		if container := index.containerOf(filepath.Dir(root.target), nested); container >= 0 {
			return &catalog.SelectionOverlapError{ContainerLabel: labels[container], NestedLabel: labels[nested]}
		}
	}
	return nil
}

// sameObject reports two roots that reach one object and indexes selected
// directories by identity. Paths to one object end in the same resolved name
// (the open target of a selected link is its resolved path), so only roots
// sharing that name are compared. Files must also share a physical path:
// hard links are distinct selections with their own names.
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
						ContainerLabel: index.labels[positions[first]], NestedLabel: index.labels[positions[second]], Same: true,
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

// containerOf walks dir and its parents, returning the selected directory
// other than nested that contains them, or a negative value.
func (index *selectedOverlapIndex) containerOf(dir string, nested int) int {
	resolved := false
	for dir != "" {
		switch container := index.ancestor(dir); {
		case container == ancestorLink:
			// A resolved path has no links left; meeting one again (or an
			// unresolvable link) ends the walk instead of risking a loop.
			if resolved {
				return ancestorNoContainer
			}
			dir, resolved = index.resolveLink(dir), true
			continue
		case container >= 0 && container != nested:
			return container
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ancestorNoContainer
}

func (index *selectedOverlapIndex) ancestor(dir string) int {
	if container, seen := index.ancestors[dir]; seen {
		return container
	}
	container := ancestorNoContainer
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
