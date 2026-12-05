package catalog

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

const expectedPathPolicyUnicodeVersion = "15.0.0"

type pathPolicyVector struct {
	Version int                    `json:"version"`
	Kind    string                 `json:"kind"`
	Cases   []pathPolicyVectorCase `json:"cases"`
}

type pathPolicyVectorCase struct {
	Name                 string      `json:"name"`
	PolicyVersion        string      `json:"policyVersion"`
	UnicodeVersion       string      `json:"unicodeVersion"`
	RejectedFormatRanges [][2]string `json:"rejectedFormatRanges"`
	Input                string      `json:"input"`
	Expected             string      `json:"expected"`
	Canonical            string      `json:"canonical"`
	CollisionKey         string      `json:"collisionKey"`
	CollisionGroup       string      `json:"collisionGroup"`
}

func TestSharedPathPolicyVector(t *testing.T) {
	encoded, err := os.ReadFile(filepath.Join("..", "testvectors", "path-policy.json"))
	if err != nil {
		t.Fatalf("load shared path-policy vector: %v", err)
	}
	var vector pathPolicyVector
	if err := json.Unmarshal(encoded, &vector); err != nil {
		t.Fatalf("decode shared path-policy vector: %v", err)
	}
	if vector.Version != 1 || vector.Kind != "path-policy" {
		t.Fatalf("unexpected vector envelope version=%d kind=%q", vector.Version, vector.Kind)
	}

	collisionGroups := make(map[string]string)
	collisionCounts := make(map[string]int)
	checkedFormatRanges := false
	for _, testCase := range vector.Cases {
		t.Run(testCase.Name, func(t *testing.T) {
			if testCase.PolicyVersion != "" {
				if testCase.PolicyVersion != PathPolicy || testCase.UnicodeVersion != expectedPathPolicyUnicodeVersion {
					t.Fatalf("path policy identity = %q/%q", testCase.PolicyVersion, testCase.UnicodeVersion)
				}
				return
			}
			if len(testCase.RejectedFormatRanges) > 0 {
				checkedFormatRanges = true
				verifyRejectedFormatRanges(t, testCase.RejectedFormatRanges)
				return
			}

			canonical, err := CanonicalPath(testCase.Input)
			switch testCase.Expected {
			case "valid":
				if err != nil {
					t.Fatalf("CanonicalPath(%q): %v", testCase.Input, err)
				}
				if canonical != testCase.Canonical {
					t.Fatalf("canonical path = %q, want %q", canonical, testCase.Canonical)
				}
				collisionKey := siblingCollisionKey(canonical)
				if collisionKey != testCase.CollisionKey {
					t.Fatalf("collision key = %q, want %q", collisionKey, testCase.CollisionKey)
				}
				if testCase.CollisionGroup != "" {
					if previous, exists := collisionGroups[testCase.CollisionGroup]; exists && previous != collisionKey {
						t.Fatalf("collision group %q has keys %q and %q", testCase.CollisionGroup, previous, collisionKey)
					}
					collisionGroups[testCase.CollisionGroup] = collisionKey
					collisionCounts[testCase.CollisionGroup]++
				}
			case "invalid-path":
				if !errors.Is(err, ErrInvalidPath) {
					t.Fatalf("CanonicalPath(%q) error = %v", testCase.Input, err)
				}
			default:
				t.Fatalf("unsupported path-policy expectation %q", testCase.Expected)
			}
		})
	}
	if !checkedFormatRanges {
		t.Fatal("path-policy vector is missing rejected-format-ranges case")
	}
	for group, count := range collisionCounts {
		if count < 2 {
			t.Errorf("collision group %q contains only %d case", group, count)
		}
	}
}

func verifyRejectedFormatRanges(t *testing.T, rawRanges [][2]string) {
	t.Helper()
	type scalarRange struct{ first, last rune }
	ranges := make([]scalarRange, 0, len(rawRanges))
	for _, pair := range rawRanges {
		first := parseVectorScalar(t, pair[0])
		last := parseVectorScalar(t, pair[1])
		if first > last {
			t.Fatalf("inverted rejected format range %q..%q", pair[0], pair[1])
		}
		ranges = append(ranges, scalarRange{first: first, last: last})
	}
	inRanges := func(scalar rune) bool {
		for _, r := range ranges {
			if scalar >= r.first && scalar <= r.last {
				return true
			}
		}
		return false
	}
	for scalar := rune(0); scalar <= utf8.MaxRune; scalar++ {
		if scalar >= 0xd800 && scalar <= 0xdfff {
			continue
		}
		isControl := scalar <= 0x1f || (scalar >= 0x7f && scalar <= 0x9f)
		want := isControl || inRanges(scalar)
		if got := IsRejectedControlOrFormat(scalar); got != want {
			t.Fatalf("IsRejectedControlOrFormat(%U) = %v, want %v", scalar, got, want)
		}
	}
}

func parseVectorScalar(t *testing.T, raw string) rune {
	t.Helper()
	hex, ok := strings.CutPrefix(raw, "U+")
	if !ok || hex == "" {
		t.Fatalf("invalid scalar notation %q", raw)
	}
	value, err := strconv.ParseUint(hex, 16, 32)
	if err != nil || value > utf8.MaxRune {
		t.Fatalf("parse scalar %q: %v", raw, err)
	}
	return rune(value)
}
