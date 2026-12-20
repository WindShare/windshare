package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestUPnPRejectsAmbiguousWriteResponses(t *testing.T) {
	const start = "<Envelope><Body>"
	const end = "</Body></Envelope>"
	const code = "<errorCode>401</errorCode>"
	const fault = "<Fault><detail><UPnPError>" + code + "</UPnPError></detail></Fault>"
	const success = "<AddAnyPortMappingResponse><NewReservedPort>55555</NewReservedPort></AddAnyPortMappingResponse>"
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"http auth", 401, "<error>" + code + "</error>"},
		{"forbidden with SOAP body", 403, start + fault + end},
		{"success with extension", 200, start + "<AddAnyPortMappingResponse><NewReservedPort>55555</NewReservedPort><extra>" + code + "</extra></AddAnyPortMappingResponse>" + end},
		{"unscoped code", 500, start + code + end},
		{"http success with fault", 200, start + fault + end},
		{"mixed payload", 500, start + fault + success + end},
		{"wrong namespace", 500, start + strings.Replace(fault, "<UPnPError>", "<UPnPError xmlns=\"urn:other\">", 1) + end},
		{"duplicate code", 500, start + strings.Replace(fault, code, code+code, 1) + end},
		{"bad code", 500, start + strings.Replace(fault, "401", "4010", 1) + end},
		{"other action", 200, start + strings.ReplaceAll(success, "AddAnyPortMapping", "AddPortMapping") + end},
		{"truncated", 500, start + fault},
		{"empty", 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testUPnPRoute()
			var writes int
			auto := AutoUPnP{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(WANIPv2), service(WANPPP)})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
						return successfulMapping(req), nil
					}
					writes++
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				},
			}
			_, err := auto.Create(t.Context(), request())
			if _, ok := errors.AsType[*SOAPFault](err); ok || err == nil || writes != 1 {
				t.Fatal(writes, err)
			}
		})
	}
}

func TestUPnPRejectsUnrelatedPinholeFaultsOnHTTP200(t *testing.T) {
	for _, tc := range []struct{ action, code string }{
		{"AddPinhole", "704"},
		{"DeletePinhole", "704"},
		{"UpdatePinhole", "714"},
	} {
		response := soapFailure(tc.code)
		response.StatusCode = http.StatusOK
		_, err := decodeSOAPResponse(response, tc.action, WANIPv6Firewall)
		if !errors.Is(err, r.ErrInvalidResponse) || errors.Is(err, r.ErrLeaseLost) {
			t.Errorf("%s SOAP %s: expected ambiguous response, got %v", tc.action, tc.code, err)
		}
	}
}

func TestUPnPNamespacedFaultAndFallbackObservation(t *testing.T) {
	const fault = "<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns=\"" + upnpErrorNamespace + "\"><errorCode>401</errorCode></UPnPError></detail></s:Fault></s:Body></s:Envelope>"
	const address = "<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body><u:GetExternalIPAddressResponse xmlns:u=\"" + WANIPv2 + "\"><NewExternalIPAddress>8.8.8.8</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>"
	var events []r.Event
	route := testUPnPRoute()
	auto := AutoUPnP{Gateway: route.gateway, Egress: route.egress,
		Observe: func(event r.Event) { events = append(events, event) },
		discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
			publish([]Service{service(WANIPv2)})
			return nil
		},
		HTTP: func(req *http.Request) (*http.Response, error) {
			switch a := req.Header.Get("SOAPAction"); {
			case strings.Contains(a, "GetExternalIPAddress"):
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(address))}, nil
			case strings.Contains(a, "AddAnyPortMapping"):
				return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(fault))}, nil
			}
			return successfulMapping(req), nil
		},
	}
	req := request()
	if _, err := auto.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != "upnp-add-port-fallback" || events[0].Endpoint != req.Endpoint ||
		events[0].GatewayID != route.gateway.String() || !isSOAPFault(events[0].Error, soapInvalidAction) {
		t.Fatal(events)
	}
}
