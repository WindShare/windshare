package relayconfig

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/windshare/windshare/engine/relayprofile"
)

// The old dialer decoded %2F before trimming one trailing slash. These
// profiles therefore reached distinct paths, /é/v2/ws and /é//v2/ws.
const (
	encodedSlash     = "https://private.example/é%2F"
	encodedSlashTail = encodedSlash + "/"
	sharedMount      = "https://private.example/%C3%A9%2F"
	priorSlash       = "https://private.example/%C3%A9/"
	priorSlashTail   = priorSlash + "/"
)

func collidingMounts(active ...string) document {
	d := mixedDocument(active...)
	d.Profiles[1].URL = encodedSlash
	d.Profiles = append(d.Profiles, savedRelay{URL: encodedSlashTail, AccessKey: "tail-key"})
	return d
}

func TestCollidingMountsPreserveSettingsAndHealthySelections(t *testing.T) {
	for _, tc := range []struct {
		order                       []string
		slashSelected, tailSelected bool
	}{
		{order: []string{normalB, normalA}},
		{order: []string{normalB, encodedSlashTail, normalA}, tailSelected: true},
		{order: []string{encodedSlashTail, normalB, "wss://PRIVATE.example:443/é%2F", normalA}, slashSelected: true, tailSelected: true},
	} {
		d := collidingMounts(tc.order...)
		d.ConfiguredOnly = false
		c := readMixed(t, d)
		intent, err := ShareIntent(c, nil)
		want := []relayprofile.Candidate{d.Profiles[2].candidate(), d.Profiles[0].candidate()}
		if err != nil || !slices.Equal(intent.Candidates(), want) || intent.ReservedSlots() != len(tc.order)-len(want) {
			t.Fatal("collision changed the usable relays or occupied slots", err)
		}
		repairs := c.MountRepairs()
		if len(repairs) != 2 || repairs[0].Reference == repairs[1].Reference ||
			repairs[0].Selected != tc.slashSelected || repairs[1].Selected != tc.tailSelected ||
			repairs[0].Previous != priorSlash || repairs[1].Previous != priorSlashTail {
			t.Fatal("lost the independent history of a saved mount", repairs)
		}
		only, err := SelectRelays(c, []string{normalA})
		if err != nil || !slices.Equal(only, want[1:]) {
			t.Fatal("unrelated explicit selection blocked", err)
		}
		for _, addr := range []string{sharedMount, priorSlash, priorSlashTail} {
			if _, err := SelectRelays(c, []string{addr}); !NeedsMountReview(err) {
				t.Fatal("unconfirmed credential was available", err)
			}
		}
		c.FrontURL = "https://custom.example"
		d.FrontURL = c.FrontURL
		data, err := Encode(c)
		if err != nil {
			t.Fatal(err)
		}
		reloaded, err := Decode(bytes.NewReader(data))
		if err != nil || !reflect.DeepEqual(reloaded.document(), d) || !slices.Equal(reloaded.MountRepairs(), repairs) {
			t.Fatal("editing the frontend changed saved credentials, references or order", err)
		}
	}
}

func TestCollidingMountsCanBeRepairedIndependently(t *testing.T) {
	d := collidingMounts(encodedSlashTail, normalB, encodedSlash)
	c := readMixed(t, d)
	repairs := c.MountRepairs()
	if len(repairs) != 2 {
		t.Fatal("expected two paused records")
	}
	fresh, err := c.ReplaceIdentity(c.CredentialProfile(sharedMount, "fresh"))
	if err != nil {
		t.Fatal(err)
	}
	c = readMixed(t, fresh.document())
	got, err := SelectRelays(c, nil)
	if err != nil || len(got) != 2 || got[1].AccessKey != "fresh" || !slices.Equal(c.MountRepairs(), repairs) {
		t.Fatal("fresh authorization captured a paused selection or credential", err)
	}
	if err := c.RemoveRelay(repairs[0].Reference); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveRelay(repairs[0].Reference); !errors.Is(err, ErrInvalidPreference) ||
		!slices.Equal(c.MountRepairs(), repairs[1:]) || !slices.Equal(c.SelectionOrder, []string{encodedSlashTail, normalB, sharedMount}) {
		t.Fatal("removal or retry affected the other mount", err)
	}
	if err := c.confirmPrevious(repairs[1].Reference); err != nil {
		t.Fatal(err)
	}
	got, err = SelectRelays(c, nil)
	if err != nil || len(got) != 3 || got[0].PublicURL != priorSlashTail || got[0].AccessKey != "tail-key" ||
		got[1].PublicURL != normalB || got[2].AccessKey != "fresh" || c.ReservedSlots() != 0 {
		t.Fatal("confirmation failed to restore only the intended authorization", err)
	}
}

func TestCollidingMountRevisionTracksAllMatchingCredentials(t *testing.T) {
	c := readMixed(t, collidingMounts(normalA))
	shared, original := c.RelayRevision(sharedMount), c.RelayRevision(priorSlash)
	c.Profiles[3].AccessKey = "changed"
	if c.RelayRevision(sharedMount) == shared || c.RelayRevision(priorSlash) != original {
		t.Fatal("pairing did not track exactly the records matching the dial address")
	}
	shared = c.RelayRevision(sharedMount)
	slices.Reverse(c.Profiles)
	if c.RelayRevision(sharedMount) != shared {
		t.Fatal("pairing depends on the order of paused profiles")
	}
}

func TestCollidingSelectionsFollowTheirOriginalProfiles(t *testing.T) {
	for _, tail := range []string{encodedSlashTail, priorSlashTail} {
		d := collidingMounts(encodedSlash, encodedSlashTail)
		d.Profiles[1].URL = priorSlash
		d.Profiles[3].URL = tail
		// The shared target is authorized but was never selected.
		d.Profiles = append(d.Profiles, savedRelay{URL: sharedMount, AccessKey: "independent"})
		c := readMixed(t, d)
		if _, err := ShareIntent(c, nil); !NeedsMountReview(err) {
			t.Fatal("unconfirmed choices broadened a private-only selection", err)
		}
		repairs := c.MountRepairs()
		if len(repairs) != 2 || c.ReservedSlots() != 2 {
			t.Fatal("independent selections were merged")
		}
		for _, r := range repairs {
			if err := c.confirmPrevious(r.Reference); err != nil {
				t.Fatal(err)
			}
		}
		got, err := SelectRelays(c, nil)
		if err != nil || len(got) != 2 || got[0].PublicURL != priorSlash || got[0].AccessKey != "private-key" ||
			got[1].PublicURL != priorSlashTail || got[1].AccessKey != "tail-key" {
			t.Fatal("one selection took the other profile's credential", err)
		}
	}
}

func TestMountCollisionDoesNotRelaxDuplicateChecks(t *testing.T) {
	for _, second := range []string{encodedSlash, "wss://PRIVATE.example:443/é%2F?other"} {
		d := collidingMounts(normalA)
		d.Profiles[3].URL = second
		if _, err := configFromDocument(d); !errors.Is(err, ErrDuplicateRelayIdentity) {
			t.Fatal("accepted duplicate history", err)
		}
	}
	if _, err := configFromDocument(collidingMounts(encodedSlash, encodedSlash)); !errors.Is(err, ErrConfig) {
		t.Fatal("selected one paused record twice")
	}
	d := collidingMounts(encodedSlashTail, normalB, encodedSlash)
	d.Profiles = append(d.Profiles, savedRelay{URL: priorSlash + "?other", AccessKey: "other"})
	c := readMixed(t, d)
	repairs := c.MountRepairs()
	if len(repairs) != 2 || repairs[0].Confirmation != ConfirmationIdentityConflict || repairs[1].Confirmation != ConfirmationAvailable {
		t.Fatal("a disabled ready profile must block only its own identity")
	}
	if err := c.confirmPrevious(repairs[0].Reference); !errors.Is(err, ErrDuplicateRelayIdentity) || !reflect.DeepEqual(c.document(), d) {
		t.Fatal("duplicate identity restored", err)
	}
	if err := c.confirmPrevious(repairs[1].Reference); err != nil {
		t.Fatal(err)
	}
}
