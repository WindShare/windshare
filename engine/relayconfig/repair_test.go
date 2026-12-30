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
	legacyAlias   = "https://private.example/é%2fx?route=private-query"
	originalMount = "https://private.example/%C3%A9/x?route=private-query"
	newMount      = "https://private.example/%C3%A9%2Fx?route=private-query"
)

func mixedDocument(active ...string) document {
	return document{Profiles: []savedRelay{
		{URL: normalA, AccessKey: "key-a"},
		{URL: uncertain, AccessKey: "private-key", Role: relayprofile.Owner, Node: relayprofile.NodeIdentity{Platform: "native", NodeKey: "private-node"}, ConsoleURL: "https://console.example", OfferedFrontend: "https://web.example", ManagedTurn: true},
		{URL: normalB, AccessKey: "key-b"},
	}, SelectionOrder: active, ConfiguredOnly: true}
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

func TestSelectionSharesOnlyThePreviousDialTarget(t *testing.T) {
	for _, tc := range []struct{ profile, selection, previous string }{
		{"é%2Fx", "é%2fx", "%C3%A9/x"},
		{"é%2fx", "é%2Fx", "%C3%A9/x"},
		{"é%2F%41", "é%2fA", "%C3%A9/A"},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			const base = "https://private.example/"
			const query = "?route=private%2Fquery&next=a?b"
			d := mixedDocument(normalB, base+tc.selection+query, normalA)
			d.Profiles[1].URL = base + tc.profile + query
			c := readMixed(t, d)
			repairs := c.MountRepairs()
			if len(repairs) != 1 || repairs[0].Kind != RepairCredential || !repairs[0].Selected || c.ReservedSlots() != 1 {
				t.Fatal("expected one paused credential with its original selection")
			}
			if repairs[0].Address != base+tc.profile+"?…" || repairs[0].Previous != base+tc.previous+"?…" {
				t.Fatal("both repair addresses must indicate the hidden routing query")
			}
			intent, err := ShareIntent(c, nil)
			want := []relayprofile.Candidate{d.Profiles[2].candidate(), d.Profiles[0].candidate()}
			if err != nil || !slices.Equal(intent.Candidates(), want) || intent.Mode() != relayprofile.ConfiguredOnly {
				t.Fatal("healthy selection changed", err)
			}
			override, err := ShareIntent(c, []string{normalA})
			if err != nil || !slices.Equal(override.Candidates(), want[1:]) {
				t.Fatal("unrelated explicit share blocked", err)
			}
			for _, address := range []string{d.Profiles[1].URL, d.SelectionOrder[1], base + tc.previous + query} {
				selected, err := SelectRelays(c, []string{address})
				if err == nil && selected[0].AccessKey != "" {
					t.Fatal("historical association granted access to a saved credential")
				}
			}
			if !reflect.DeepEqual(c.document(), d) {
				t.Fatal("loading changed saved spellings or order")
			}
			if err := c.confirmPrevious(repairs[0].Reference); err != nil {
				t.Fatal(err)
			}
			d.Profiles[1].URL, d.SelectionOrder[1] = base+tc.previous+query, base+tc.previous+query
			if !reflect.DeepEqual(c.document(), d) || c.ReservedSlots() != 0 {
				t.Fatal("confirmation failed to restore the original binding in place")
			}
		})
	}
}

func TestHistoricalAssociationRejectsInvalidSelections(t *testing.T) {
	for _, tc := range []struct{ profile, selection string }{
		{"a%2Fx", "a%2fx"},
		{"%C3%A9%2Fx", "%C3%A9%2fx"},
		{"é%2Fx?route=a%2Fb", "é%2fx?route=a%2fb"},
		{"é%2Fx", "é%2fy"},
		{"é%2F..", "é%2f.."},
	} {
		const base = "https://private.example/"
		d := mixedDocument(normalB, base+tc.selection)
		d.Profiles[1].URL = base + tc.profile
		if _, err := configFromDocument(d); !errors.Is(err, ErrConfig) {
			t.Errorf("accepted mismatched or invalid targets %v", tc)
		}
	}
	for _, profile := range []string{uncertain, originalMount} {
		for _, order := range [][]string{{uncertain, legacyAlias}, {legacyAlias, uncertain}} {
			d := mixedDocument(order...)
			d.Profiles[1].URL = profile
			if _, err := configFromDocument(d); !errors.Is(err, ErrConfig) {
				t.Fatal("accepted a duplicate selection")
			}
		}
	}
}

func TestHistoricalSelectionKeepsItsBindingAcrossNewAuthorization(t *testing.T) {
	c := readMixed(t, mixedDocument(legacyAlias))
	repair := c.MountRepairs()[0]
	next, err := c.ReplaceIdentity(c.CredentialProfile(legacyAlias, "new-key"))
	if err != nil {
		t.Fatal(err)
	}
	reloaded := readMixed(t, next.document())
	if !slices.Equal(reloaded.MountRepairs(), []MountRepair{repair}) {
		t.Fatal("a new authorization captured the historical selection on reload")
	}
	got, err := SelectRelays(reloaded, nil)
	if err != nil || len(got) != 1 || got[0].AccessKey != "new-key" {
		t.Fatal("new authorization did not remain independent", err)
	}
	if err := reloaded.RemoveRelay(legacyAlias); !errors.Is(err, errRemovalNeedsReference) {
		t.Fatal("ambiguous selection allowed removal by address", err)
	}
	if err := reloaded.RemoveRelay(SavedRelayTarget(got[0].PublicURL)); err != nil || !reflect.DeepEqual(reloaded.document(), c.document()) {
		t.Fatal("deleting the new authorization changed the original selection or key", err)
	}
}

func TestHistoricalSelectionRequiresUniqueProfile(t *testing.T) {
	d := mixedDocument("https://private.example/é%2F%78?route=private-query")
	d.Profiles = append(d.Profiles, savedRelay{URL: legacyAlias})
	if _, err := configFromDocument(d); !errors.Is(err, ErrConfig) {
		t.Fatal("historical selection was assigned to an arbitrary profile")
	}
	// A direct match is still unambiguous even if an earlier dialer would
	// have collapsed multiple saved spellings to the same target.
	d.SelectionOrder[0] = uncertain
	got := readMixed(t, d).MountRepairs()
	if len(got) != 2 || !got[0].Selected || got[1].Selected {
		t.Fatal("a historical alias shadowed the directly selected profile")
	}
}

func TestUnrelatedEditPreservesPendingRecordAndSelection(t *testing.T) {
	// Older installs could update a profile's spelling without rewriting
	// the selection, since both addresses reached the same dial target.
	d := mixedDocument(normalB, legacyAlias, normalA)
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
	if got.ProfileNumber(normalB) != 2 || !slices.Equal(got.document().SelectionOrder, []string{legacyAlias}) {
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

func TestConfirmationRespectsSavedIdentityUntilConflictIsRemoved(t *testing.T) {
	for _, address := range []string{originalMount, "wss://PRIVATE.example:443/%C3%A9/x?route=other"} {
		d := mixedDocument(normalB, uncertain, normalA)
		c := readMixed(t, d)
		repair := c.MountRepairs()[0]
		edit := PreferenceEdit{Action: "confirm-previous", Value: repair.Reference}
		next, err := c.ReplaceIdentity(c.CredentialProfile(address, "fresh"))
		if err != nil {
			t.Fatal(err)
		}
		c = readMixed(t, next.document())
		for _, enabled := range []bool{true, false} {
			if err := c.SetEnabled(address, enabled); err != nil {
				t.Fatal(err)
			}
			before := c.document()
			repairs := c.Preferences("").Repairs
			if len(repairs) != 1 || repairs[0].Reference != repair.Reference ||
				repairs[0].Confirmation != ConfirmationIdentityConflict || repairs[0].Previous != "" {
				t.Fatalf("offered a duplicate identity or lost the paused record (enabled=%t)", enabled)
			}
			if err := edit.Apply(&c); !errors.Is(err, ErrDuplicateRelayIdentity) {
				t.Fatal("expected the same identity conflict when applying the stale confirmation", err)
			}
			if !reflect.DeepEqual(c.document(), before) || c.ReservedSlots() != 1 {
				t.Fatal("a stale confirmation changed the saved profiles or selection")
			}
		}
		if err := c.RemoveRelay(SavedRelayTarget(address)); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.MountRepairs(), []MountRepair{repair}) || repair.Confirmation != ConfirmationAvailable || repair.Previous == "" {
			t.Fatal("confirmation did not return after removing the conflicting profile")
		}
		if err := edit.Apply(&c); err != nil {
			t.Fatal(err)
		}
		d.Profiles[1].URL, d.SelectionOrder[1] = originalMount, originalMount
		if !reflect.DeepEqual(c.document(), d) {
			t.Fatal("confirmation failed to restore the original credential and order")
		}
	}
}

func TestConfirmationMustFitSavedConfiguration(t *testing.T) {
	// Restoring the previous URL expands raw UTF-8 into percent escapes.
	const prefix = `{"profiles":[{"url":"https://relay.example/é%2Fx`
	const suffix = `"}]}`
	input := prefix + strings.Repeat("a", maxConfigBytes-len(prefix)-len(suffix)) + suffix
	c, err := Decode(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	repairs := c.MountRepairs()
	if len(repairs) != 1 || repairs[0].Confirmation != ConfirmationUnavailable || repairs[0].Previous != "" {
		t.Fatal("offered a confirmation that exceeds the saved configuration limit")
	}
	if err := c.confirmPrevious(repairs[0].Reference); !errors.Is(err, ErrConfig) {
		t.Fatal("expected final configuration validation to reject the same edit", err)
	}
}

func TestRepairPreviewMatchesIndependentSave(t *testing.T) {
	// Two independent credentials used to reach one identity. Each preview
	// must start from the same settings, regardless of the order of the rows.
	const second = "https://private.example/é%2fx?route=other"
	const previous = "https://private.example/%C3%A9/x?route=other"
	d := mixedDocument(second, normalB, uncertain, normalA)
	d.Profiles = append(d.Profiles, savedRelay{URL: second, AccessKey: "other"})
	d.ConfiguredOnly = false
	c := readMixed(t, d)
	before := c.SettingsRevision()
	repairs := c.MountRepairs()
	if len(repairs) != 2 || !slices.Equal(repairs, c.Preferences("").Repairs) || c.SettingsRevision() != before {
		t.Fatal("preview changed the source records or disagreed with settings")
	}
	inventory := c.Inventory()
	if !slices.Equal(inventory.Enabled, []EnabledRelay{{normalB, 3}, {normalA, 1}}) || inventory.ReservedSlots != 2 || !inventory.NeedsReview ||
		len(inventory.Relays) != 2 || c.ProfileCount() != 4 || !slices.Equal(c.SelectionOrder, d.SelectionOrder) {
		t.Fatal("saved order, usable relays and reserved slots diverged")
	}
	for i, edit := range []struct {
		profile, selection int
		address            string
	}{{1, 2, originalMount}, {3, 0, previous}} {
		if repairs[i].Confirmation != ConfirmationAvailable || repairs[i].Previous != "https://private.example/%C3%A9/x?…" {
			t.Fatal("one preview affected the next")
		}
		want := d
		want.Profiles, want.SelectionOrder = slices.Clone(d.Profiles), slices.Clone(d.SelectionOrder)
		want.Profiles[edit.profile].URL, want.SelectionOrder[edit.selection] = edit.address, edit.address
		expected := readMixed(t, want)
		next := c
		if err := next.confirmPrevious(repairs[i].Reference); err != nil {
			t.Fatal(err)
		}
		data, err := Encode(next)
		if err != nil {
			t.Fatal(err)
		}
		reloaded, err := Decode(bytes.NewReader(data))
		if err != nil || !reflect.DeepEqual(reloaded, expected) || c.SettingsRevision() != before {
			t.Fatal("confirmation changed an unrelated record or the source snapshot", err)
		}
		left := reloaded.MountRepairs()
		if len(left) != 1 || left[0].Confirmation != ConfirmationIdentityConflict || left[0].Previous != "" {
			t.Fatal("remaining preview ignored the newly occupied identity")
		}
		intent, err := ShareIntent(reloaded, nil)
		if err != nil || intent.ReservedSlots() != 1 || len(intent.Candidates()) != 3 || reloaded.Inventory().ReservedSlots != 1 {
			t.Fatal("settings and share startup disagree about the remaining slot", err)
		}
	}
}

func TestSelectionRepairCannotEnableOneProfileTwice(t *testing.T) {
	d := mixedDocument(uncertain, normalB, originalMount)
	d.Profiles[1].URL = originalMount
	c := readMixed(t, d)
	repairs := c.MountRepairs()
	if len(repairs) != 1 || repairs[0].Kind != RepairSelection || repairs[0].Confirmation != ConfirmationUnavailable || repairs[0].Previous != "" {
		t.Fatal("offered a duplicate selection")
	}
	duplicate := c
	duplicate.SelectionOrder = []string{originalMount, normalB, originalMount}
	if _, err := Encode(duplicate); !errors.Is(err, ErrConfig) {
		t.Fatal("save accepted a duplicate selection", err)
	}
	ref := repairs[0].Reference
	if err := c.confirmPrevious(ref); !errors.Is(err, ErrConfig) || !reflect.DeepEqual(c.document(), d) {
		t.Fatal("failed confirmation changed the selection", err)
	}
	if err := c.SetEnabled(originalMount, false); err != nil {
		t.Fatal(err)
	}
	repairs = c.MountRepairs()
	if !c.Inventory().NeedsReview || len(repairs) != 1 || repairs[0].Confirmation != ConfirmationAvailable {
		t.Fatal("the paused selection should be recoverable after disabling the duplicate")
	}
	if err := c.confirmPrevious(ref); err != nil || c.Inventory().NeedsReview || !slices.Equal(c.SelectionOrder, []string{originalMount, normalB}) {
		t.Fatal("confirmation failed to restore the original slot", err)
	}
}

func BenchmarkMountRepairs(b *testing.B) {
	for _, tc := range []struct{ count, padding int }{{1, 0}, {8, 0}, {MaximumProfiles, 0}, {MaximumProfiles, 900}} {
		b.Run(fmt.Sprintf("profiles=%d/padding=%d", tc.count, tc.padding), func(b *testing.B) {
			d := document{}
			for i := range tc.count {
				address := fmt.Sprintf("https://r%d.example/é%%2Fx%s?route=test", i, strings.Repeat("a", tc.padding))
				d.Profiles = append(d.Profiles, savedRelay{URL: address, AccessKey: "fake"})
			}
			c, err := configFromDocument(d)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if repairs := c.MountRepairs(); len(repairs) != tc.count || repairs[0].Confirmation != ConfirmationAvailable {
					b.Fatal("missing confirmation")
				}
			}
		})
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
	if err := c.confirmPrevious(c.MountRepairs()[0].Reference); err != nil || !slices.Equal(c.SelectionOrder, []string{normalA}) {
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
			if err := c.SetEnabled(raw, enable); err != nil || slices.Contains(c.Inventory().EnabledURLs(), explicit) != enable {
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
		if err := c.RemoveRelay(pair[0]); err != nil || !slices.Equal(c.document().SelectionOrder, d.SelectionOrder) || c.ReservedSlots() != 1 {
			t.Fatal("removal discarded a selection with another possible target", err)
		}
		if err := c.RemoveRelay(pair[1]); err != nil || c.ReservedSlots() != 0 || !slices.Equal(c.SelectionOrder, []string{normalB, normalA}) {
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
	for i := len(d.SelectionOrder); i < relayprofile.MaximumEndpoints; i++ {
		raw := fmt.Sprintf("https://relay%d.example/文件(1)", i)
		d.Profiles = append(d.Profiles, savedRelay{URL: raw})
		d.SelectionOrder = slices.Insert(d.SelectionOrder, 1, raw)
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
	if err != nil || slices.Contains(c.Inventory().EnabledURLs(), "https://extra.example") {
		t.Fatal("new relay took a reserved slot", err)
	}
	if err := c.SetEnabled(normalA, false); err != nil {
		t.Fatal(err)
	}
	if err := c.SetEnabled("https://extra.example", true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.document().SelectionOrder, append(d.SelectionOrder[1:], "https://extra.example")) {
		t.Fatal("editing another selection moved suspended slots")
	}
}

func TestDisablePausedRelayReleasesOnlyItsSlot(t *testing.T) {
	d := mixedDocument(normalB, uncertain, normalA)
	d.ConfiguredOnly = false
	for i := len(d.SelectionOrder); i < relayprofile.MaximumEndpoints; i++ {
		url := fmt.Sprintf("https://relay%d.example", i)
		d.Profiles = append(d.Profiles, savedRelay{URL: url})
		d.SelectionOrder = append(d.SelectionOrder, url)
	}
	d.Profiles = append(d.Profiles, savedRelay{URL: newMount, AccessKey: "fresh"})
	c := readMixed(t, d)
	ref := c.MountRepairs()[0].Reference
	if err := c.SetEnabled(newMount, true); !errors.Is(err, ErrInvalidPreference) {
		t.Fatal("paused relay did not reserve its slot", err)
	}
	disable := PreferenceEdit{Action: "disable", Value: ref}
	if result, err := disable.ApplyWithResult(&c); err != nil || result.Removal != "" {
		t.Fatal("disabling a paused relay must not report a removal", err)
	}
	d.SelectionOrder = slices.Delete(d.SelectionOrder, 1, 2)
	if !reflect.DeepEqual(c.document(), d) || c.ReservedSlots() != 0 || c.Preferences("").AtCapacity {
		t.Fatal("disabling changed more than the paused selection or held its slot")
	}
	if err := c.SetEnabled(newMount, true); err != nil {
		t.Fatal(err)
	}
	d.SelectionOrder = append(d.SelectionOrder, newMount)
	c = readMixed(t, c.document())
	repair := c.MountRepairs()[0]
	if repair.Selected || repair.Reference == ref || repair.Confirmation != ConfirmationAvailable {
		t.Fatal("disabled record must still require confirmation")
	}
	if err := disable.Apply(&c); !errors.Is(err, ErrInvalidPreference) || !reflect.DeepEqual(c.document(), d) {
		t.Fatal("stale reference affected the new authorization", err)
	}
	if err := c.confirmPrevious(repair.Reference); err != nil || !slices.Equal(c.SelectionOrder, d.SelectionOrder) {
		t.Fatal("confirming a disabled relay changed the selection", err)
	}
}

func TestDisableUnconfirmedMountPreservesScope(t *testing.T) {
	for _, profile := range []string{uncertain, originalMount} {
		d := mixedDocument(uncertain)
		d.Profiles[1].URL = profile
		c := readMixed(t, d)
		ref := c.MountRepairs()[0].Reference
		if err := c.SetEnabled(ref, true); !errors.Is(err, ErrInvalidPreference) || !reflect.DeepEqual(c.document(), d) {
			t.Fatal("a mount reference cannot enable a relay", err)
		}
		if err := c.SetEnabled(ref, false); err != nil {
			t.Fatal(err)
		}
		if !c.ConfiguredOnly || len(c.SelectionOrder) != 0 || !reflect.DeepEqual(c.document().Profiles, d.Profiles) {
			t.Fatal("clearing the last selection changed the saved profiles or mode")
		}
		if _, err := ShareIntent(c, nil); !errors.Is(err, relayprofile.ErrCandidatesRequired) || NeedsMountReview(err) {
			t.Fatal("empty selection must not authorize the built-in network or require repair", err)
		}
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
	if len(reloaded.MountRepairs()) != 0 || len(reloaded.SelectionOrder) != 1 || reloaded.Profiles[0].AccessKey != "fresh" {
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
