package receivecontract

import (
	"io/fs"
	"strings"
)

type ReviewKind string

const (
	ReviewTemporaryFile   ReviewKind = "temporary_file"
	ReviewDestinationFile ReviewKind = "destination_file"
	ReviewDirectory       ReviewKind = "directory"
)

// ReviewTarget is a location for inspection only. Path is relative to the
// original download directory, which a single-file task can refer to as ".".
type ReviewTarget struct {
	Kind ReviewKind `json:"kind"`
	Path string     `json:"path"`
}

func (t ReviewTarget) Valid() bool {
	if !fs.ValidPath(t.Path) || strings.ContainsAny(t.Path, "\\:\x00") {
		return false
	}
	switch t.Kind {
	case ReviewTemporaryFile, ReviewDestinationFile:
		return t.Path != "."
	case ReviewDirectory:
		return true
	default:
		return false
	}
}
