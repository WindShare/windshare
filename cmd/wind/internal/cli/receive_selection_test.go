package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestReceiveSelectionNamesDotAndEmptyComponentsInTypedTerms(t *testing.T) {
	const guidance = `; --only paths start with the shared file or folder name (<name>/...) and use a single "/" between names, without "." or ".." segments`
	for _, test := range []struct{ typed, problem string }{
		{"./tree/file.bin", `contains a "." component`},
		{"tree/./file.bin", `contains a "." component`},
		{".", `contains a "." component`},
		{"../escape", `contains a ".." component`},
		{"tree/../tree/file.bin", `contains a ".." component`},
		{"..", `contains a ".." component`},
		{"tree//file.bin", `contains an empty component (repeated "/")`},
		{"tree/file.bin//", `contains an empty component (repeated "/")`},
		// Only the first offending segment, left to right, is named.
		{"tree/./x//y", `contains a "." component`},
		{"tree//x/./y", `contains an empty component (repeated "/")`},
		{"./../tree", `contains a "." component`},
	} {
		_, err := normalizeReceiveSelection([]string{test.typed})
		want := fmt.Sprintf("--only %q: %s%s", test.typed, test.problem, guidance)
		if err == nil || err.Error() != want {
			t.Errorf("typed=%q\n got: %v\nwant: %s", test.typed, err, want)
		}
		if !errors.Is(err, catalog.ErrInvalidPath) {
			t.Fatalf("typed=%q lost the catalog cause: %v", test.typed, err)
		}
	}
}

func TestReceiveSelectionKeepsOtherCatalogDiagnostics(t *testing.T) {
	for typed, want := range map[string]string{
		"":           `--only "": invalid catalog path: empty, invalid UTF-8, or too long`,
		"/tree":      `--only "/tree": invalid catalog path: path must be relative and slash-separated`,
		"tree\\file": `--only "tree\\file": invalid catalog path: path must be relative and slash-separated`,
		"tree/a\tb":  `--only "tree/a\tb": invalid catalog path: component 1: invalid catalog name: unsupported control or format character U+0009`,
	} {
		_, err := normalizeReceiveSelection([]string{typed})
		if err == nil || err.Error() != want {
			t.Errorf("typed=%q\n got: %v\nwant: %s", typed, err, want)
		}
	}
	for _, typed := range []string{"tree/", "tree/.hidden", "tree/..data", "tree/file..bin"} {
		if _, err := normalizeReceiveSelection([]string{typed}); err != nil {
			t.Fatalf("typed=%q rejected: %v", typed, err)
		}
	}
}

// A dot or empty segment must not hide catalog's more important diagnosis:
// the hint is used only when removing those segments would make the path
// valid. Each input below keeps catalog's wording verbatim.
func TestReceiveSelectionKeepsCatalogDiagnosisOnMixedInputs(t *testing.T) {
	deep := func(levels int, prefix, suffix string) string {
		return prefix + strings.Repeat("a/", levels-1) + "a" + suffix
	}
	for _, typed := range []string{
		`src\a//b`,
		`src\x/./a`,
		"src/\xff//a",
		"src/a\tb/./c",
		"src/a\tb//c",
		"//src",
		"/./src",
		"./" + strings.Repeat("a", catalog.MaxPathBytes),
		deep(catalog.MaxPathDepth+45, "./", ""),
		deep(catalog.MaxPathDepth+44, "", "//"),
		"tree/" + strings.Repeat("n", catalog.MaxNameBytes+1) + "/./x",
		"tree/../" + strings.Repeat("n", catalog.MaxNameBytes+1),
	} {
		_, err := normalizeReceiveSelection([]string{typed})
		_, catalogErr := catalog.CanonicalPath(strings.TrimSuffix(typed, "/"))
		if err == nil || catalogErr == nil {
			t.Fatalf("typed=%.40q accepted: err=%v catalog=%v", typed, err, catalogErr)
		}
		if want := fmt.Sprintf("--only %q: %v", typed, catalogErr); err.Error() != want {
			t.Errorf("typed=%.40q\n got: %.200s\nwant: %.200s", typed, err, want)
		}
		if strings.Contains(err.Error(), "contains a") || strings.Contains(err.Error(), "empty component") {
			t.Errorf("typed=%.40q hid the catalog diagnosis: %.200s", typed, err)
		}
	}
}
