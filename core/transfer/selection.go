package transfer

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
)

const (
	SmallTransferFileLimit      = uint64(30)
	SmallTransferByteLimit      = uint64(8) << 20
	MaxSelectionRuleOverrides   = catalog.MaxSelectedRoots
	MaxSelectionPathTargets     = catalog.MaxSelectedRoots
	MaxSelectionPathTargetBytes = catalog.MaxSelectedRootNamesBytes
)

var (
	ErrInvalidSelectionRules  = errors.New("transfer selection rules are invalid")
	ErrSelectionTargetMissing = errors.New("transfer selection target was not found")
)

type SelectionOverride struct {
	DirectoryID catalog.DirectoryID
	FileID      catalog.FileID
	Selected    bool

	// Ancestors carries UI provenance into structural validation, but opaque IDs
	// do not make the chain independently trustworthy enough to prune discovery.
	Ancestors []catalog.DirectoryID
}

type SelectionMode uint8

const (
	SelectionByNodeID SelectionMode = iota + 1
	SelectionByCatalogPath
)

// SelectionRules is a frozen job selector with exactly one authority mode.
// Node-ID rules consume authenticated opaque catalog identities. Catalog-path
// targets are bounded local CLI intent matched only against authenticated
// catalog names; they are neither wire authority nor local-filesystem paths.
type SelectionRules struct {
	valid               bool
	mode                SelectionMode
	defaultSelected     bool
	directories         map[catalog.DirectoryID]bool
	files               map[catalog.FileID]bool
	pathTargets         []string
	pathTargetSet       map[string]struct{}
	hasSelection        bool
	hasSelectedOverride bool
}

func NewPathSelectionRules(paths []string) (SelectionRules, error) {
	if len(paths) == 0 || len(paths) > MaxSelectionPathTargets {
		return SelectionRules{}, ErrInvalidSelectionRules
	}
	targetSet := make(map[string]struct{}, len(paths))
	var totalBytes uint64
	for _, path := range paths {
		canonical, err := catalog.CanonicalPath(path)
		if err != nil || canonical != path {
			return SelectionRules{}, errors.Join(ErrInvalidSelectionRules, err)
		}
		if _, duplicate := targetSet[canonical]; duplicate {
			return SelectionRules{}, ErrInvalidSelectionRules
		}
		totalBytes += uint64(len(canonical))
		if totalBytes > MaxSelectionPathTargetBytes {
			return SelectionRules{}, ErrInvalidSelectionRules
		}
		targetSet[canonical] = struct{}{}
	}
	targets := make([]string, 0, len(targetSet))
	for target := range targetSet {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	return SelectionRules{
		valid: true, mode: SelectionByCatalogPath,
		directories: make(map[catalog.DirectoryID]bool), files: make(map[catalog.FileID]bool),
		pathTargets: targets, pathTargetSet: targetSet, hasSelection: true,
	}, nil
}

func NewSelectionRules(defaultSelected bool, overrides []SelectionOverride) (SelectionRules, error) {
	if len(overrides) > MaxSelectionRuleOverrides {
		return SelectionRules{}, ErrInvalidSelectionRules
	}
	rules := SelectionRules{
		valid:           true,
		mode:            SelectionByNodeID,
		defaultSelected: defaultSelected,
		directories:     make(map[catalog.DirectoryID]bool),
		files:           make(map[catalog.FileID]bool),
		hasSelection:    defaultSelected,
	}
	seen := make(map[catalog.NodeID]struct{}, len(overrides))
	for _, override := range overrides {
		hasDirectory := !override.DirectoryID.IsZero()
		hasFile := !override.FileID.IsZero()
		if hasDirectory == hasFile {
			return SelectionRules{}, ErrInvalidSelectionRules
		}
		var node catalog.NodeID
		if hasDirectory {
			node = override.DirectoryID.NodeID()
			rules.directories[override.DirectoryID] = override.Selected
		} else {
			node = override.FileID.NodeID()
			rules.files[override.FileID] = override.Selected
		}
		if _, duplicate := seen[node]; duplicate {
			return SelectionRules{}, ErrInvalidSelectionRules
		}
		seen[node] = struct{}{}
		if len(override.Ancestors) > catalog.MaxPathDepth {
			return SelectionRules{}, ErrInvalidSelectionRules
		}
		ancestorSeen := make(map[catalog.DirectoryID]struct{}, len(override.Ancestors))
		for _, ancestor := range override.Ancestors {
			if ancestor.IsZero() {
				return SelectionRules{}, ErrInvalidSelectionRules
			}
			if _, duplicate := ancestorSeen[ancestor]; duplicate {
				return SelectionRules{}, ErrInvalidSelectionRules
			}
			ancestorSeen[ancestor] = struct{}{}
		}
		if override.Selected {
			rules.hasSelection = true
			rules.hasSelectedOverride = true
		}
	}
	return rules, nil
}

func (r SelectionRules) DefaultSelected() bool { return r.defaultSelected }

func (r SelectionRules) Mode() SelectionMode { return r.mode }

func (r SelectionRules) DirectorySelected(id catalog.DirectoryID, inherited bool) bool {
	return r.DirectorySelectedAt(id, "", inherited)
}

func (r SelectionRules) DirectorySelectedAt(id catalog.DirectoryID, path string, inherited bool) bool {
	if selected, overridden := r.directories[id]; overridden {
		return selected
	}
	if _, selected := r.pathTargetSet[path]; selected {
		return true
	}
	return inherited
}

func (r SelectionRules) FileSelected(id catalog.FileID, inherited bool) bool {
	return r.FileSelectedAt(id, "", inherited)
}

func (r SelectionRules) FileSelectedAt(id catalog.FileID, path string, inherited bool) bool {
	if selected, overridden := r.files[id]; overridden {
		return selected
	}
	if _, selected := r.pathTargetSet[path]; selected {
		return true
	}
	return inherited
}

func (r SelectionRules) selectedFileDecision(id catalog.FileID, path string) FileSelectionDecision {
	if selected, overridden := r.files[id]; overridden && selected {
		return FileSelectionNodeOverride
	}
	if _, selected := r.pathTargetSet[path]; selected {
		return FileSelectionCatalogPathTarget
	}
	return FileSelectionInherited
}

func (r SelectionRules) ShouldDiscoverDirectory(id catalog.DirectoryID, selected bool) bool {
	return r.ShouldDiscoverDirectoryAt(id, "", selected)
}

func (r SelectionRules) ShouldDiscoverDirectoryAt(id catalog.DirectoryID, path string, selected bool) bool {
	_ = id
	if selected {
		return true
	}
	if r.hasPathDescendant(path) {
		return true
	}
	// Opaque IDs cannot prove that caller-provided ancestry is complete. Treating
	// Ancestors as pruning authority would let one omitted parent silently hide an
	// explicitly selected descendant, so it remains advisory metadata only.
	return r.hasSelectedOverride
}

func (r SelectionRules) hasPathDescendant(path string) bool {
	if len(r.pathTargets) == 0 {
		return false
	}
	prefix := path
	if prefix != "" {
		prefix += "/"
	}
	index := sort.SearchStrings(r.pathTargets, prefix)
	return index < len(r.pathTargets) && strings.HasPrefix(r.pathTargets[index], prefix)
}

func (r SelectionRules) isPathTarget(path string) bool {
	_, selected := r.pathTargetSet[path]
	return selected
}

func (r SelectionRules) isSelectedDirectoryTarget(directory catalog.DirectoryID) bool {
	selected, targeted := r.directories[directory]
	return targeted && selected
}

func (r SelectionRules) isSelectedFileTarget(file catalog.FileID) bool {
	selected, targeted := r.files[file]
	return targeted && selected
}

func (r SelectionRules) selectedOpaqueTargetCount() int {
	count := 0
	for _, selected := range r.directories {
		if selected {
			count++
		}
	}
	for _, selected := range r.files {
		if selected {
			count++
		}
	}
	return count
}

// SelectionOmission names the listed directory that omitted source children on
// the way to a missing selection path, with how many children it omitted.
type SelectionOmission = ordinaryoutput.SelectionOmission

// missingPathOmissions attributes each missing path target to its nearest
// listed ancestor directory when that directory's generation omitted source
// children, because the sender may have skipped the target itself. listed holds
// the existing entries on the way to path targets; omitting maps the listed
// directories whose generation reported omissions to their omitted counts.
func missingPathOmissions(missing []string, listed map[string]struct{}, omitting map[string]uint64) map[string]SelectionOmission {
	var attributed map[string]SelectionOmission
	for _, target := range missing {
		for parent := parentCatalogPath(target); parent != ""; parent = parentCatalogPath(parent) {
			if count, found := omitting[parent]; found {
				if attributed == nil {
					attributed = make(map[string]SelectionOmission)
				}
				attributed[target] = SelectionOmission{Directory: parent, Count: count}
				break
			}
			if _, found := listed[parent]; found {
				break
			}
		}
	}
	return attributed
}

func parentCatalogPath(path string) string {
	index := strings.LastIndexByte(path, '/')
	if index < 0 {
		return ""
	}
	return path[:index]
}

// missingPathTargets returns nil rather than an empty slice when nothing is
// missing so JobResult.MissingSelectionPaths has one representation for "none".
func (r SelectionRules) missingPathTargets(matched map[string]struct{}) []string {
	var missing []string
	for _, target := range r.pathTargets {
		if _, found := matched[target]; !found {
			missing = append(missing, target)
		}
	}
	return missing
}

func (r SelectionRules) missingSelectedDirectoryTargets(
	matched map[catalog.DirectoryID]struct{},
) []catalog.DirectoryID {
	missing := make([]catalog.DirectoryID, 0)
	for target, selected := range r.directories {
		if _, found := matched[target]; selected && !found {
			missing = append(missing, target)
		}
	}
	sort.Slice(missing, func(left, right int) bool {
		return strings.Compare(string(missing[left].Bytes()), string(missing[right].Bytes())) < 0
	})
	return missing
}

func (r SelectionRules) missingSelectedFileTargets(matched map[catalog.FileID]struct{}) []catalog.FileID {
	missing := make([]catalog.FileID, 0)
	for target, selected := range r.files {
		if _, found := matched[target]; selected && !found {
			missing = append(missing, target)
		}
	}
	sort.Slice(missing, func(left, right int) bool {
		return strings.Compare(string(missing[left].Bytes()), string(missing[right].Bytes())) < 0
	})
	return missing
}

// missingTargetsError takes the already computed missing paths so the error
// text and JobResult.MissingSelectionPaths cannot disagree.
func (r SelectionRules) missingTargetsError(
	paths []string,
	matchedDirectories map[catalog.DirectoryID]struct{},
	matchedFiles map[catalog.FileID]struct{},
) error {
	directories := r.missingSelectedDirectoryTargets(matchedDirectories)
	files := r.missingSelectedFileTargets(matchedFiles)
	if len(paths) == 0 && len(directories) == 0 && len(files) == 0 {
		return nil
	}
	labels := make([]string, 0, len(paths)+len(directories)+len(files))
	for _, path := range paths {
		labels = append(labels, "path "+path)
	}
	for _, directory := range directories {
		labels = append(labels, fmt.Sprintf("directory %x", directory.Bytes()))
	}
	for _, file := range files {
		labels = append(labels, fmt.Sprintf("file %x", file.Bytes()))
	}
	return fmt.Errorf("%w: %s", ErrSelectionTargetMissing, strings.Join(labels, ", "))
}

func (r SelectionRules) HasSelection() bool { return r.hasSelection }

// Equal reports whether two valid selection rule sets express identical semantics.
func (r SelectionRules) Equal(other SelectionRules) bool {
	if !r.valid || !other.valid || r.mode != other.mode || r.defaultSelected != other.defaultSelected {
		return false
	}
	switch r.mode {
	case SelectionByCatalogPath:
		return slices.Equal(r.pathTargets, other.pathTargets)
	case SelectionByNodeID:
		return maps.Equal(r.directories, other.directories) && maps.Equal(r.files, other.files)
	default:
		return false
	}
}

// SinglePathTarget returns the sole canonical catalog path when the selection
// targets exactly one catalog path.
func (r SelectionRules) SinglePathTarget() (string, bool) {
	if !r.valid || r.mode != SelectionByCatalogPath || len(r.pathTargets) != 1 {
		return "", false
	}
	return r.pathTargets[0], true
}

func (r SelectionRules) requiresOpaqueSelectionSearch() bool {
	// Node IDs reveal no trustworthy ancestry. A selected override below an
	// unselected branch therefore requires authenticated search before that
	// branch can be granted output authority.
	return r.mode == SelectionByNodeID && r.hasSelectedOverride
}

func (r SelectionRules) validSnapshot() bool {
	if !r.valid {
		return false
	}
	switch r.mode {
	case SelectionByNodeID:
		return len(r.pathTargets) == 0 && len(r.pathTargetSet) == 0
	case SelectionByCatalogPath:
		return !r.defaultSelected && len(r.directories) == 0 && len(r.files) == 0 &&
			len(r.pathTargets) != 0 && !r.hasSelectedOverride
	default:
		return false
	}
}
