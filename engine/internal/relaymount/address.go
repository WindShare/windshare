// Package relaymount distinguishes a new address from the possible targets
// of a saved address written before the native dialer preserved path escapes.
package relaymount

import "github.com/windshare/windshare/core/networkendpoint"

type Targets struct {
	Current  string
	Previous string
}

func (t Targets) Ambiguous() bool { return t.Current != t.Previous }

// Inspect preserves readable paths when using a different spelling would
// only make the settings harder to recognize. Neither spelling proves consent.
func Inspect(address string) Targets {
	paths := networkendpoint.RelayBasePaths(address)
	if paths.Wire == paths.NetURL {
		return Targets{Current: address, Previous: address}
	}
	return Targets{Current: paths.Wire, Previous: paths.NetURL}
}

// Explicit binds a freshly chosen target before it crosses a storage boundary.
func Explicit(address string) string { return Inspect(address).Current }
