package e2e

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/windshare/windshare/internal/testoutputroot"
	"github.com/windshare/windshare/internal/testprocess"
)

func TestLongV2ProcessPickup(t *testing.T) {
	requireV2ProcessScenario(t)
	scenario := startV2Scenario(t, "v2-cli-pickup")
	binaries := loadE2EBinaries(t)
	relay := startV2Relay(t, scenario)
	frontend := "http://" + relay.address
	const name = "picked-up.txt"
	payload := []byte("CLI pickup\n")
	source := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(source, payload, 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"--code", "--reusable-code"} {
		share := startV2Process(t, scenario, v2ShareCommandComponent, binaries.wind,
			"share", source, "--configured-relays-only", "--relay", relay.baseURL, "--front-url", frontend, mode)
		link := waitV2Match(t, share, regexp.MustCompile(`(?m)^Link: (\S+)$`), share.stdout)
		display := waitV2Match(t, share, regexp.MustCompile(`(?m)^Pickup code: (\d{3} \d{3} \d{3})$`), share.stdout)
		code := strings.ReplaceAll(display, " ", "")
		secrets := append(v2CapabilityForbiddenValues(link), display, code)
		// Independent processes must be able to redeem a reusable code concurrently.
		count := 1
		if mode == "--reusable-code" {
			count = 2
		}
		outputs := make([]string, count)
		receivers := make([]*v2Process, count)
		for i := range receivers {
			outputs[i] = testoutputroot.New(t).RootPath
			get := startTracedV2Process(t, scenario, v2GetCommandComponent, binaries.wind,
				"get", "--code", code, "--front-url", frontend, "--connectivity", "relay-only", "-o", outputs[i])
			get.forbidStderr(secrets...)
			get.forbidUserTrace(secrets...)
			receivers[i] = get
		}
		for i, get := range receivers {
			if err := get.wait(t); err != nil {
				t.Fatalf("%s receiver %d: %v %s", mode, i, err, get.stderr.diagnosticString())
			}
			assertV2File(t, filepath.Join(outputs[i], name), payload)
		}
		if mode == "--code" {
			again := startTracedV2Process(t, scenario, v2GetCommandComponent, binaries.wind,
				"get", "--front-url", frontend, "--code", display, "-o", testoutputroot.New(t).RootPath)
			again.forbidStderr(secrets...)
			again.forbidUserTrace(secrets...)
			result, err := again.waitResultWithin(t, v2ProcessTimeout)
			if err := testprocess.RequireClean(result, err); err != nil || *result.ExitCode != v2UsageExitCode {
				t.Fatalf("one-time code was not rejected as consumed: %v %s", err, again.stderr.diagnosticString())
			}
		}
		share.stop(t)
	}
	relay.stop(t)
	scenario.requireSuccess(t)
}
