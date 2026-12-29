package upnp

import (
	"errors"
	"net/http"
	"net/netip"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestParseUPnPBool(t *testing.T) {
	for _, tc := range []struct {
		inputs []string
		value  bool
		valid  bool
	}{
		{[]string{"1", "true", "True", "TRUE", "yes", "Yes", "YES", " true "}, true, true},
		{[]string{"0", "false", "False", "FALSE", "no", "No", "NO", " no "}, false, true},
		{[]string{"", " ", "2", "enabled", "maybe", "t", "on"}, false, false},
	} {
		for _, raw := range tc.inputs {
			value, valid := parseUPnPBool(raw)
			if value != tc.value || valid != tc.valid {
				t.Errorf("parseUPnPBool(%q) = (%v, %v), want (%v, %v)", raw, value, valid, tc.value, tc.valid)
			}
		}
	}
}

func TestUPnPBooleanNewEnabledReadback(t *testing.T) {
	for _, tc := range []struct {
		enabled string
		want    r.LeaseStatus
	}{
		{"true", r.LeaseGranted},
		{"Yes", r.LeaseGranted},
		{"no", r.LeaseLost},
		{"enabled", r.LeaseLost},
	} {
		t.Run(tc.enabled, func(t *testing.T) {
			var marker string
			var deletes int
			client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				switch action {
				case "AddPortMapping":
					marker = args["NewPortMappingDescription"]
				case "GetSpecificPortMappingEntry":
					return mappingEntry("120", tc.enabled, marker), nil
				case "DeletePortMapping":
					deletes++
				}
				return successfulMapping(req), nil
			}}

			created := client.Create(t.Context(), request())
			if created.Status != tc.want {
				t.Fatalf("Create status=%v, want %v (err=%v)", created.Status, tc.want, created.Err)
			}
			if tc.want == r.LeaseLost {
				if !errors.Is(created.Err, r.ErrInvalidResponse) || deletes != 1 {
					t.Fatalf("expected rollback of invalid mapping, err=%v deletes=%d", created.Err, deletes)
				}
				return
			}
			if created.Err != nil || deletes != 0 {
				t.Fatalf("Create err=%v deletes=%d", created.Err, deletes)
			}
			renewed := client.Renew(t.Context(), request(), created.Lease)
			if renewed.Status != r.LeaseGranted || renewed.Err != nil || deletes != 0 {
				t.Fatalf("Renew status=%v err=%v deletes=%d", renewed.Status, renewed.Err, deletes)
			}
		})
	}
}

func TestUPnPBooleanFirewallStatus(t *testing.T) {
	req := request()
	req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4400")
	for _, tc := range []struct {
		enabled, allowed string
		wantErr          error
	}{
		{"yes", "Yes", nil},
		{"maybe", "yes", r.ErrUnavailable},
		{"yes", "maybe", r.ErrUnavailable},
	} {
		t.Run(tc.enabled+"/"+tc.allowed, func(t *testing.T) {
			client := Client{Service: ipv6Service(WANIPv6Firewall), HTTP: func(req *http.Request) (*http.Response, error) {
				return soapReply(req, "<FirewallEnabled>"+tc.enabled+"</FirewallEnabled><InboundPinholeAllowed>"+tc.allowed+"</InboundPinholeAllowed>"), nil
			}}
			got, err := client.probe(t.Context(), req)
			if !errors.Is(err, tc.wantErr) || isFirewallPolicyStop(err) {
				t.Fatalf("probe err=%v, want %v without policy stop", err, tc.wantErr)
			}
			if err == nil && got != req.Endpoint.Local.Addr() {
				t.Fatalf("probe address=%v, want %v", got, req.Endpoint.Local.Addr())
			}
		})
	}
}
