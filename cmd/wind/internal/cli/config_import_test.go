package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestConfigImportFeedsOrdinaryShareWithoutStartingAnEngine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(relayconfig.ConfigFileEnvironment, path)
	var stdout, stderr bytes.Buffer
	app := &App{
		Stdin:  strings.NewReader(`{"active_relays":["https://private.example"],"profiles":[{"url":"https://private.example","access_key":"private-import-canary"}]}`),
		Stdout: &stdout, Stderr: &stderr,
		saveShareConfig: relayconfig.Replace, loadShareConfig: relayconfig.Load,
	}
	t.Cleanup(app.closeTerminalOutput)
	if code := app.Run(context.Background(), []string{"config", "import", "-", "--front-url", "https://private.example"}); code != ExitOK {
		t.Fatal("import failed:", code, stderr.String())
	}
	if app.application != nil {
		t.Fatal("local configuration import constructed a transfer engine")
	}
	if stdout.Len() != 0 || strings.Contains(stderr.String(), "private-import-canary") {
		t.Fatal("import leaked configuration or wrote to the capability stream")
	}
	expected := []relayprofile.Candidate{{PublicURL: "https://private.example", AccessKey: "private-import-canary"}}
	request, outcome := app.parseShareRequest([]string{"root"})
	if outcome != requestParseReady || !reflect.DeepEqual(request.relayIntent.Candidates(), expected) || request.link.frontURL != "https://private.example" {
		t.Fatal("ordinary share did not use the imported complete candidate set")
	}
	capability := testShareCapability(t)
	capability.Relays = []string{request.relayIntent.Candidates()[0].PublicURL}
	payload, err := buildShareCapabilityPayload(capability, request.link)
	if err != nil {
		t.Fatal(err)
	}
	linkText := strings.TrimSpace(strings.TrimPrefix(string(payload), "Link: "))
	page, err := url.Parse(linkText)
	if err != nil || page.Scheme != "https" || page.Host != "private.example" || page.RawQuery != "" {
		t.Fatal("imported same-origin deployment did not produce a clean public link")
	}
	parsed, err := link.Parse(linkText)
	if err != nil || !reflect.DeepEqual(parsed, capability) {
		t.Fatal("omitting the relay hint changed the receiver's capability")
	}
	// Reading and replacing the saved file itself must work on Windows too.
	if code := app.Run(context.Background(), []string{"config", "import", path}); code != ExitOK {
		t.Fatal("re-import of the saved file failed:", code)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	app.Stdin = strings.NewReader(`{"active_relays":["https://private.example"],"profiles":[]}`)
	if code := app.Run(context.Background(), []string{"config", "import", "-"}); code != ExitUsage {
		t.Fatal("invalid import did not return a usage error")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("invalid import changed the saved selection:", err)
	}
}

func TestConfigImportAuthorizesExplicitPathWithSameKey(t *testing.T) {
	dir := t.TempDir()
	savedPath := filepath.Join(dir, "config.json")
	t.Setenv(relayconfig.ConfigFileEnvironment, savedPath)
	const document = `{"profiles":[{"url":%[1]q,"access_key":"same-key"}],"active_relays":[%[1]q],"configured_relays_only":true}`
	const ambiguous = "https://relay.example/é%2Fx?route=private-route"
	const explicit = "https://relay.example/%C3%A9%2Fx?route=private-route"
	source := filepath.Join(dir, "import.json")
	if err := os.WriteFile(source, []byte(fmt.Sprintf(document, ambiguous)), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	app := &App{
		Stdout: &stdout, Stderr: &stderr, Stdin: strings.NewReader(fmt.Sprintf(document, explicit)),
		saveShareConfig: relayconfig.Replace, loadShareConfig: relayconfig.Load,
	}
	t.Cleanup(app.closeTerminalOutput)
	runImport := func(input string) string {
		t.Helper()
		stderr.Reset()
		if code := app.Run(t.Context(), []string{"config", "import", input}); code != ExitOK {
			t.Fatal("import failed", code)
		}
		output := stderr.String()
		if strings.Contains(output, "private-route") || strings.Contains(output, "same-key") || stdout.Len() != 0 {
			t.Fatal("import exposed private data or wrote to the capability stream")
		}
		return output
	}
	if !strings.Contains(runImport(source), "active_relays[0]") {
		t.Fatal("ambiguous file import did not report the skipped selection")
	}
	if strings.Contains(runImport(savedPath), "relay list") {
		t.Fatal("reimporting the saved profile reported an already removed selection")
	}
	saved, err := relayconfig.Load()
	if err != nil || !saved.ConfiguredOnly || len(saved.ActiveRelays) != 0 || len(saved.Profiles) != 1 ||
		saved.Profiles[0].PublicURL != ambiguous || saved.Profiles[0].AccessKey != "same-key" {
		t.Fatal("ambiguous import must keep the original profile disabled", err)
	}
	// An override alone cannot grant the same authority as a complete import.
	if _, outcome := app.parseShareRequest([]string{"root", "--relay", explicit}); outcome != requestParseUsageFailure {
		t.Fatal("corrected override reused an ambiguous saved credential")
	}
	if strings.Contains(runImport("-"), "relay list") {
		t.Fatal("corrected import warned about the previous selection")
	}
	request, outcome := app.parseShareRequest([]string{"root"})
	want := []relayprofile.Candidate{{PublicURL: explicit, AccessKey: "same-key"}}
	if outcome != requestParseReady || request.relayIntent.Mode() != relayprofile.ConfiguredOnly || !reflect.DeepEqual(request.relayIntent.Candidates(), want) {
		t.Fatal("explicit re-import did not authorize the intended relay with the supplied key")
	}
}

func TestConfigImportMapsStorageFailure(t *testing.T) {
	app := testApp(`{"active_relays":["https://relay.example"],"profiles":[{"url":"https://relay.example"}]}`)
	app.saveShareConfig = func(relayconfig.Config) error { return os.ErrPermission }
	t.Cleanup(app.closeTerminalOutput)
	if code := app.Run(context.Background(), []string{"config", "import", "-"}); code != ExitFailure {
		t.Fatal("storage error did not fail the command:", code)
	}
}
