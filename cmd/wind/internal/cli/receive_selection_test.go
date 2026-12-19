package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestReceiveSelectionFormatsStructuredPathDiagnostics(t *testing.T) {
	const (
		baseHint     = selectionPathHint
		dotHint      = selectionPathHint + ` without "." or ".." segments`
		repeatedHint = selectionPathHint + ` using a single "/" between names`
	)
	for _, test := range []struct {
		typed      string
		wantSuffix string
		wantReason catalog.InvalidPathReason
		wantDeep   bool
	}{
		{"", `path cannot be empty; ` + baseHint, catalog.InvalidPathEmpty, false},
		{"/", `must not start with "/"; ` + baseHint, catalog.InvalidPathLeadingSlash, false},
		{"//", `must not start with "/"; ` + baseHint, catalog.InvalidPathLeadingSlash, false},
		{"/tree", `must not start with "/"; ` + baseHint, catalog.InvalidPathLeadingSlash, false},
		{"//src", `must not start with "/"; ` + baseHint, catalog.InvalidPathLeadingSlash, false},
		{"/./src", `must not start with "/"; ` + baseHint, catalog.InvalidPathLeadingSlash, false},
		{`tree\file`, `must use "/" instead of "\"; ` + baseHint, catalog.InvalidPathBackslash, false},
		{`.\src\a.txt`, `must use "/" instead of "\"; ` + baseHint, catalog.InvalidPathBackslash, false},
		{"./tree/file.bin", `contains a "." segment; ` + dotHint, catalog.InvalidPathCurrentDir, false},
		{"tree/./file.bin", `contains a "." segment; ` + dotHint, catalog.InvalidPathCurrentDir, false},
		{".", `contains a "." segment; ` + dotHint, catalog.InvalidPathCurrentDir, false},
		{"./", `contains a "." segment; ` + dotHint, catalog.InvalidPathCurrentDir, false},
		{".//", `contains a "." segment; ` + dotHint, catalog.InvalidPathCurrentDir, false},
		{"../escape", `contains a ".." segment; ` + dotHint, catalog.InvalidPathParentDir, false},
		{"tree/../tree/file.bin", `contains a ".." segment; ` + dotHint, catalog.InvalidPathParentDir, false},
		{"..", `contains a ".." segment; ` + dotHint, catalog.InvalidPathParentDir, false},
		{"../", `contains a ".." segment; ` + dotHint, catalog.InvalidPathParentDir, false},
		{"tree//file.bin", `contains an empty segment (repeated "/"); ` + repeatedHint, catalog.InvalidPathEmptyComponent, false},
		{"tree/file.bin//", `contains an empty segment (repeated "/"); ` + repeatedHint, catalog.InvalidPathTrailingSlash, false},
		{"tree/file.bin///", `contains an empty segment (repeated "/"); ` + repeatedHint, catalog.InvalidPathEmptyComponent, false},
		// Structural typos at MaxPathDepth or repeated slashes must not be reported as excessive depth.
		{"./" + strings.Repeat("a/", catalog.MaxPathDepth-1) + "a", `contains a "." segment; ` + dotHint, catalog.InvalidPathCurrentDir, false},
		{strings.Repeat("a/", catalog.MaxPathDepth-1) + "a///", `contains an empty segment (repeated "/"); ` + repeatedHint, catalog.InvalidPathEmptyComponent, false},
		{"a" + strings.Repeat("/", catalog.MaxPathDepth+1), `contains an empty segment (repeated "/"); ` + repeatedHint, catalog.InvalidPathEmptyComponent, false},
		// Only the first structural segment violation, left to right, is named.
		{"tree/./x//y", `contains a "." segment; ` + dotHint, catalog.InvalidPathCurrentDir, false},
		{"tree//x/./y", `contains an empty segment (repeated "/"); ` + repeatedHint, catalog.InvalidPathEmptyComponent, false},
		{"./../tree", `contains a "." segment; ` + dotHint, catalog.InvalidPathCurrentDir, false},
		{"src/\xff/a", `must be valid UTF-8`, catalog.InvalidPathInvalidUTF8, false},
		{"tree/a\tb", `contains an unsupported control or format character U+0009`, catalog.InvalidPathInvalidName, false},
		{"tree/" + strings.Repeat("n", catalog.MaxNameBytes+1), fmt.Sprintf("segment is %d UTF-8 bytes; limit is %d", catalog.MaxNameBytes+1, catalog.MaxNameBytes), catalog.InvalidPathInvalidName, false},
		{"a" + strings.Repeat("/a", catalog.MaxPathDepth), fmt.Sprintf("path has %d segments; limit is %d", catalog.MaxPathDepth+1, catalog.MaxPathDepth), catalog.InvalidPathTooDeep, true},
	} {
		_, err := normalizeReceiveSelection([]string{test.typed})
		if err == nil {
			t.Fatalf("typed=%q unexpectedly accepted", test.typed)
		}
		if !errors.Is(err, catalog.ErrInvalidPath) {
			t.Fatalf("typed=%q lost catalog.ErrInvalidPath cause: %v", test.typed, err)
		}
		if test.wantDeep && !errors.Is(err, catalog.ErrPathTooDeep) {
			t.Fatalf("typed=%q lost catalog.ErrPathTooDeep cause: %v", test.typed, err)
		}
		pathErr, ok := errors.AsType[*catalog.InvalidPathError](err)
		if !ok || pathErr.Reason != test.wantReason {
			t.Fatalf("typed=%q reason=%v (ok=%v), want %v (err=%v)", test.typed, pathErr, ok, test.wantReason, err)
		}
		want := fmt.Sprintf("--only %q: %s", test.typed, test.wantSuffix)
		if err.Error() != want {
			t.Errorf("typed=%q\n got: %s\nwant: %s", test.typed, err.Error(), want)
		}
	}
	for _, typed := range []string{"tree/", "tree/.hidden", "tree/..data", "tree/file..bin"} {
		if _, err := normalizeReceiveSelection([]string{typed}); err != nil {
			t.Fatalf("typed=%q rejected: %v", typed, err)
		}
	}
}

// Harder path and name violations (backslash, invalid UTF-8, control characters,
// length, and depth) must take precedence over "." / ".." / repeated "/" segments
// regardless of segment order.
func TestReceiveSelectionPrioritizesHarderViolationsOnMixedInputs(t *testing.T) {
	deep := func(levels int, prefix, suffix string) string {
		return prefix + strings.Repeat("a/", levels-1) + "a" + suffix
	}
	// Construct a path of MaxPathBytes+1 bytes starting with "../" where every
	// individual segment fits within MaxNameBytes.
	const segmentBytes = 4000
	overLongWithParent := "../" + strings.Repeat(strings.Repeat("a", segmentBytes)+"/", 8) +
		strings.Repeat("a", catalog.MaxPathBytes+1-len("../")-8*(segmentBytes+1))

	for _, test := range []struct {
		name       string
		typed      string
		wantReason catalog.InvalidPathReason
		wantText   string
	}{
		{"backslash with repeated slash", `src\a//b`, catalog.InvalidPathBackslash, `must use "/" instead of "\"`},
		{"backslash with dot", `src\x/./a`, catalog.InvalidPathBackslash, `must use "/" instead of "\"`},
		{"invalid UTF-8 with repeated slash", "src/\xff//a", catalog.InvalidPathInvalidUTF8, "must be valid UTF-8"},
		{"control char before dot", "src/a\tb/./c", catalog.InvalidPathInvalidName, "U+0009"},
		{"control char before repeated slash", "src/a\tb//c", catalog.InvalidPathInvalidName, "U+0009"},
		{"dot before control char", "src/./a\tb", catalog.InvalidPathInvalidName, "U+0009"},
		{"repeated slash before control char", "src//a\tb", catalog.InvalidPathInvalidName, "U+0009"},
		{"control char before trailing repeated slash", "src/a\tb//", catalog.InvalidPathInvalidName, "U+0009"},
		{"too long path with dot", "./" + strings.Repeat("a", catalog.MaxPathBytes), catalog.InvalidPathTooLong, fmt.Sprintf("limit is %d", catalog.MaxPathBytes)},
		{"too long path at exact boundary with parent", overLongWithParent, catalog.InvalidPathTooLong, fmt.Sprintf("%d UTF-8 bytes; limit is %d", catalog.MaxPathBytes+1, catalog.MaxPathBytes)},
		{"too deep with dot", deep(catalog.MaxPathDepth+1, "./", ""), catalog.InvalidPathTooDeep, fmt.Sprintf("%d segments; limit is %d", catalog.MaxPathDepth+1, catalog.MaxPathDepth)},
		{"too deep with trailing repeated slash", deep(catalog.MaxPathDepth+1, "", "//"), catalog.InvalidPathTooDeep, fmt.Sprintf("%d segments; limit is %d", catalog.MaxPathDepth+1, catalog.MaxPathDepth)},
		{"too deep with triple trailing slash", deep(catalog.MaxPathDepth+1, "", "///"), catalog.InvalidPathTooDeep, fmt.Sprintf("%d segments; limit is %d", catalog.MaxPathDepth+1, catalog.MaxPathDepth)},
		{"control char at max depth with dot", deep(catalog.MaxPathDepth, "./", "\t"), catalog.InvalidPathInvalidName, "U+0009"},
		{"too long segment before dot", "tree/" + strings.Repeat("n", catalog.MaxNameBytes+1) + "/./x", catalog.InvalidPathInvalidName, fmt.Sprintf("%d UTF-8 bytes; limit is %d", catalog.MaxNameBytes+1, catalog.MaxNameBytes)},
		{"parent before too long segment", "tree/../" + strings.Repeat("n", catalog.MaxNameBytes+1), catalog.InvalidPathInvalidName, fmt.Sprintf("%d UTF-8 bytes; limit is %d", catalog.MaxNameBytes+1, catalog.MaxNameBytes)},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := normalizeReceiveSelection([]string{test.typed})
			if err == nil {
				t.Fatalf("typed=%.40q unexpectedly accepted", test.typed)
			}
			pathErr, ok := errors.AsType[*catalog.InvalidPathError](err)
			if !ok || pathErr.Reason != test.wantReason {
				t.Fatalf("reason=%v (ok=%v), want %v (err=%.200s)", pathErr, ok, test.wantReason, err)
			}
			if !strings.Contains(err.Error(), test.wantText) {
				t.Fatalf("got %.200s, want substring %q", err.Error(), test.wantText)
			}
			if strings.Contains(err.Error(), `contains a "."`) ||
				strings.Contains(err.Error(), `contains a ".."`) ||
				strings.Contains(err.Error(), `contains an empty segment`) {
				t.Fatalf("dot/empty wording hid the harder violation: %.200s", err.Error())
			}
		})
	}
}
