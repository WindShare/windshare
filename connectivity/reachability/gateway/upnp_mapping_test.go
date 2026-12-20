package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func foreignMapping() *http.Response {
	return soapSuccess("GetSpecificPortMappingEntry", "<NewLeaseDuration>120</NewLeaseDuration><NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>6000</NewInternalPort><NewEnabled>1</NewEnabled>")
}

func TestUPnPAlternateRequiresConfirmedVacancy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lookup func() (*http.Response, error)
	}{
		{"another local listener", func() (*http.Response, error) { return foreignMapping(), nil }},
		{"unknown", func() (*http.Response, error) { return nil, io.ErrUnexpectedEOF }},
		{"denied", func() (*http.Response, error) { return soapFailure("606"), nil }},
		{"contradictory status", func() (*http.Response, error) {
			resp := soapFailure("714")
			resp.StatusCode = http.StatusOK
			return resp, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var actions []string
			client := UPnP{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				actions = append(actions, action)
				switch action {
				case "GetExternalIPAddress":
					return successfulMapping(req), nil
				case "AddPortMapping":
					return soapFailure("718"), nil
				case "GetSpecificPortMappingEntry":
					if args["NewExternalPort"] == "4000" {
						t.Fatal("checked the original port")
					}
					return tc.lookup()
				default:
					t.Fatal(action)
					return nil, nil
				}
			}}
			_, err := client.Create(t.Context(), request())
			if err == nil || !slices.Equal(actions, []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}) {
				t.Fatal(actions, err)
			}
		})
	}
}

func TestAutoUPnPReconcilesUncertainFixedPort(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		reply                 func() (*http.Response, error)
		wantLease, wantDelete bool
	}{
		{"matching finite rule", func() (*http.Response, error) { return installedMapping("120"), nil }, true, false},
		{"matching permanent rule", func() (*http.Response, error) { return installedMapping("0"), nil }, false, true},
		{"different listener", func() (*http.Response, error) { return foreignMapping(), nil }, false, false},
		{"missing", func() (*http.Response, error) { return soapFailure("714"), nil }, false, false},
		{"unreadable", func() (*http.Response, error) { return nil, io.ErrUnexpectedEOF }, false, false},
		{"read action rejected", func() (*http.Response, error) { return soapFailure("401"), nil }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testUPnPRoute()
			var actions []string
			auto := AutoUPnP{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(WANIPv1), service(WANPPP)})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, args := readSOAPRequest(t, req)
					actions = append(actions, action)
					if action != "GetExternalIPAddress" && args["NewExternalPort"] != "4000" {
						t.Fatal(args)
					}
					switch action {
					case "AddPortMapping":
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					case "GetSpecificPortMappingEntry":
						return tc.reply()
					default:
						return successfulMapping(req), nil
					}
				},
			}
			lease, err := auto.Create(t.Context(), request())
			want := []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}
			if tc.wantDelete {
				want = append(want, "DeletePortMapping")
			}
			if !slices.Equal(actions, want) || (err == nil) != tc.wantLease || lease.External.IsValid() != tc.wantLease {
				t.Fatal(lease, err, actions)
			}
			if tc.wantDelete && !errors.Is(err, r.ErrLeaseLost) {
				t.Fatal(err)
			}
		})
	}
}

func TestUnconfirmedRenewalRequiresVerifiedLease(t *testing.T) {
	lease := r.Lease{External: netip.MustParseAddrPort("8.8.8.8:55001"), Lifetime: time.Minute}
	var actions []string
	client := UPnP{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
		action, args := readSOAPRequest(t, req)
		actions = append(actions, action)
		if args["NewExternalPort"] != "55001" {
			t.Fatal(args)
		}
		if action == "AddPortMapping" {
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}
		return installedMapping("90"), nil
	}}
	renewed, err := client.Renew(t.Context(), request(), lease)
	if err != nil || renewed.External != lease.External || renewed.Lifetime != 90*time.Second || !slices.Equal(actions, []string{"AddPortMapping", "GetSpecificPortMappingEntry"}) {
		t.Fatal(renewed, err, actions)
	}
}
