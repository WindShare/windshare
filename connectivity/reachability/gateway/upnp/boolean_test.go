package upnp

import (
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestUPnPBooleanNewEnabledReadback(t *testing.T) {
	enabledMapping := func(enabled, description string) *http.Response {
		body := "<NewLeaseDuration>120</NewLeaseDuration>" +
			"<NewInternalClient>192.168.1.2</NewInternalClient>" +
			"<NewInternalPort>4000</NewInternalPort>" +
			"<NewEnabled>" + enabled + "</NewEnabled>"
		if description != "" {
			body += "<NewPortMappingDescription>" + description + "</NewPortMappingDescription>"
		}
		return soapSuccess("GetSpecificPortMappingEntry", body)
	}

	t.Run("create and renew accept UPnP boolean true spellings", func(t *testing.T) {
		for _, raw := range []string{"1", "true", "True", "TRUE", "yes", "Yes", "YES", " true "} {
			t.Run(raw, func(t *testing.T) {
				var description string
				var actions []string
				client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
					action, args := readSOAPRequest(t, req)
					actions = append(actions, action)
					switch action {
					case "AddPortMapping":
						description = args["NewPortMappingDescription"]
						return soapReply(req, ""), nil
					case "GetSpecificPortMappingEntry":
						return enabledMapping(raw, description), nil
					}
					return successfulMapping(req), nil
				}}

				created := client.Create(t.Context(), request())
				if created.Status != r.LeaseGranted || created.Err != nil {
					t.Fatalf("Create(%q): status=%v err=%v actions=%v", raw, created.Status, created.Err, actions)
				}
				if slices.Contains(actions, "DeletePortMapping") {
					t.Fatalf("Create(%q) unexpectedly deleted valid mapping: actions=%v", raw, actions)
				}

				actions = nil
				renewed := client.Renew(t.Context(), request(), created.Lease)
				if renewed.Status != r.LeaseGranted || renewed.Err != nil {
					t.Fatalf("Renew(%q): status=%v err=%v actions=%v", raw, renewed.Status, renewed.Err, actions)
				}
				if slices.Contains(actions, "DeletePortMapping") {
					t.Fatalf("Renew(%q) unexpectedly deleted valid mapping: actions=%v", raw, actions)
				}
			})
		}
	})

	t.Run("create revokes disabled and malformed NewEnabled spellings", func(t *testing.T) {
		for _, raw := range []string{"0", "false", "False", "no", "No", "", "2", "enabled"} {
			t.Run(raw, func(t *testing.T) {
				var description string
				var actions []string
				client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
					action, args := readSOAPRequest(t, req)
					actions = append(actions, action)
					switch action {
					case "AddPortMapping":
						description = args["NewPortMappingDescription"]
						return soapReply(req, ""), nil
					case "GetSpecificPortMappingEntry":
						return enabledMapping(raw, description), nil
					}
					return successfulMapping(req), nil
				}}

				created := client.Create(t.Context(), request())
				if created.Status != r.LeaseLost || !errors.Is(created.Err, r.ErrInvalidResponse) {
					t.Fatalf("Create(%q): status=%v err=%v, want LeaseLost + ErrInvalidResponse", raw, created.Status, created.Err)
				}
				if !slices.Contains(actions, "DeletePortMapping") {
					t.Fatalf("Create(%q) did not roll back disabled/invalid mapping: actions=%v", raw, actions)
				}
			})
		}
	})
	t.Run("unconfirmed renewal retains lease for UPnP boolean true and drops for false", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			enabled  string
			wantLost bool
		}{
			{"true retains", "true", false},
			{"yes retains", "yes", false},
			{"false drops", "false", true},
			{"no drops", "no", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				renewing := false
				client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					switch action {
					case "AddPortMapping":
						if !renewing {
							return soapReply(req, ""), nil
						}
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					case "GetSpecificPortMappingEntry":
						if !renewing {
							return enabledMapping("true", ""), nil
						}
						return enabledMapping(tc.enabled, ""), nil
					}
					return successfulMapping(req), nil
				}}
				created := client.Create(t.Context(), request())
				if created.Status != r.LeaseGranted || created.Err != nil {
					t.Fatalf("Create: status=%v err=%v", created.Status, created.Err)
				}
				renewing = true
				renewed := client.Renew(t.Context(), request(), created.Lease)
				if (renewed.Status == r.LeaseLost) != tc.wantLost || (renewed.Retry == r.RetryWithBackoff) == tc.wantLost {
					t.Fatalf("Renew(%q): status=%v retry=%v err=%v wantLost=%v", tc.enabled, renewed.Status, renewed.Retry, renewed.Err, tc.wantLost)
				}
			})
		}
	})
}

func TestUPnPBooleanFirewallStatus(t *testing.T) {
	v6Req := request()
	v6Req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4400")
	v6Service := Service{
		URL:     "http://[fe80::1%251]:1900/ctl/IPv6FC",
		Type:    WANIPv6Firewall,
		Gateway: netip.MustParseAddr("fe80::1%1"),
		Egress:  v6Req.Endpoint.Egress,
	}

	for _, tc := range []struct {
		name    string
		enabled string
		allowed string
		wantOK  bool
		wantErr error
	}{
		{"yes/yes allows pinhole", "yes", "Yes", true, nil},
		{"no firewall disabled", "no", "yes", false, errFirewallDisabled},
		{"no inbound prohibited", "yes", "No", false, errInboundPinholeProhibited},
		{"invalid token unavailable", "maybe", "yes", false, r.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{Service: v6Service, HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				if action == "GetFirewallStatus" {
					return soapReply(req, "<FirewallEnabled>"+tc.enabled+"</FirewallEnabled><InboundPinholeAllowed>"+tc.allowed+"</InboundPinholeAllowed>"), nil
				}
				return successfulMapping(req), nil
			}}
			got, err := client.probe(t.Context(), v6Req)
			if tc.wantOK {
				if err != nil || got != v6Req.Endpoint.Local.Addr() {
					t.Fatalf("probe() = (%v, %v), want (%v, nil)", got, err, v6Req.Endpoint.Local.Addr())
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("probe() err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
