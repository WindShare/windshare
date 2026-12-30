package relayconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine/relayprofile"
)

func TestSavedPathChangeReleasesOnlyItsOwnSlot(t *testing.T) {
	const raw = "https://relay.example/é%2Fx?route=secret"
	const explicit = "https://relay.example/%C3%A9%2Fx?route=secret"
	for _, pair := range [][2]string{{raw, raw}, {raw, explicit}, {explicit, raw}} {
		doc := document{
			Profiles:     []savedRelay{{URL: pair[0], AccessKey: "old"}},
			ActiveRelays: []string{pair[1]},
		}
		for i := 1; i < relayprofile.MaximumEndpoints; i++ {
			base := fmt.Sprintf("https://relay%d.example/文件", i)
			doc.Profiles = append(doc.Profiles, savedRelay{URL: base, AccessKey: "healthy"})
			doc.ActiveRelays = append(doc.ActiveRelays, base)
		}
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		view := saved.Preferences("")
		if view.AtCapacity || view.Relays[0].Enabled || !slices.Equal(saved.ActiveRelays, doc.ActiveRelays[1:]) {
			t.Fatal("ambiguous selection changed the order or occupied a slot")
		}
		intent, err := ShareIntent(saved, nil)
		if err != nil || intent.Mode() != relayprofile.Planned || len(intent.Candidates()) != relayprofile.MaximumEndpoints-1 {
			t.Fatal("automatic planning lost capacity", err)
		}
		for i, p := range intent.Candidates() {
			if p.PublicURL != doc.ActiveRelays[i+1] || p.AccessKey != "healthy" {
				t.Fatal("healthy credential changed")
			}
		}
		saved.ConfiguredOnly = true
		intent, err = ShareIntent(saved, nil)
		if err != nil || intent.Mode() != relayprofile.ConfiguredOnly || intent.CommunityAllowed() || len(intent.Candidates()) != relayprofile.MaximumEndpoints-1 {
			t.Fatal("selected mode widened", err)
		}
		intent, err = ShareIntent(saved, []string{doc.ActiveRelays[1]})
		if err != nil || intent.Mode() != relayprofile.Explicit || len(intent.Candidates()) != 1 || intent.Candidates()[0].AccessKey != "healthy" {
			t.Fatal("unrelated override blocked", err)
		}
	}
}

func TestSavedPathCannotTransferAuthority(t *testing.T) {
	const raw = "https://relay.example/é%2Fx?route=secret"
	const explicit = "https://relay.example/%C3%A9%2Fx?route=secret"
	const previous = "https://relay.example/%C3%A9/x?route=secret"
	saved, err := Decode(strings.NewReader(fmt.Sprintf(
		`{"profiles":[{"url":%q,"access_key":"old","console_url":"https://console.example"}],"active_relays":[%q],"configured_relays_only":true}`, raw, raw)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ShareIntent(saved, nil); !errors.Is(err, relayprofile.ErrCandidatesRequired) || !errors.Is(err, ErrRelayReauthorization) {
		t.Fatal("selected mode silently fell back", err)
	}
	if err := saved.Preferences("").ValidateRelaySwitch(raw); !errors.Is(err, ErrRelayReauthorization) {
		t.Fatal("switch accepted an ambiguous grant or lost the recovery reason", err)
	}
	for _, address := range []string{raw, explicit} {
		if _, err = ShareIntent(saved, []string{address}); !errors.Is(err, ErrRelayReauthorization) || strings.Contains(err.Error(), "secret") {
			t.Fatal("explicit override reused old grant", err)
		}
		if err = saved.SetEnabled(address, true); !errors.Is(err, ErrRelayReauthorization) {
			t.Fatal("enable reused old grant", err)
		}
		if _, err = saved.RefreshMetadata(relayprofile.Candidate{PublicURL: address}); !errors.Is(err, ErrRelayReauthorization) {
			t.Fatal("discovery rebound old grant", err)
		}
	}
	selection, err := SelectRelays(saved, []string{previous})
	if err != nil || len(selection) != 1 || selection[0].AccessKey != "" {
		t.Fatal("another route inherited a credential", err)
	}
	data, err := Encode(saved)
	if err != nil {
		t.Fatal(err)
	}
	saved, err = Decode(bytes.NewReader(data))
	if err != nil || saved.Profiles[0].PublicURL != raw || saved.Profiles[0].AccessKey != "old" || len(saved.ActiveRelays) != 0 {
		t.Fatal("saving rewrote an existing grant", err)
	}
	fresh, err := saved.ReplaceIdentity(saved.CredentialProfile(raw, "new"))
	if err != nil || fresh.Profiles[0].PublicURL != explicit || fresh.Profiles[0].ConsoleURL != "" || len(fresh.ActiveRelays) != 0 {
		t.Fatal("replacement inherited stale metadata or selection", err)
	}
	if err := fresh.Preferences("").ValidateRelaySwitch(explicit); err != nil {
		t.Fatal("fresh authorization did not allow a one-share override", err)
	}
	if err = fresh.SetEnabled(raw, true); err != nil {
		t.Fatal(err)
	}
	data, err = Encode(fresh)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err = Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	selection, err = SelectRelays(fresh, nil)
	if err != nil || len(selection) != 1 || selection[0].PublicURL != explicit || selection[0].AccessKey != "new" {
		t.Fatal("new authorization did not survive reload", err)
	}
	if err = saved.RemoveRelay(raw); err != nil || len(saved.Profiles) != 0 {
		t.Fatal("disabled profile could not be removed", err)
	}
}

func TestSavedRoutingQueryNeedsAnExplicitPathEvenWithoutKey(t *testing.T) {
	const raw = "https://relay.example/a{x}%2Fx?ticket=private"
	saved, err := Decode(strings.NewReader(fmt.Sprintf(`{"profiles":[{"url":%q}],"active_relays":[%q]}`, raw, raw)))
	if err != nil {
		t.Fatal(err)
	}
	intent, err := ShareIntent(saved, nil)
	if err != nil || intent.Mode() != relayprofile.Planned || len(intent.Candidates()) != 0 {
		t.Fatal("private routing query was retargeted", err)
	}
	if _, err := ShareIntent(saved, []string{raw}); !errors.Is(err, ErrRelayReauthorization) {
		t.Fatal("override sent routing query", err)
	}
}
