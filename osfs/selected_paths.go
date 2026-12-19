package osfs

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/osfs/internal/pathfailure"
)

type selectedPath struct {
	label, absolute string
}

type pathSelection struct {
	entries         []selectedPath
	groupedChildren uint64
}

// The first spelling is kept for diagnostics. Only lexical repeats are
// redundant: links and descendants may be intentional top-level entries.
func selectPaths(ctx context.Context, labels []string) (pathSelection, error) {
	capacity := min(len(labels), catalog.MaxSelectedRoots)
	entries := make([]selectedPath, 0, capacity)
	children := make(map[string]uint64, capacity)
	for _, label := range labels {
		if err := ctx.Err(); err != nil {
			return pathSelection{}, err
		}
		absolute, err := absoluteSelectedPath(label)
		if err != nil {
			cause := classifySourceError("acquire selected root", catalog.SourceReference{}, err)
			return pathSelection{}, &catalog.SelectionError{Label: label, Cause: cause}
		}
		if _, repeated := children[absolute]; repeated {
			continue
		}
		if len(entries) == catalog.MaxSelectedRoots {
			return pathSelection{}, fmt.Errorf("osfs: select at most %d distinct roots", catalog.MaxSelectedRoots)
		}
		children[absolute] = 0
		entries = append(entries, selectedPath{label: label, absolute: absolute})
	}
	return pathSelection{entries: entries, groupedChildren: countGroupedChildren(children)}, nil
}

// A single highlighted child is useful on its own. A group may come from
// shell expansion of "dir dir/*". No scan is needed to describe the selection.
func countGroupedChildren(children map[string]uint64) uint64 {
	const minGroupSize = 2
	if len(children) <= minGroupSize {
		return 0
	}
	for path := range children {
		parent := filepath.Dir(path)
		if _, selected := children[parent]; selected && parent != path {
			children[parent]++
		}
	}
	var total uint64
	for _, count := range children {
		if count >= minGroupSize {
			total += count
		}
	}
	return total
}

func absoluteSelectedPath(selectedPath string) (string, error) {
	if selectedPath == "" {
		// filepath.Abs("") is the working directory; an empty selection (typically an
		// unset variable) must not silently publish it. Report it as any other
		// missing root.
		return "", pathfailure.Filesystem("resolve selected root", selectedPath, fs.ErrNotExist)
	}
	absolute, err := filepath.Abs(selectedPath)
	if err != nil {
		return "", pathfailure.Filesystem("resolve selected root", selectedPath, err)
	}
	return absolute, nil
}
