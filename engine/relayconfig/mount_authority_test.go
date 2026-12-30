package relayconfig

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/windshare/windshare/engine/relayprofile"
)

func TestExplicitGuestSelectionResolvesOnlyBareAddresses(t *testing.T) {
	const guest = "https://guest.example/文件(1)"
	const previous = "https://guest.example/%E6%96%87%E4%BB%B6%281%29"
	const current = "https://guest.example/%E6%96%87%E4%BB%B6(1)"
	for _, target := range []string{previous, current} {
		disk := mixedDocument(normalB, target, uncertain, normalA)
		disk.Profiles = slices.Insert(disk.Profiles, 2, savedRelay{URL: guest})
		c := readMixed(t, disk)
		want := []relayprofile.Candidate{
			disk.Profiles[3].candidate(), {PublicURL: target}, disk.Profiles[0].candidate(),
		}
		got, err := SelectRelays(c, nil)
		if err != nil || !reflect.DeepEqual(got, want) || c.ProfileNumber(target) != 3 || c.ReservedSlots() != 1 {
			t.Fatal("explicit guest choice failed to preserve the selected mounts", err)
		}
		disk.Profiles[2].URL = target
		if !reflect.DeepEqual(c.document(), disk) || readMixed(t, c.document()).SettingsRevision() != c.SettingsRevision() {
			t.Fatal("guest choice rewrote an unrelated pending credential or selection")
		}
		for _, profile := range []savedRelay{
			{URL: guest, AccessKey: "prior"},
			{URL: guest, Node: relayprofile.NodeIdentity{NodeKey: "saved-node"}},
			{URL: guest, ManagedTurn: true},
			{URL: guest, ConsoleURL: "https://console.example"},
			{URL: guest, OfferedFrontend: "https://front.example"},
		} {
			disk.Profiles[2] = profile
			saved := readMixed(t, disk)
			if saved.ProfileNumber(target) != 0 || !reflect.DeepEqual(saved.document(), disk) {
				t.Fatal("a selection granted authority over a saved profile")
			}
		}
	}
}

func TestGuestOverrideDoesNotResolveAmbiguousDefaults(t *testing.T) {
	const guest = "https://guest.example/é%2Fx"
	c := readMixed(t, document{Profiles: []savedRelay{{URL: guest}}, SelectionOrder: []string{guest}, ConfiguredOnly: true})
	repairs := c.MountRepairs()
	if len(repairs) != 1 || repairs[0].Kind != RepairAddress {
		t.Fatal("guest address mistaken for a credential")
	}
	for _, address := range []string{guest, repairs[0].Previous} {
		intent, err := ShareIntent(c, []string{address})
		if err != nil || intent.Mode() != relayprofile.Explicit ||
			!slices.Equal(intent.Candidates(), []relayprofile.Candidate{{PublicURL: address}}) {
			t.Fatal("explicit guest choice incorrectly required authorization", err)
		}
	}
	if _, err := ShareIntent(c, nil); !errors.Is(err, relayprofile.ErrCandidatesRequired) {
		t.Fatal("one-time guest override changed the saved selection")
	}
	if err := c.confirmPrevious(repairs[0].Reference); err != nil {
		t.Fatal(err)
	}
	got, err := SelectRelays(c, nil)
	if err != nil || !slices.Equal(got, []relayprofile.Candidate{{PublicURL: repairs[0].Previous}}) {
		t.Fatal("guest address lost after confirmation", err)
	}
}

func TestSeparateAuthorizationDoesNotRebindPendingKey(t *testing.T) {
	c := readMixed(t, mixedDocument(uncertain))
	if c.RelayRevision(originalMount) == c.RelayRevision(newMount) || c.RelayRevision(uncertain) != c.RelayRevision(newMount) {
		t.Fatal("pending approval did not bind the actual dial target")
	}
	ref := c.MountRepairs()[0].Reference
	next, err := c.ReplaceIdentity(c.CredentialProfile(uncertain, "independent"))
	if err != nil {
		t.Fatal(err)
	}
	next = readMixed(t, next.document())
	got, err := SelectRelays(next, nil)
	if err != nil || !slices.Equal(got, []relayprofile.Candidate{{PublicURL: newMount, AccessKey: "independent", Role: relayprofile.Service}}) {
		t.Fatal("new authorization inherited a credential or metadata", err)
	}
	if err := next.confirmPrevious(ref); err != nil {
		t.Fatal(err)
	}
	got, err = SelectRelays(next, nil)
	if err != nil || len(got) != 2 || got[0].PublicURL != originalMount || got[0].AccessKey != "private-key" ||
		got[1].PublicURL != newMount || got[1].AccessKey != "independent" {
		t.Fatal("confirmation crossed independent authorizations", err)
	}
}
