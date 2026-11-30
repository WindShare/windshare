package configjson

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const (
	maximumNameRunes = 64
	maximumPathBytes = 256
)

// RepeatedMemberDetail carries structured location and key metadata for
// ErrRepeatedMember without exposing any document values.
type RepeatedMemberDetail struct {
	Name            string
	First           string
	Location        string
	CaseInsensitive bool
}

// RepeatedMember extracts structured key/path metadata when err wraps ErrRepeatedMember.
func RepeatedMember(err error) (RepeatedMemberDetail, bool) {
	failure, ok := errors.AsType[*repeatedMemberError](err)
	if !ok {
		return RepeatedMemberDetail{}, false
	}
	var location string
	if len(failure.object) > 0 {
		location = failure.objectPath()
	}
	return RepeatedMemberDetail{
		Name:            truncateName(failure.name),
		First:           truncateName(failure.first),
		Location:        location,
		CaseInsensitive: failure.first != failure.name,
	}, true
}

type repeatedMemberError struct {
	name, first string
	object      []string // innermost first, populated while the scan unwinds
}

func (failure *repeatedMemberError) Error() string {
	message := fmt.Sprintf("member %s appears more than once in %s", quoteName(failure.name), failure.objectPath())
	if failure.first != failure.name {
		message += fmt.Sprintf(" (also written as %s; member names match case-insensitively)", quoteName(failure.first))
	}
	return message
}

func (failure *repeatedMemberError) Unwrap() error { return ErrRepeatedMember }

func (failure *repeatedMemberError) objectPath() string {
	if len(failure.object) == 0 {
		return "the top-level object"
	}
	var path strings.Builder
	for _, segment := range slices.Backward(failure.object) {
		if path.Len()+len(segment) > maximumPathBytes {
			path.WriteString("...")
			break
		}
		if path.Len() > 0 && !strings.HasPrefix(segment, "[") {
			path.WriteByte('.')
		}
		path.WriteString(segment)
	}
	return path.String()
}

// Quote arbitrary names instead of deriving a second schema just to format
// diagnostics. Limits apply to display only; comparison always uses full names.
func quoteName(name string) string {
	return strconv.QuoteToASCII(truncateName(name))
}

func truncateName(name string) string {
	count := 0
	for index := range name {
		if count == maximumNameRunes {
			return name[:index] + "..."
		}
		count++
	}
	return name
}

func memberPath(folded string) string {
	name := strings.ToLower(folded)
	for _, r := range name {
		if r != '_' && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return "[" + quoteName(name) + "]"
		}
	}
	if name == "" || len(name) > maximumNameRunes {
		return "[" + quoteName(name) + "]"
	}
	return name
}
