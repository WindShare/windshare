package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func soapFailure(code string) *http.Response {
	response := soapResponse("<Fault><detail><UPnPError><errorCode>" + code + "</errorCode></UPnPError></detail></Fault>")
	response.StatusCode = http.StatusInternalServerError
	return response
}

func readSOAPRequest(t *testing.T, req *http.Request) (string, map[string]string) {
	t.Helper()
	_, action, _ := strings.Cut(req.Header.Get("SOAPAction"), "#")
	values, err := xmlLeaves(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(action, "\""), values
}

func TestUPnPAlternatePortLifecycle(t *testing.T) {
	for _, kind := range []string{WANIPv1, WANPPP, WANIPv2} {
		t.Run(kind, func(t *testing.T) {
			req := request()
			req.Endpoint.Local = netip.MustParseAddrPort("192.168.1.2:65535")
			req.Endpoint.Protocol = r.TCP
			var adds, verifications, deletes, anys int
			var assigned string
			client := UPnP{Service: service(kind), HTTP: func(httpReq *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, httpReq)
				port := args["NewExternalPort"]
				if action != "GetExternalIPAddress" && args["NewProtocol"] != "TCP" {
					t.Fatal(args)
				}
				switch action {
				case "GetExternalIPAddress":
					return soapResponse("<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
				case "AddAnyPortMapping":
					anys++
					return soapFailure("401"), nil
				case "AddPortMapping":
					adds++
					if args["NewInternalClient"] != "192.168.1.2" || args["NewInternalPort"] != "65535" || args["NewLeaseDuration"] != "120" {
						t.Fatal(args)
					}
					if adds == 1 {
						if port != "65535" {
							t.Fatal(port)
						}
						return soapFailure("718"), nil
					}
					if adds == 2 {
						alt, err := strconv.ParseUint(port, 10, 16)
						if err != nil || alt < 49152 || alt == 65535 {
							t.Fatal(port, err)
						}
						assigned = port
					}
				case "GetSpecificPortMappingEntry":
					verifications++
					if port != assigned {
						t.Fatal(port, assigned)
					}
					return soapResponse("<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>65535</NewInternalPort><NewEnabled>1</NewEnabled><NewLeaseDuration>120</NewLeaseDuration>"), nil
				case "DeletePortMapping":
					deletes++
				default:
					t.Fatal(action)
				}
				if port != assigned {
					t.Fatal(action, port, assigned)
				}
				return soapResponse(""), nil
			}}
			lease, err := client.Create(t.Context(), req)
			if err != nil || assigned == "" || lease.External.String() != "8.8.8.8:"+assigned || lease.ResourceID != "upnp:6:"+assigned {
				t.Fatal(lease, err)
			}
			renewed, err := client.Renew(t.Context(), req, lease)
			if err != nil || renewed.External != lease.External {
				t.Fatal(renewed, err)
			}
			if err := client.Delete(t.Context(), req, renewed); err != nil {
				t.Fatal(err)
			}
			if adds != 3 || verifications != 2 || deletes != 1 || (kind == WANIPv2) != (anys == 1) {
				t.Fatal(adds, verifications, deletes, anys)
			}
		})
	}
}

func TestAutoUPnPFallbackOnlyOnExplicitRejection(t *testing.T) {
	for _, tc := range []struct {
		name        string
		kind        string
		failure     func() (*http.Response, error)
		wantActions []string
		code        uint16
	}{
		{"authorization", WANIPv2, func() (*http.Response, error) { return soapFailure("606"), nil }, []string{"AddAnyPortMapping"}, 606},
		{"permanent only", WANIPv1, func() (*http.Response, error) { return soapFailure("725"), nil }, []string{"AddPortMapping"}, 725},
		{"http unauthorized", WANIPv2, func() (*http.Response, error) {
			resp := soapResponse("")
			resp.StatusCode = http.StatusUnauthorized
			return resp, nil
		}, []string{"AddAnyPortMapping"}, 0},
		{"timeout", WANIPv2, func() (*http.Response, error) { return nil, context.DeadlineExceeded }, []string{"AddAnyPortMapping"}, 0},
		{"missing port", WANIPv2, func() (*http.Response, error) { return soapResponse(""), nil }, []string{"AddAnyPortMapping"}, 0},
		{"conflict exhausted", WANPPP, func() (*http.Response, error) { return soapFailure("718"), nil }, []string{"AddPortMapping", "AddPortMapping"}, 718},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testUPnPRoute()
			var actions []string
			auto := AutoUPnP{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(tc.kind), service(WANIPv1)})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					if action == "GetExternalIPAddress" {
						return soapResponse("<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
					}
					actions = append(actions, action)
					return tc.failure()
				},
			}
			_, err := auto.Create(t.Context(), request())
			if err == nil || !slices.Equal(actions, tc.wantActions) {
				t.Fatal(actions, err)
			}
			fault, ok := errors.AsType[*SOAPFault](err)
			if tc.code == 0 {
				if ok {
					t.Fatal(fault)
				}
			} else if !ok || fault.Code != tc.code || fault.StatusCode != 500 || fault.Action != actions[0] || !errors.Is(err, r.ErrUnavailable) {
				t.Fatal(err)
			}
		})
	}
}

func TestAutoUPnPContinuesOnlyAfterKnownServiceRejection(t *testing.T) {
	for _, tc := range []struct {
		failedAction    string
		code            string
		wantAlternative bool
	}{
		{"GetExternalIPAddress", "401", true},
		{"GetExternalIPAddress", "606", false},
		{"AddPortMapping", "401", true},
		{"GetSpecificPortMappingEntry", "401", false},
	} {
		t.Run(tc.failedAction+tc.code, func(t *testing.T) {
			route := testUPnPRoute()
			alternative := service(WANPPP)
			alternative.URL = "http://192.168.1.1/ppp"
			used := false
			auto := AutoUPnP{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(WANIPv1), alternative})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					if req.URL.String() == alternative.URL {
						used = true
					} else if action == tc.failedAction {
						return soapFailure(tc.code), nil
					}
					switch action {
					case "GetExternalIPAddress":
						return soapResponse("<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
					case "GetSpecificPortMappingEntry":
						return installedMapping("120"), nil
					}
					return soapResponse(""), nil
				},
			}
			_, err := auto.Create(t.Context(), request())
			if used != tc.wantAlternative || (err == nil) != tc.wantAlternative {
				t.Fatal(used, err)
			}
		})
	}
}

func TestUPnPRenewalConflictNeverMovesPort(t *testing.T) {
	count := 0
	client := UPnP{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
		count++
		action, args := readSOAPRequest(t, req)
		if action != "AddPortMapping" || args["NewExternalPort"] != "53535" {
			t.Fatal(action, args)
		}
		return soapFailure("718"), nil
	}}
	_, err := client.Renew(t.Context(), request(), r.Lease{External: netip.MustParseAddrPort("8.8.8.8:53535")})
	if count != 1 || !errors.Is(err, r.ErrUnavailable) || errors.Is(err, r.ErrLeaseLost) {
		t.Fatal(count, err)
	}
}

func TestUPnPAlternatePortInvalidLeaseCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var installed, deleted string
	client := UPnP{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
		action, args := readSOAPRequest(t, req)
		switch action {
		case "GetExternalIPAddress":
			return soapResponse("<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
		case "AddPortMapping":
			if args["NewExternalPort"] == "4000" {
				return soapFailure("718"), nil
			}
			installed = args["NewExternalPort"]
		case "GetSpecificPortMappingEntry":
			cancel()
			return installedMapping("300"), nil
		case "DeletePortMapping":
			if req.Context().Err() != nil {
				t.Fatal("cleanup canceled")
			}
			deleted = args["NewExternalPort"]
		default:
			return nil, io.ErrUnexpectedEOF
		}
		return soapResponse(""), nil
	}}
	_, err := client.Create(ctx, request())
	if !errors.Is(err, r.ErrLeaseLost) || installed == "" || deleted != installed {
		t.Fatal(err, installed, deleted)
	}
}
