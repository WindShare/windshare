package upnp

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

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

// readSOAPRequestBody parses outgoing SOAP action requests emitted by
// Client.call for test assertions, keeping request decoding out of production
// SOAP response parsing.
func readSOAPRequestBody(reader io.Reader) (string, map[string]string, error) {
	data, err := readXMLBody(reader, "SOAP request")
	if err != nil {
		return "", nil, err
	}
	decoder := xml.NewDecoder(bytes.NewReader(data.content))
	var path []xml.Name
	var envelope, body bool
	var action string
	fields := make(map[string]string)
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) && len(path) == 0 && action != "" {
			return action, fields, nil
		}
		if err != nil {
			return "", nil, r.ErrInvalidResponse
		}
		switch v := token.(type) {
		case xml.StartElement:
			path = append(path, v.Name)
			switch len(path) {
			case 1:
				if envelope || v.Name.Local != "Envelope" || !matchesSOAPNamespace(v.Name) {
					return "", nil, r.ErrInvalidResponse
				}
				envelope = true
			case 2:
				if body || v.Name.Local != "Body" || !matchesSOAPNamespace(v.Name) {
					return "", nil, r.ErrInvalidResponse
				}
				body = true
			case 3:
				if action != "" {
					return "", nil, r.ErrInvalidResponse
				}
				action = v.Name.Local
			case 4:
				if _, exists := fields[v.Name.Local]; exists {
					return "", nil, r.ErrInvalidResponse
				}
				fields[v.Name.Local] = ""
			default:
				return "", nil, r.ErrInvalidResponse
			}
		case xml.EndElement:
			path = path[:len(path)-1]
		case xml.CharData:
			if len(path) == 4 {
				fields[path[3].Local] += strings.TrimSpace(string(v))
			}
		case xml.Directive:
			return "", nil, r.ErrInvalidResponse
		}
	}
}

func readSOAPRequest(t *testing.T, req *http.Request) (string, map[string]string) {
	t.Helper()
	action, fields, err := parseSOAPRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	return action, fields
}

func parseSOAPRequest(req *http.Request) (string, map[string]string, error) {
	_, action, _ := strings.Cut(req.Header.Get("SOAPAction"), "#")
	action = strings.TrimSuffix(action, "\"")
	bodyAction, fields, err := readSOAPRequestBody(req.Body)
	if err != nil {
		return "", nil, err
	}
	if bodyAction != action {
		return "", nil, fmt.Errorf("SOAPAction %q does not match request body action %q", action, bodyAction)
	}
	return action, fields, nil
}

func TestUPnPAlternatePortLifecycle(t *testing.T) {
	for _, kind := range []string{WANIPv1, WANPPP, WANIPv2} {
		t.Run(kind, func(t *testing.T) {
			req := request()
			req.Endpoint.Local = netip.MustParseAddrPort("192.168.1.2:65535")
			req.Endpoint.Protocol = r.TCP
			var adds, verifications, deletes, anys int
			var checked, assigned string
			client := Client{Service: service(kind), HTTP: func(httpReq *http.Request) (*http.Response, error) {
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
			leaseResult := client.Create(t.Context(), req)
			lease, err := leaseResult.Lease, leaseResult.Err
			if err != nil || assigned == "" || lease.External.String() != "8.8.8.8:"+assigned || lease.ResourceID != "upnp:6:"+assigned {
				t.Fatal(lease, err)
			}
			renewedResult := client.Renew(t.Context(), req, lease)
			renewed, err := renewedResult.Lease, renewedResult.Err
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
		{"http forbidden", WANIPv1, func() (*http.Response, error) {
			resp := soapEnvelope("")
			resp.StatusCode = http.StatusForbidden
			return resp, nil
		}, []string{"AddPortMapping"}, 0},
		{"http service unavailable", WANIPv2, func() (*http.Response, error) {
			resp := soapEnvelope("")
			resp.StatusCode = http.StatusServiceUnavailable
			return resp, nil
		}, []string{"AddAnyPortMapping"}, 0},
		{"timeout", WANIPv2, func() (*http.Response, error) { return nil, context.DeadlineExceeded }, []string{"AddAnyPortMapping"}, 0},
		{"conflict with contradictory HTTP status", WANIPv2, faultWithOKStatus("729"), []string{"AddAnyPortMapping"}, 0},
		{"action failed with contradictory HTTP status", WANIPv1, faultWithOKStatus("501"), []string{"AddPortMapping", "GetSpecificPortMappingEntry"}, 0},
		{"automatic port action failed with contradictory HTTP status", WANIPv2, faultWithOKStatus("501"), []string{"AddAnyPortMapping"}, 0},
		{"ambiguous automatic port rejection", WANIPv2, faultWithOKStatus("601"), []string{"AddAnyPortMapping"}, 0},
		{"ambiguous fixed port rejection", WANIPv1, faultWithOKStatus("601"), []string{"AddPortMapping", "GetSpecificPortMappingEntry"}, 0},
		{"missing port", WANIPv2, func() (*http.Response, error) { return soapSuccess("AddAnyPortMapping", ""), nil }, []string{"AddAnyPortMapping"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testUPnPRoute()
			var actions []string
			auto := Auto{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
					publish.offer(service(tc.kind), service(WANPPP))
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
			err := auto.Create(t.Context(), request()).Err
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

func TestAutoUPnPContinuesAfterExplicitRejection(t *testing.T) {
	for _, tc := range []struct {
		failedAction    string
		code            string
		wantAlternative bool
	}{
		{"GetExternalIPAddress", "401", true},
		{"GetExternalIPAddress", "606", false},
		{"AddPortMapping", "401", true},
		{"AddPortMapping", "402", true},
		{"AddPortMapping", "501", true},
		{"AddPortMapping", "600", true},
		{"AddPortMapping", "602", true},
		{"AddPortMapping", "715", true},
		{"AddPortMapping", "716", true},
		{"AddPortMapping", "725", true},
		{"AddPortMapping", "728", true},
		{"AddPortMapping", "718", true},
		{"AddPortMapping", "606", false},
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
			auto := Auto{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
					publish.offer(service(WANIPv1), alternative)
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
			err := auto.Create(t.Context(), request()).Err
			if !failed || used != tc.wantAlternative || (err == nil) != tc.wantAlternative {
				t.Fatal(failed, used, err)
			}
		})
	}
}

func TestUPnPRenewalRejectionNeverMovesPort(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure func() *http.Response
	}{
		{"501", func() *http.Response { return soapFailure("501") }},
		{"601", func() *http.Response { return soapFailure("601") }},
		{"602", func() *http.Response { return soapFailure("602") }},
		{"718", func() *http.Response { return soapFailure("718") }},
		{"727", func() *http.Response { return soapFailure("727") }},
		{"729", func() *http.Response { return soapFailure("729") }},
		{"http 404", func() *http.Response { return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				if action == "AddAnyPortMapping" {
					return soapReply(req, "<NewReservedPort>53535</NewReservedPort>"), nil
				}
				return successfulMapping(req), nil
			}}
			leaseResult := client.Create(t.Context(), request())
			lease, err := leaseResult.Lease, leaseResult.Err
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
				return tc.failure(), nil
			}
			renewedResult := client.Renew(t.Context(), request(), lease)
			err = renewedResult.Err
			want := r.LeaseUnchanged
			if tc.name == "718" {
				want = r.LeaseLost
				ports := renewedResult.RejectedPorts
				if !errors.Is(err, r.ErrLeaseLost) || renewedResult.Outstanding != nil || renewedResult.DisputedPort != nil ||
					len(ports) != 1 || ports[0].ExternalPort != 53535 || ports[0].ServiceID != client.Service.URL || ports[0].CheckAbsent == nil {
					t.Fatal("rejection lost the assigned port or reported a possible write", renewedResult)
				}
			}
			if calls != 1 || !errors.Is(err, r.ErrUnavailable) || renewedResult.Status != want {
				t.Fatal(calls, err, renewedResult.Status)
			}
		})
	}
}

func TestUPnPAlternatePortInvalidLeaseCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var installed, deleted string
	client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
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
	err := client.Create(ctx, request()).Err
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
		{"fixed port invalid args", WANIPv1, []rejection{{"AddPortMapping", "402"}}},
		{"fixed port action failed", WANIPv1, []rejection{{"AddPortMapping", "501"}}},
		{"fixed port argument out of range", WANIPv1, []rejection{{"AddPortMapping", "601"}}},
		{"automatic port invalid args", WANIPv2, []rejection{{"AddAnyPortMapping", "402"}}},
		{"automatic port action failed then fixed port rejected", WANIPv2, []rejection{{"AddAnyPortMapping", "501"}, {"AddPortMapping", "501"}}},
		{"automatic port argument out of range", WANIPv2, []rejection{{"AddAnyPortMapping", "601"}}},
		{"optional automatic action not implemented then fixed port rejected", WANIPv2, []rejection{{"AddAnyPortMapping", "602"}, {"AddPortMapping", "602"}}},
		{"automatic port external wildcard required", WANIPv2, []rejection{{"AddAnyPortMapping", "727"}}},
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
			client := Auto{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
					publish.offer(service(tc.serviceType), other)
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
			leaseResult := client.Create(t.Context(), request())
			lease, err := leaseResult.Lease, leaseResult.Err
			if err != nil || lease.Token.(autoToken).service.URL != other.URL || len(remaining) != 0 {
				t.Fatal(lease, err, remaining)
			}
		})
	}
}

func TestUPnPAddAnyRejectionFallsBackToFixedPort(t *testing.T) {
	for _, code := range []string{"401", "501", "602"} {
		t.Run("soap-"+code, func(t *testing.T) {
			var actions []string
			var fallbackEvents []r.Event
			client := Client{
				Service: service(WANIPv2),
				Observe: func(event r.Event) {
					if event.Kind == "upnp-add-port-fallback" {
						fallbackEvents = append(fallbackEvents, event)
					}
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					actions = append(actions, action)
					if action == "AddAnyPortMapping" {
						return soapFailure(code), nil
					}
					return successfulMapping(req), nil
				},
			}
			leaseResult := client.Create(t.Context(), request())
			lease, err := leaseResult.Lease, leaseResult.Err
			want := []string{"GetExternalIPAddress", "AddAnyPortMapping", "AddPortMapping", "GetSpecificPortMappingEntry"}
			wantCode, parseErr := strconv.ParseUint(code, 10, 16)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			if err != nil || lease.External.String() != "8.8.8.8:4000" || !slices.Equal(actions, want) {
				t.Fatal(lease, actions, err)
			}
			if len(fallbackEvents) != 1 || !isSOAPFault(fallbackEvents[0].Error, uint16(wantCode)) {
				t.Fatal(fallbackEvents)
			}
		})
	}
}

func TestUPnPAddAnyActionFailedFallbackRetriesPortConflict(t *testing.T) {
	var checked, assigned string
	client := Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
		action, args := readSOAPRequest(t, req)
		switch action {
		case "GetExternalIPAddress":
			return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
		case "AddAnyPortMapping":
			return soapFailure("501"), nil
		case "AddPortMapping":
			if args["NewExternalPort"] == "4000" {
				return soapFailure("718"), nil
			}
			if args["NewExternalPort"] != checked {
				t.Fatal(args["NewExternalPort"], checked)
			}
			assigned = args["NewExternalPort"]
			return soapReply(req, ""), nil
		case "GetSpecificPortMappingEntry":
			if assigned == "" {
				checked = args["NewExternalPort"]
				return soapFailure("714"), nil
			}
			if args["NewExternalPort"] != assigned {
				t.Fatal(args["NewExternalPort"], assigned)
			}
			return successfulMapping(req), nil
		default:
			t.Fatal(action)
			return nil, nil
		}
	}}
	leaseResult := client.Create(t.Context(), request())
	lease, err := leaseResult.Lease, leaseResult.Err
	if err != nil || assigned == "" || assigned == "4000" || lease.External.String() != "8.8.8.8:"+assigned {
		t.Fatal(lease, assigned, err)
	}
}

func TestAutoUPnPServiceRejectionDiscardsCachedService(t *testing.T) {
	httpStatus := func(code int) func() *http.Response {
		return func() *http.Response {
			return &http.Response{StatusCode: code, Body: http.NoBody}
		}
	}
	for _, tc := range []struct {
		name        string
		serviceType string
		local       string
		action      string
		failure     func() *http.Response
	}{
		{"fixed port HTTP 404", WANIPv1, "192.168.1.2:4000", "AddPortMapping", httpStatus(http.StatusNotFound)},
		{"fixed port HTTP 405", WANIPv1, "192.168.1.2:4000", "AddPortMapping", httpStatus(http.StatusMethodNotAllowed)},
		{"fixed port HTTP 501", WANIPv1, "192.168.1.2:4000", "AddPortMapping", httpStatus(http.StatusNotImplemented)},
		{"automatic port HTTP 404", WANIPv2, "192.168.1.2:4000", "AddAnyPortMapping", httpStatus(http.StatusNotFound)},
		{"automatic port SOAP 727", WANIPv2, "192.168.1.2:4000", "AddAnyPortMapping", func() *http.Response { return soapFailure("727") }},
		{"fixed port SOAP 602", WANIPv1, "192.168.1.2:4000", "AddPortMapping", func() *http.Response { return soapFailure("602") }},
		{"pinhole HTTP 404", WANIPv6Firewall, "[2606:4700::1]:4000", "AddPinhole", httpStatus(http.StatusNotFound)},
		{"pinhole HTTP 405", WANIPv6Firewall, "[2606:4700::1]:4000", "AddPinhole", httpStatus(http.StatusMethodNotAllowed)},
		{"pinhole HTTP 501", WANIPv6Firewall, "[2606:4700::1]:4000", "AddPinhole", httpStatus(http.StatusNotImplemented)},
		{"pinhole SOAP 602", WANIPv6Firewall, "[2606:4700::1]:4000", "AddPinhole", func() *http.Response { return soapFailure("602") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testUPnPRoute()
			primary := service(tc.serviceType)
			backup := service(WANPPP)
			backup.URL = "http://192.168.1.1/backup"
			if tc.serviceType == WANIPv6Firewall {
				route = firewallRoute()
				primary = ipv6Service(WANIPv6Firewall)
				backup = ipv6Service(WANIPv6Firewall)
				backup.URL = "http://[fe80::1]/backup"
			}
			var mu sync.Mutex
			var phase int
			var primaryPostFailure []string
			auto := Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
				discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
					publish.offer(primary, backup)
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, _ := readSOAPRequest(t, req)
					if req.URL.String() == primary.URL {
						mu.Lock()
						if phase >= 2 {
							primaryPostFailure = append(primaryPostFailure, action)
						}
						reject := phase == 1 && action == tc.action
						if reject {
							phase = 2
						}
						mu.Unlock()
						if reject {
							return tc.failure(), nil
						}
					}
					if action == "AddAnyPortMapping" {
						return soapReply(req, "<NewReservedPort>4000</NewReservedPort>"), nil
					}
					return successfulMapping(req), nil
				},
			}
			req := request()
			req.Endpoint.Local = netip.MustParseAddrPort(tc.local)
			if err := auto.Create(t.Context(), req).Err; err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			phase = 1
			mu.Unlock()
			req.Endpoint.Protocol = r.TCP
			leaseResult := auto.Create(t.Context(), req)
			lease, err := leaseResult.Lease, leaseResult.Err
			if err != nil || lease.Token.(autoToken).service.URL != backup.URL {
				t.Fatal(lease, err)
			}
			// Neither readback during fallback nor a follow-up UDP request should touch the evicted service.
			req.Endpoint.Protocol = r.UDP
			leaseResult = auto.Create(t.Context(), req)
			lease, err = leaseResult.Lease, leaseResult.Err
			mu.Lock()
			touched := slices.Clone(primaryPostFailure)
			mu.Unlock()
			if err != nil || lease.Token.(autoToken).service.URL != backup.URL || len(touched) != 0 {
				t.Fatal(lease, touched, err)
			}
		})
	}
}

func TestUPnPAlternateProbeInterruptDoesNotWrapUnsent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout bool
		wantErr error
	}{
		{"canceled", false, context.Canceled},
		{"deadline exceeded", true, context.DeadlineExceeded},
	} {
		for _, mode := range []string{"client", "auto"} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var (
						mu           sync.Mutex
						events       []string
						actions      []string
						backupWrites int
					)
					observe := func(event r.Event) {
						mu.Lock()
						events = append(events, event.Kind)
						mu.Unlock()
					}
					ctx := t.Context()
					var cancel context.CancelFunc
					if tc.timeout {
						ctx, cancel = context.WithTimeout(ctx, r.DefaultOperationTimeout/4)
					} else {
						ctx, cancel = context.WithCancel(ctx)
					}
					defer cancel()

					primary := service(WANIPv1)
					backup := service(WANPPP)
					backup.URL = "http://192.168.1.1/backup"
					httpDo := func(req *http.Request) (*http.Response, error) {
						action, _ := readSOAPRequest(t, req)
						if req.URL.String() == backup.URL {
							if action != "GetExternalIPAddress" {
								mu.Lock()
								backupWrites++
								mu.Unlock()
							}
							return successfulMapping(req), nil
						}
						mu.Lock()
						actions = append(actions, action)
						mu.Unlock()
						switch action {
						case "GetExternalIPAddress":
							return successfulMapping(req), nil
						case "AddPortMapping":
							return soapFailure("718"), nil
						case "GetSpecificPortMappingEntry":
							if !tc.timeout {
								cancel()
							}
							<-req.Context().Done()
							return nil, req.Context().Err()
						default:
							t.Errorf("unexpected action %s", action)
							return nil, r.ErrInvalid
						}
					}

					var result r.LeaseResult
					if mode == "client" {
						client := Client{Service: primary, HTTP: httpDo, Observe: observe}
						result = client.Create(ctx, request())
					} else {
						route := testUPnPRoute()
						auto := Auto{
							Gateway: route.gateway,
							Egress:  route.egress,
							Observe: observe,
							discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
								publish.offer(primary, backup)
								return nil
							},
							HTTP: httpDo,
						}
						result = auto.Create(ctx, request())
					}
					if len(result.RejectedPorts) != 1 || result.RejectedPorts[0].ExternalPort != 4000 || result.Outstanding != nil {
						t.Fatal("interruption lost the rejected port or invented a write", result)
					}
					err := result.Err
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("err = %v, want %v", err, tc.wantErr)
					}
					if errors.Is(err, errRequestNotSent) || strings.Contains(err.Error(), errRequestNotSent.Error()) {
						t.Fatalf("interrupted vacancy probe wrapped errRequestNotSent: %v", err)
					}
					mu.Lock()
					gotActions := slices.Clone(actions)
					gotEvents := slices.Clone(events)
					gotBackupWrites := backupWrites
					mu.Unlock()
					wantActions := []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}
					if !slices.Equal(gotActions, wantActions) {
						t.Fatalf("actions = %v, want %v", gotActions, wantActions)
					}
					if gotBackupWrites != 0 {
						t.Fatalf("backup WAN received %d writes after interrupt", gotBackupWrites)
					}
					for _, forbidden := range []string{"upnp-write-unconfirmed", "upnp-write-not-sent", "upnp-alternate-port-skipped"} {
						if slices.Contains(gotEvents, forbidden) {
							t.Fatalf("unexpected trace event %q in %v", forbidden, gotEvents)
						}
					}
				})
			})
		}
	}
}

func TestAutoUPnPConflictFallbackTracesAndKeepsService(t *testing.T) {
	for _, tc := range []struct {
		name           string
		probeVacant    bool
		wantEventKinds []string
	}{
		{"alternate occupied", false, []string{"upnp-alternate-port-skipped", "upnp-mapping-conflict"}},
		{"alternate also conflicted", true, []string{"upnp-port-conflict-retry", "upnp-mapping-conflict"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testUPnPRoute()
			primary := service(WANIPv1)
			backup := service(WANPPP)
			backup.URL = "http://192.168.1.1/backup"
			var (
				mu          sync.Mutex
				events      []string
				conflictTCP bool
				scans       atomic.Int32
			)
			auto := Auto{
				Gateway: route.gateway,
				Egress:  route.egress,
				Observe: func(event r.Event) {
					mu.Lock()
					if conflictTCP {
						events = append(events, event.Kind)
					}
					mu.Unlock()
				},
				discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
					scans.Add(1)
					publish.offer(primary, backup)
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, args := readSOAPRequest(t, req)
					if req.URL.String() == backup.URL || action == "GetExternalIPAddress" {
						return successfulMapping(req), nil
					}
					if args["NewProtocol"] == "TCP" {
						switch action {
						case "AddPortMapping":
							return soapFailure("718"), nil
						case "GetSpecificPortMappingEntry":
							if tc.probeVacant {
								return soapFailure("714"), nil
							}
							return foreignMapping(), nil
						}
					}
					return successfulMapping(req), nil
				},
			}
			// Prime the cache with primary for UDP.
			req := request()
			if result := auto.Create(t.Context(), req); result.Err != nil || result.Lease.Token.(autoToken).service.URL != primary.URL {
				t.Fatalf("prime lease=%v err=%v", result.Lease, result.Err)
			}
			mu.Lock()
			conflictTCP = true
			mu.Unlock()
			req.Endpoint.Protocol = r.TCP
			leaseResult := auto.Create(t.Context(), req)
			lease, err := leaseResult.Lease, leaseResult.Err
			if err != nil || lease.Token.(autoToken).service.URL != backup.URL {
				t.Fatalf("fallback lease=%v err=%v", lease, err)
			}
			mu.Lock()
			gotEvents := slices.Clone(events)
			conflictTCP = false
			mu.Unlock()
			if !slices.Equal(gotEvents, tc.wantEventKinds) {
				t.Fatalf("events = %v, want %v", gotEvents, tc.wantEventKinds)
			}
			// A subsequent UDP request must reuse the cached primary without rescanning.
			if result := auto.Create(t.Context(), request()); result.Err != nil || result.Lease.Token.(autoToken).service.URL != primary.URL || scans.Load() != 2 {
				t.Fatalf("post-conflict UDP lease=%v scans=%d err=%v", result.Lease, scans.Load(), result.Err)
			}
		})
	}
}
