package relaymount

import (
	"testing"

	"github.com/windshare/windshare/core/networkendpoint"
)

func TestExplicitMountIsStableAndPreservesTheChosenTarget(t *testing.T) {
	const origin = "https://RELAY.example:0443"
	const query = "?route=a%2fb"
	for _, tc := range []struct{ raw, current, previous string }{
		{"/文件", "/文件", "/文件"},
		{"/文件%20夹", "/文件%20夹", "/文件%20夹"},
		{"/a%2fb", "/a%2fb", "/a%2fb"},
		{"/a|b^", "/a|b^", "/a|b^"},
		{"/é%2Fx", "/%C3%A9%2Fx", "/%C3%A9/x"},
		{"/é's", "/%C3%A9's", "/%C3%A9%27s"},
		{"/a{x}%41", "/a%7Bx%7D%41", "/a%7Bx%7DA"},
	} {
		raw := origin + tc.raw + query
		targets := Inspect(raw)
		if targets.Current != origin+tc.current+query || targets.Previous != origin+tc.previous+query ||
			targets.Ambiguous() != (tc.current != tc.previous) {
			t.Fatalf("incorrect mount interpretation for %q", tc.raw)
		}
		selected, err := networkendpoint.NormalizeRelay(raw)
		saved, savedErr := networkendpoint.NormalizeRelay(Explicit(raw))
		if err != nil || savedErr != nil || selected != saved || Inspect(Explicit(raw)).Ambiguous() || Inspect(targets.Previous).Ambiguous() {
			t.Fatalf("unstable mount for %q: %v, %v", tc.raw, err, savedErr)
		}
	}
}
