package relayconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine/relayprofile"
)

const (
	normalA       = "https://a.example"
	normalB       = "https://b.example"
	uncertain     = "https://private.example/é%2Fx?route=private-query"
	originalMount = "https://private.example/%C3%A9/x?route=private-query"
	newMount      = "https://private.example/%C3%A9%2Fx?route=private-query"
)

func mixedDocument(active ...string) document {
	return document{Profiles: []savedRelay{
		{URL: normalA, AccessKey: "key-a"},
		{URL: uncertain, AccessKey: "private-key", Role: relayprofile.Owner, Node: relayprofile.NodeIdentity{Platform: "native", NodeKey: "private-node"}, ConsoleURL: "https://console.example", OfferedFrontend: "https://web.example", ManagedTurn: true},
		{URL: normalB, AccessKey: "key-b"},
	}, ActiveRelays: active, ConfiguredOnly: true}
}

func readMixed(t *testing.T, d document) Config {
	t.Helper()
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPendingMountCannotBlockOrSupplyAnotherShare(t *testing.T) {
	for _, d := range []document{mixedDocument(normalB, normalA), mixedDocument(normalB, uncertain, normalA)} {
		c := readMixed(t, d)
		intent, err := ShareIntent(c, nil)
		if err != nil || intent.Mode() != relayprofile.ConfiguredOnly || intent.CommunityAllowed() {
			t.Fatal("policy changed", err)
		}
		got := intent.Candidates()
		if len(got) != 2 || got[0].AccessKey != "key-b" || got[1].AccessKey != "key-a" || c.ProfileNumber(normalB) != 3 {
			t.Fatal("healthy relay order or credentials changed")
		}
		override, err := ShareIntent(c, []string{normalA})
		if err != nil || override.Mode() != relayprofile.Explicit || len(override.Candidates()) != 1 || override.Candidates()[0].AccessKey != "key-a" {
			t.Fatal("explicit selection failed", err)
		}
		for _, addr := range []string{uncertain, originalMount, newMount} {
			if _, err := ShareIntent(c, []string{addr}); !errors.Is(err, ErrConfig) {
				t.Fatal("unconfirmed mount became a candidate")
			}
		}
		snapshot, err := json.Marshal(c.Preferences(""))
		if err != nil || bytes.Contains(snapshot, []byte("private-query")) || bytes.Contains(snapshot, []byte("private-key")) {
			t.Fatal("repair leaked routing data or credentials")
		}
		if len(c.OwnedNative()) != 0 || !c.HasNativeOwner() || !EvaluateEligibility(Eligibility{Disabled: map[string]bool{"private-node": true}}, c, nil).Paused {
			t.Fatal("pausing a relay changed community eligibility or allowed probes")
		}
	}
}

func TestPendingMountPreservesScopeWithoutUsablePrivateRelay(t *testing.T) {
	c := readMixed(t, mixedDocument(uncertain))
	_, err := ShareIntent(c, nil)
	failure, ok := DescribeError(err)
	if !ok || !errors.Is(err, relayprofile.ErrCandidatesRequired) || failure.Detail().Reason != ReasonAmbiguousRelayMount {
		t.Fatal("expected actionable repair error", err)
	}
	intent, err := ShareIntent(c, []string{normalB})
	if err != nil || intent.Mode() != relayprofile.Explicit || len(intent.Candidates()) != 1 {
		t.Fatal("explicit override lost", err)
	}
	c.ConfiguredOnly = false
	off := false
	c.CommunityNodes = &off
	intent, err = ShareIntent(c, nil)
	if err != nil || intent.Mode() != relayprofile.Planned || intent.ReservedSlots() != 1 || intent.CommunityAllowed() || len(intent.Candidates()) != 0 {
		t.Fatal("automatic policy changed", err)
	}
}

func TestUnrelatedEditPreservesPendingRecordAndSelection(t *testing.T) {
	d := mixedDocument(normalB, uncertain, normalA)
	store := FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	data, _ := json.Marshal(d)
	if err := os.WriteFile(store.Path, data, privateFileMode); err != nil {
		t.Fatal(err)
	}
	edited, err := store.Update(t.Context(), func(c *Config) error {
		c.FrontURL = "https://custom.example"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d.FrontURL = edited.FrontURL
	got, err := store.Load()
	if err != nil || !reflect.DeepEqual(got.document(), d) || got.SettingsRevision() != edited.SettingsRevision() {
		t.Fatal("unrelated edit altered persisted mounts", err)
	}
	if err := got.SetEnabled(normalB, false); err != nil {
		t.Fatal(err)
	}
	if err := got.RemoveRelay(normalA); err != nil {
		t.Fatal(err)
	}
	if got.ProfileNumber(normalB) != 2 || !slices.Equal(got.document().ActiveRelays, []string{uncertain}) {
		t.Fatal("removal displaced a pending record")
	}
	ref := got.MountRepairs()[0].Reference
	if err := got.confirmPrevious(ref); err != nil {
		t.Fatal(err)
	}
	restored, err := SelectRelays(got, nil)
	if err != nil || len(restored) != 1 || restored[0].AccessKey != "private-key" || restored[0].PublicURL != originalMount || !restored[0].ManagedTurn {
		t.Fatal("original binding lost", err)
	}
	if _, err := got.ReplaceIdentity(got.CredentialProfile(newMount, "other")); err != nil {
		t.Fatal(err)
	}
}

func TestPendingMountRepairRequiresCurrentRecord(t *testing.T) {
	d := mixedDocument(normalA)
	ref := readMixed(t, d).MountRepairs()[0].Reference
	d.Profiles[1].AccessKey = "changed"
	c := readMixed(t, d)
	if err := c.confirmPrevious(ref); !errors.Is(err, ErrInvalidPreference) {
		t.Fatal("stale confirmation accepted")
	}
	if err := c.RemoveRelay(ref); !errors.Is(err, ErrInvalidPreference) {
		t.Fatal("stale deletion accepted")
	}
	if err := c.confirmPrevious(c.MountRepairs()[0].Reference); err != nil || !slices.Equal(c.ActiveRelays, []string{normalA}) {
		t.Fatal("disabled mount became active", err)
	}
	c = readMixed(t, mixedDocument(uncertain, normalA))
	if err := c.RemoveRelay(uncertain); !errors.Is(err, errRemovalNeedsReference) || len(c.MountRepairs()) != 1 {
		t.Fatal("an address alone removed a pending credential", err)
	}
	if err := c.RemoveRelay(c.MountRepairs()[0].Reference); err != nil || len(c.MountRepairs()) != 0 || c.ProfileCount() != 2 || c.ReservedSlots() != 0 {
		t.Fatal("pending removal failed", err)
	}
	data, err := Encode(c)
	if err != nil || strings.Contains(string(data), "private-key") {
		t.Fatal("removed credential survived")
	}
}

func TestRemovalCannotSwitchBetweenSavedAndPausedRelays(t *testing.T) {
	for _, raw := range []string{uncertain, "https://private.example/é%2Fx"} {
		explicit := strings.Replace(raw, "é", "%C3%A9", 1)
		d := mixedDocument(normalB, raw, normalA)
		d.Profiles[1].URL = raw
		original := readMixed(t, d)
		ref := original.MountRepairs()[0].Reference
		updated, err := original.ReplaceIdentity(original.CredentialProfile(raw, "fresh"))
		if err != nil {
			t.Fatal(err)
		}
		c := readMixed(t, updated.document())
		for _, enable := range []bool{false, true} {
			if err := c.SetEnabled(raw, enable); err != nil || (c.enabledIndex(explicit) >= 0) != enable {
				t.Fatal("toggle missed the newly authorized profile", err)
			}
			before := c.document()
			for _, alias := range []string{raw, strings.Replace(raw, "https://private.example", "wss://PRIVATE.example:443", 1)} {
				if err := c.RemoveRelay(alias); !errors.Is(err, errRemovalNeedsReference) || !reflect.DeepEqual(c.document(), before) {
					t.Fatal("ambiguous removal must leave both records intact", err)
				}
			}
		}
		keepNew := c
		if err := keepNew.RemoveRelay(ref); err != nil || keepNew.ReservedSlots() != 0 || len(keepNew.Profiles) != 3 || keepNew.Profiles[2].AccessKey != "fresh" {
			t.Fatal("explicit repair removal affected the fresh authorization", err)
		}
		if err := keepNew.RemoveRelay(ref); !errors.Is(err, ErrInvalidPreference) {
			t.Fatal("stale repair reference accepted", err)
		}
		for _, target := range slices.Compact([]string{explicit, SavedRelayTarget(explicit)}) {
			next := c
			if err := next.RemoveRelay(target); err != nil || !reflect.DeepEqual(next.document(), d) {
				t.Fatal("explicit removal changed the original settings", err)
			}
			for _, retry := range []string{target, raw} {
				if err := next.RemoveRelay(retry); !errors.Is(err, ErrInvalidPreference) || !reflect.DeepEqual(next.document(), d) {
					t.Fatal("removal retry consumed a different record", err)
				}
			}
		}
	}
}

func TestRemoveProfilePreservesRecoverableSelection(t *testing.T) {
	d := mixedDocument(normalB, uncertain, normalA)
	d.Profiles[1].URL = originalMount
	d.Profiles = append(d.Profiles, savedRelay{URL: newMount, AccessKey: "fresh"})
	for _, pair := range [][2]string{{originalMount, newMount}, {newMount, originalMount}} {
		c := readMixed(t, d)
		if err := c.RemoveRelay(pair[0]); err != nil || !slices.Equal(c.document().ActiveRelays, d.ActiveRelays) || c.ReservedSlots() != 1 {
			t.Fatal("removal discarded a selection with another possible target", err)
		}
		if err := c.RemoveRelay(pair[1]); err != nil || c.ReservedSlots() != 0 || !slices.Equal(c.ActiveRelays, []string{normalB, normalA}) {
			t.Fatal("removal left an orphaned selection or reordered unrelated relays", err)
		}
	}
}

func TestPausedAddressDoesNotBlockRemovalOnAnotherRoute(t *testing.T) {
	d := mixedDocument(normalB, uncertain, normalA)
	c := readMixed(t, d)
	const other = "https://private.example/é%2Fx?route=other"
	next, err := c.ReplaceIdentity(c.CredentialProfile(other, "other-key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := next.RemoveRelay(other); err != nil || !reflect.DeepEqual(next.document(), d) {
		t.Fatal("unrelated routing query was treated as the paused credential", err)
	}
}

func TestPendingMountsKeepSelectionOrderAndCapacity(t *testing.T) {
	d := mixedDocument(normalA, uncertain, normalB)
	d.ConfiguredOnly = false
	for i := len(d.ActiveRelays); i < relayprofile.MaximumEndpoints; i++ {
		raw := fmt.Sprintf("https://relay%d.example/文件(1)", i)
		d.Profiles = append(d.Profiles, savedRelay{URL: raw})
		d.ActiveRelays = slices.Insert(d.ActiveRelays, 1, raw)
	}
	c := readMixed(t, d)
	intent, err := ShareIntent(c, nil)
	if err != nil || !c.Preferences("").AtCapacity || intent.ReservedSlots()+len(intent.Candidates()) != relayprofile.MaximumEndpoints {
		t.Fatal("suspended selections freed slots", err)
	}
	if !reflect.DeepEqual(c.document(), d) {
		t.Fatal("profile order overwrote activation order")
	}
	c, err = c.ReplaceIdentity(c.CredentialProfile("https://extra.example", "test"))
	if err != nil || c.enabledIndex("https://extra.example") >= 0 {
		t.Fatal("new relay took a reserved slot", err)
	}
	if err := c.SetEnabled(normalA, false); err != nil {
		t.Fatal(err)
	}
	if err := c.SetEnabled("https://extra.example", true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.document().ActiveRelays, append(d.ActiveRelays[1:], "https://extra.example")) {
		t.Fatal("editing another selection moved suspended slots")
	}
}

func TestPendingMountCannotBeMistakenForAbsentOrReassigned(t *testing.T) {
	c := readMixed(t, mixedDocument(originalMount))
	empty := emptyConfig()
	for _, url := range []string{originalMount, newMount} {
		if c.RelayRevision(url) == empty.RelayRevision(url) || c.RestoreRelayRevision(url, empty.SettingsRevision()) != empty.SettingsRevision() {
			t.Fatal("pending mount revived stale pairing")
		}
	}
	if _, err := c.ReplaceIdentity(c.CredentialProfile(originalMount, "different")); !errors.Is(err, ErrConfig) {
		t.Fatal("a new credential captured a suspended selection", err)
	}
	d := mixedDocument(uncertain)
	d.Profiles[1].URL = originalMount
	c = readMixed(t, d)
	selected, err := SelectRelays(c, []string{originalMount})
	if err != nil || len(selected) != 1 || selected[0].AccessKey != "private-key" {
		t.Fatal("pending selection blocked a separately confirmed profile", err)
	}
	old := c.MountRepairs()[0].Reference
	c.Profiles[1].AccessKey = "changed"
	if err := c.confirmPrevious(old); !errors.Is(err, ErrInvalidPreference) {
		t.Fatal("stale selection confirmation accepted")
	}
	if err := c.RemoveRelay(c.MountRepairs()[0].Reference); err != nil || len(c.Profiles) != 3 || c.Profiles[1].AccessKey != "changed" {
		t.Fatal("clearing a selection deleted a profile", err)
	}
}

func TestNewAddressAndInvalidDocumentsStayDistinct(t *testing.T) {
	c := emptyConfig()
	c, err := c.ReplaceIdentity(c.CredentialProfile("https://relay.example/文件(1)", "fresh"))
	if err != nil {
		t.Fatal(err)
	}
	reloaded := readMixed(t, c.document())
	if len(reloaded.MountRepairs()) != 0 || len(reloaded.ActiveRelays) != 1 || reloaded.Profiles[0].AccessKey != "fresh" {
		t.Fatal("fresh input was suspended")
	}
	for _, raw := range []string{
		`{"profiles":[{"url":"https://r.example/é%2Fx","access_key":"invalid key"}]}`,
		`{"profiles":[{"url":"https://r.example/é%2Fx"}],"active_relays":["https://unrelated.example"]}`,
		`{"profiles":[{"url":"https://r.example/é%2Fx"}],"configured_relays_only":true,"configured_relays_only":false}`,
		`{"profiles":[{"url":"https://r.example/é%2Fx"}]`,
	} {
		if _, err := Decode(strings.NewReader(raw)); !errors.Is(err, ErrConfig) {
			t.Fatal("damaged settings accepted", err)
		}
	}
}
