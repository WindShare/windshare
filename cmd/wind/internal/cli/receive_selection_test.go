package cli

import (
	"errors"
	"fmt"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestReceiveSelectionNamesDotAndEmptyComponentsInTypedTerms(t *testing.T) {
	const guidance = `; --only paths start with the shared file or folder name (<name>/...) and use a single "/" between names, without "." or ".."`
	for _, test := range []struct{ typed, problem string }{
		{"./tree/file.bin", `contains a "." component`},
		{"tree/./file.bin", `contains a "." component`},
		{".", `contains a "." component`},
		{"../escape", `contains a ".." component`},
		{"tree/../tree/file.bin", `contains a ".." component`},
		{"..", `contains a ".." component`},
		{"tree//file.bin", `contains an empty component (repeated "/")`},
		{"tree/file.bin//", `contains an empty component (repeated "/")`},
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
