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

func isSOAPFault(err error, code uint16) bool {
	fault, ok := errors.AsType[*SOAPFault](err)
	return ok && fault.Code == code
}

func soapFailure(code string) *http.Response {
	response := soapEnvelope("<Fault><detail><UPnPError><errorCode>" + code + "</errorCode></UPnPError></detail></Fault>")
	response.StatusCode = http.StatusInternalServerError
	return response
}

func readSOAPRequest(t *testing.T, req *http.Request) (string, map[string]string) {
	t.Helper()
	_, action, _ := strings.Cut(req.Header.Get("SOAPAction"), "#")
	message, err := readSOAP(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(action, "\""), message.fields
}

func TestUPnPAlternatePortLifecycle(t *testing.T) {
	for _, kind := range []string{WANIPv1, WANPPP, WANIPv2} {
		t.Run(kind, func(t *testing.T) {
			req := request()
			req.Endpoint.Local = netip.MustParseAddrPort("192.168.1.2:65535")
			req.Endpoint.Protocol = r.TCP
			var adds, verifications, deletes, anys int
			var checked, assigned string
			client := UPnP{Service: service(kind), HTTP: func(httpReq *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, httpReq)
				port := args["NewExternalPort"]
				if action != "GetExternalIPAddress" && args["NewProtocol"] != "TCP" {
					t.Fatal(args)
				}
				switch action {
				case "GetExternalIPAddress":
					return soapReply(httpReq, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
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
						if err != nil || alt < 49152 || alt == 65535 || port != checked {
							t.Fatal(port, err)
						}
						assigned = port
					}
				case "GetSpecificPortMappingEntry":
					if adds == 1 {
						checked = port
						return soapFailure("714"), nil
					}
					verifications++
					if port != assigned {
						t.Fatal(port, assigned)
					}
					return soapReply(httpReq, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>65535</NewInternalPort><NewEnabled>1</NewEnabled><NewLeaseDuration>120</NewLeaseDuration>"), nil
				case "DeletePortMapping":
					deletes++
				default:
					t.Fatal(action)
				}
				if port != assigned {
					t.Fatal(action, port, assigned)
				}
				return soapReply(httpReq, ""), nil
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
	faultWithOKStatus := func(code string) func() (*http.Response, error) {
		return func() (*http.Response, error) {
			resp := soapFailure(code)
			resp.StatusCode = http.StatusOK
			return resp, nil
		}
	}
	for _, tc := range []struct {
		name        string
		kind        string
		failure     func() (*http.Response, error)
		wantActions []string
		code        uint16
	}{
		{"authorization", WANIPv2, func() (*http.Response, error) { return soapFailure("606"), nil }, []string{"AddAnyPortMapping"}, 606},
		{"http unauthorized", WANIPv2, func() (*http.Response, error) {
			resp := soapEnvelope("")
			resp.StatusCode = http.StatusUnauthorized
			return resp, nil
		}, []string{"AddAnyPortMapping"}, 0},
		{"timeout", WANIPv2, func() (*http.Response, error) { return nil, context.DeadlineExceeded }, []string{"AddAnyPortMapping"}, 0},
		{"unexpected 727 on automatic action", WANIPv2, func() (*http.Response, error) { return soapFailure("727"), nil }, []string{"AddAnyPortMapping"}, 727},
		{"conflict with contradictory HTTP status", WANIPv2, faultWithOKStatus("729"), []string{"AddAnyPortMapping"}, 0},
		{"ambiguous automatic port rejection", WANIPv2, faultWithOKStatus("601"), []string{"AddAnyPortMapping"}, 0},
		{"ambiguous fixed port rejection", WANIPv1, faultWithOKStatus("601"), []string{"AddPortMapping", "GetSpecificPortMappingEntry"}, 0},
		{"missing port", WANIPv2, func() (*http.Response, error) { return soapSuccess("AddAnyPortMapping", ""), nil }, []string{"AddAnyPortMapping"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testUPnPRoute()
			var actions []string
			auto := AutoUPnP{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(tc.kind), service(WANPPP)})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					if action == "GetExternalIPAddress" {
						return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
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
		{"AddPortMapping", "725", true},
		{"AddPortMapping", "728", true},
		{"AddPortMapping", "718", true},
		{"AddPortMapping", "606", false},
		{"AddPortMapping", "501", false},
		{"GetSpecificPortMappingEntry", "401", false},
		{"GetSpecificPortMappingEntry", "601", false},
		{"GetSpecificPortMappingEntry", "727", false},
		{"GetSpecificPortMappingEntry", "729", false},
		{"DeletePortMapping", "729", false},
	} {
		t.Run(tc.failedAction+tc.code, func(t *testing.T) {
			route := testUPnPRoute()
			alternative := service(WANPPP)
			alternative.URL = "http://192.168.1.1/ppp"
			used, failed := false, false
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
						failed = true
						return soapFailure(tc.code), nil
					}
					if action == "GetSpecificPortMappingEntry" && tc.failedAction == "DeletePortMapping" {
						return installedMapping("0"), nil
					}
					return successfulMapping(req), nil
				},
			}
			_, err := auto.Create(t.Context(), request())
			if !failed || used != tc.wantAlternative || (err == nil) != tc.wantAlternative {
				t.Fatal(failed, used, err)
			}
		})
	}
}

func TestUPnPRenewalRejectionNeverMovesPort(t *testing.T) {
	for _, code := range []string{"601", "718", "727", "729"} {
		t.Run(code, func(t *testing.T) {
			client := UPnP{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				if action == "AddAnyPortMapping" {
					return soapReply(req, "<NewReservedPort>53535</NewReservedPort>"), nil
				}
				return successfulMapping(req), nil
			}}
			lease, err := client.Create(t.Context(), request())
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			client.HTTP = func(req *http.Request) (*http.Response, error) {
				calls++
				action, args := readSOAPRequest(t, req)
				if action != "AddPortMapping" || args["NewExternalPort"] != "53535" {
					t.Fatal(action, args)
				}
				return soapFailure(code), nil
			}
			_, err = client.Renew(t.Context(), request(), lease)
			if calls != 1 || !errors.Is(err, r.ErrUnavailable) || errors.Is(err, r.ErrLeaseLost) {
				t.Fatal(calls, err)
			}
		})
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
			return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
		case "AddPortMapping":
			if args["NewExternalPort"] == "4000" {
				return soapFailure("718"), nil
			}
			installed = args["NewExternalPort"]
		case "GetSpecificPortMappingEntry":
			if installed == "" {
				return soapFailure("714"), nil
			}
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
		return soapReply(req, ""), nil
	}}
	_, err := client.Create(ctx, request())
	if !errors.Is(err, r.ErrLeaseLost) || installed == "" || deleted != installed {
		t.Fatal(err, installed, deleted)
	}
}

func TestAutoUPnPContinuesAfterRefusedPortReservation(t *testing.T) {
	type rejection struct{ action, code string }
	for _, tc := range []struct {
		name, serviceType string
		rejections        []rejection
	}{
		{"fixed port argument out of range", WANIPv1, []rejection{{"AddPortMapping", "601"}}},
		{"automatic port argument out of range", WANIPv2, []rejection{{"AddAnyPortMapping", "601"}}},
		{"same port required after conflict", WANIPv1, []rejection{{"AddPortMapping", "718"}, {"GetSpecificPortMappingEntry", "714"}, {"AddPortMapping", "724"}}},
		{"external wildcard required", WANIPv1, []rejection{{"AddPortMapping", "727"}}},
		{"no ports available", WANIPv2, []rejection{{"AddAnyPortMapping", "728"}}},
		{"automatic port conflicts with another mechanism", WANIPv2, []rejection{{"AddAnyPortMapping", "729"}}},
		{"fixed port conflicts with another mechanism", WANIPv2, []rejection{{"AddAnyPortMapping", "401"}, {"AddPortMapping", "729"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testUPnPRoute()
			other := service(WANPPP)
			other.URL = "http://192.168.1.1/ppp"
			remaining := tc.rejections
			client := AutoUPnP{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(tc.serviceType), other})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					if req.URL.String() == other.URL || action == "GetExternalIPAddress" {
						return successfulMapping(req), nil
					}
					if len(remaining) == 0 || action != remaining[0].action {
						t.Fatalf("unexpected %s, remaining rejections %v", action, remaining)
					}
					fault := remaining[0]
					remaining = remaining[1:]
					return soapFailure(fault.code), nil
				},
			}
			lease, err := client.Create(t.Context(), request())
			if err != nil || lease.Token.(autoToken).service.URL != other.URL || len(remaining) != 0 {
				t.Fatal(lease, err, remaining)
			}
		})
	}
}
