package upnp

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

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
			auto := Auto{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
					publish.offer(service(WANIPv2), service(WANPPP))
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
			err := auto.Create(t.Context(), request()).Err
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
	auto := Auto{Gateway: route.gateway, Egress: route.egress,
		Observe: func(event r.Event) { events = append(events, event) },
		discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
			publish.offer(service(WANIPv2))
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
	if err := auto.Create(t.Context(), req).Err; err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != "upnp-add-port-fallback" || events[0].Endpoint != req.Endpoint ||
		events[0].GatewayID != route.gateway.String() || !isSOAPFault(events[0].Error, soapInvalidAction) {
		t.Fatal(events)
	}
}

func TestSOAPResponseAcceptsHarmlessGatewayQuirks(t *testing.T) {
	t.Run("envelope without trailing slash", func(t *testing.T) {
		const successBody = "<s:Envelope xmlns:s=\"" + soapNamespaceNoSlash + "\"><s:Header/><s:Body><u:GetExternalIPAddressResponse xmlns:u=\"" + WANIPv1 + "\"><NewExternalIPAddress>8.8.8.8</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>"
		fields, err := decodeSOAPResponse(&http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(successBody)),
		}, "GetExternalIPAddress", WANIPv1)
		if err != nil || fields["NewExternalIPAddress"] != "8.8.8.8" {
			t.Fatalf("fields=%v err=%v", fields, err)
		}

		const faultBody = "<s:Envelope xmlns:s=\"" + soapNamespaceNoSlash + "\"><s:Body><s:Fault><faultcode>s:Client</faultcode><detail><UPnPError xmlns=\"" + upnpErrorNamespace + "\"><errorCode>401</errorCode></UPnPError></detail></s:Fault></s:Body></s:Envelope>"
		_, err = decodeSOAPResponse(&http.Response{
			StatusCode: http.StatusInternalServerError,
			Body:       io.NopCloser(strings.NewReader(faultBody)),
		}, "AddAnyPortMapping", WANIPv2)
		if !isSOAPFault(err, soapInvalidAction) {
			t.Fatalf("expected SOAP 401 fault, got %v", err)
		}

		for _, bad := range []struct {
			name   string
			status int
			body   string
		}{
			{"double slash envelope", http.StatusOK, strings.ReplaceAll(successBody, soapNamespaceNoSlash, soapNamespace+"/")},
			{"unrelated envelope", http.StatusOK, strings.ReplaceAll(successBody, soapNamespaceNoSlash, "http://example.com/soap/envelope")},
			{"no-slash fault wrong error namespace", http.StatusInternalServerError, strings.Replace(faultBody, upnpErrorNamespace, "urn:other", 1)},
			{"no-slash fault on HTTP 200", http.StatusOK, faultBody},
		} {
			t.Run(bad.name, func(t *testing.T) {
				_, err := decodeSOAPResponse(&http.Response{
					StatusCode: bad.status,
					Body:       io.NopCloser(strings.NewReader(bad.body)),
				}, "GetExternalIPAddress", WANIPv1)
				if !errors.Is(err, r.ErrInvalidResponse) || isSOAPFault(err, soapInvalidAction) {
					t.Fatalf("expected ErrInvalidResponse, got %v", err)
				}
			})
		}
	})

	t.Run("IPv4 WAN mapping service namespace compatibility", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			service string
			replyNS string
			wantOK  bool
		}{
			{"v2 service replies v1 namespace", WANIPv2, WANIPv1, true},
			{"v1 service replies v2 namespace", WANIPv1, WANIPv2, true},
			{"WANPPP service replies v1 namespace", WANPPP, WANIPv1, true},
			{"WANPPP service replies v2 namespace", WANPPP, WANIPv2, true},
			{"v1 service replies WANPPP namespace", WANIPv1, WANPPP, true},
			{"v2 service replies WANPPP namespace", WANIPv2, WANPPP, true},
			{"v2 service replies unrelated namespace", WANIPv2, "urn:other", false},
			{"WANPPP service replies unrelated namespace", WANPPP, "urn:other", false},
			{"WANPPP service replies IPv6 firewall namespace", WANPPP, WANIPv6Firewall, false},
			{"IPv6 firewall replies WANIPv1 namespace", WANIPv6Firewall, WANIPv1, false},
			{"IPv6 firewall replies WANPPP namespace", WANIPv6Firewall, WANPPP, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := "<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body><u:GetExternalIPAddressResponse xmlns:u=\"" + tc.replyNS + "\"><NewExternalIPAddress>8.8.8.8</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>"
				fields, err := decodeSOAPResponse(&http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
				}, "GetExternalIPAddress", tc.service)
				if tc.wantOK {
					if err != nil || fields["NewExternalIPAddress"] != "8.8.8.8" {
						t.Fatalf("fields=%v err=%v", fields, err)
					}
					return
				}
				if !errors.Is(err, r.ErrInvalidResponse) {
					t.Fatalf("expected ErrInvalidResponse, got fields=%v err=%v", fields, err)
				}
			})
		}
	})

	t.Run("empty HTTP 200 body for void deletion actions only", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			action  string
			service string
			status  int
			body    io.Reader
			wantErr error
		}{
			{"DeletePortMapping empty 200", "DeletePortMapping", WANIPv1, http.StatusOK, http.NoBody, nil},
			{"DeletePortMapping whitespace 200", "DeletePortMapping", WANIPv2, http.StatusOK, strings.NewReader(" \r\n\t "), nil},
			{"DeletePortMapping BOM and whitespace 200", "DeletePortMapping", WANIPv2, http.StatusOK, strings.NewReader(utf8BOM + " \n"), nil},
			{"DeletePinhole empty 200", "DeletePinhole", WANIPv6Firewall, http.StatusOK, http.NoBody, nil},
			{"DeletePortMapping empty 500", "DeletePortMapping", WANIPv1, http.StatusInternalServerError, http.NoBody, r.ErrInvalidResponse},
			{"DeletePortMapping read error", "DeletePortMapping", WANIPv1, http.StatusOK, iotest.ErrReader(io.ErrUnexpectedEOF), io.ErrUnexpectedEOF},
			{"DeletePortMapping oversized whitespace", "DeletePortMapping", WANIPv1, http.StatusOK, strings.NewReader(strings.Repeat(" ", maxXMLBytes+1)), r.ErrInvalidResponse},
			{"DeletePortMapping xml prolog only", "DeletePortMapping", WANIPv1, http.StatusOK, strings.NewReader("<?xml version=\"1.0\"?>"), r.ErrInvalidResponse},
			{"DeletePortMapping non-SOAP HTML", "DeletePortMapping", WANIPv1, http.StatusOK, strings.NewReader("<html>ok</html>"), r.ErrInvalidResponse},
			{"AddPortMapping empty 200 stays unconfirmed", "AddPortMapping", WANIPv1, http.StatusOK, http.NoBody, r.ErrInvalidResponse},
			{"UpdatePinhole empty 200 stays unconfirmed", "UpdatePinhole", WANIPv6Firewall, http.StatusOK, http.NoBody, r.ErrInvalidResponse},
			{"AddAnyPortMapping empty 200 stays invalid", "AddAnyPortMapping", WANIPv2, http.StatusOK, http.NoBody, r.ErrInvalidResponse},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fields, err := decodeSOAPResponse(&http.Response{
					StatusCode: tc.status,
					Body:       io.NopCloser(tc.body),
				}, tc.action, tc.service)
				if tc.wantErr == nil {
					if err != nil || fields == nil {
						t.Fatalf("fields=%v err=%v", fields, err)
					}
					return
				}
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got err=%v, want %v", err, tc.wantErr)
				}
				if _, ok := errors.AsType[*SOAPFault](err); ok {
					t.Fatalf("unexpected SOAPFault: %v", err)
				}
			})
		}
	})

	t.Run("unknown vendor extensions ignored while known fields stay strict", func(t *testing.T) {
		envelope := func(service, action, inner string) string {
			return "<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body><u:" + action + "Response xmlns:u=\"" + service + "\">" + inner + "</u:" + action + "Response></s:Body></s:Envelope>"
		}
		for _, tc := range []struct {
			name    string
			action  string
			service string
			inner   string
			want    map[string]string
		}{
			{
				name:    "nested vendor subtree in GetExternalIPAddress",
				action:  "GetExternalIPAddress",
				service: WANIPv1,
				inner:   "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress><X_VendorMeta><Build>42</Build><Flag><Enabled>1</Enabled></Flag></X_VendorMeta>",
				want:    map[string]string{"NewExternalIPAddress": "8.8.8.8"},
			},
			{
				name:    "repeated unknown and nested extensions in AddAnyPortMapping",
				action:  "AddAnyPortMapping",
				service: WANIPv2,
				inner:   "<X_Note>a</X_Note><NewReservedPort>54321</NewReservedPort><X_Note>b</X_Note><X_Meta><K>1</K></X_Meta><X_Meta><K>2</K></X_Meta>",
				want:    map[string]string{"NewReservedPort": "54321"},
			},
			{
				name:    "void action ignores nested and repeated vendor extensions",
				action:  "AddPortMapping",
				service: WANIPv1,
				inner:   "<X_Status><Code>0</Code><Detail>ok</Detail></X_Status><X_Tag>1</X_Tag><X_Tag>2</X_Tag>",
				want:    map[string]string{},
			},
			{
				name:    "delete action ignores nested vendor extensions",
				action:  "DeletePortMapping",
				service: WANIPv1,
				inner:   "<X_Deleted><Confirmed>1</Confirmed></X_Deleted><X_Deleted/>",
				want:    map[string]string{},
			},
			{
				name:    "nested vendor child colliding with known field name does not pollute GetSpecificPortMappingEntry",
				action:  "GetSpecificPortMappingEntry",
				service: WANIPv1,
				inner: "<NewInternalClient>192.168.1.2</NewInternalClient>" +
					"<X_Vendor><NewInternalClient>10.0.0.9</NewInternalClient><NewLeaseDuration>999</NewLeaseDuration></X_Vendor>" +
					"<NewInternalPort>4000</NewInternalPort><NewEnabled>1</NewEnabled>" +
					"<NewPortMappingDescription>WindShare-ABCDE</NewPortMappingDescription><NewLeaseDuration>120</NewLeaseDuration>" +
					"<NewRemoteHost/><NewRemoteHost/>",
				want: map[string]string{
					"NewInternalClient":         "192.168.1.2",
					"NewInternalPort":           "4000",
					"NewEnabled":                "1",
					"NewPortMappingDescription": "WindShare-ABCDE",
					"NewLeaseDuration":          "120",
				},
			},
			{
				name:    "IPv6 firewall status ignores colliding nested child",
				action:  "GetFirewallStatus",
				service: WANIPv6Firewall,
				inner:   "<FirewallEnabled>1</FirewallEnabled><X_Info><FirewallEnabled>0</FirewallEnabled></X_Info><InboundPinholeAllowed>1</InboundPinholeAllowed>",
				want:    map[string]string{"FirewallEnabled": "1", "InboundPinholeAllowed": "1"},
			},
			{
				name:    "AddPinhole ignores colliding nested child and repeated extensions",
				action:  "AddPinhole",
				service: WANIPv6Firewall,
				inner:   "<UniqueID>42</UniqueID><X_Extra><UniqueID>99</UniqueID></X_Extra><X_Extra/>",
				want:    map[string]string{"UniqueID": "42"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fields, err := decodeSOAPResponse(&http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(envelope(tc.service, tc.action, tc.inner))),
				}, tc.action, tc.service)
				if err != nil {
					t.Fatalf("unexpected err=%v", err)
				}
				if !maps.Equal(fields, tc.want) {
					t.Fatalf("fields=%v, want %v", fields, tc.want)
				}
			})
		}

		deepVendor := strings.Repeat("<X>", maxXMLDepth-2) + strings.Repeat("</X>", maxXMLDepth-2)
		for _, tc := range []struct {
			name    string
			action  string
			service string
			inner   string
		}{
			{
				name:    "duplicate known field NewExternalIPAddress",
				action:  "GetExternalIPAddress",
				service: WANIPv1,
				inner:   "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress><NewExternalIPAddress>1.1.1.1</NewExternalIPAddress>",
			},
			{
				name:    "duplicate empty known field NewPortMappingDescription",
				action:  "GetSpecificPortMappingEntry",
				service: WANIPv1,
				inner:   "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>1</NewEnabled><NewPortMappingDescription/><NewPortMappingDescription>x</NewPortMappingDescription><NewLeaseDuration>120</NewLeaseDuration>",
			},
			{
				name:    "duplicate known field NewReservedPort",
				action:  "AddAnyPortMapping",
				service: WANIPv2,
				inner:   "<NewReservedPort>54321</NewReservedPort><NewReservedPort>54322</NewReservedPort>",
			},
			{
				name:    "nested child inside known field NewExternalIPAddress",
				action:  "GetExternalIPAddress",
				service: WANIPv1,
				inner:   "<NewExternalIPAddress><inner>8.8.8.8</inner></NewExternalIPAddress>",
			},
			{
				name:    "nested child inside known field NewPortMappingDescription",
				action:  "GetSpecificPortMappingEntry",
				service: WANIPv1,
				inner:   "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>1</NewEnabled><NewPortMappingDescription><x>foo</x></NewPortMappingDescription><NewLeaseDuration>120</NewLeaseDuration>",
			},
			{
				name:    "mixed nested child inside known field NewReservedPort",
				action:  "AddAnyPortMapping",
				service: WANIPv2,
				inner:   "<NewReservedPort>54321<extra/></NewReservedPort>",
			},
			{
				name:    "stray errorCode at depth 4 inside void action response",
				action:  "AddPortMapping",
				service: WANIPv1,
				inner:   "<errorCode>401</errorCode>",
			},
			{
				name:    "stray errorCode nested inside vendor subtree",
				action:  "GetExternalIPAddress",
				service: WANIPv1,
				inner:   "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress><X_Vendor><Meta><errorCode>401</errorCode></Meta></X_Vendor>",
			},
			{
				name:    "vendor subtree exceeding maxXMLDepth",
				action:  "AddPortMapping",
				service: WANIPv1,
				inner:   deepVendor,
			},
		} {
			t.Run("rejects "+tc.name, func(t *testing.T) {
				_, err := decodeSOAPResponse(&http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(envelope(tc.service, tc.action, tc.inner))),
				}, tc.action, tc.service)
				if !errors.Is(err, r.ErrInvalidResponse) {
					t.Fatalf("expected ErrInvalidResponse, got %v", err)
				}
				if _, ok := errors.AsType[*SOAPFault](err); ok {
					t.Fatalf("unexpected SOAPFault: %v", err)
				}
			})
		}
	})
}

func TestUPnPQuirkyGatewayLifecycleAndEmptyDeleteRollback(t *testing.T) {
	quirkyReply := func(action, inner string) *http.Response {
		body := "<s:Envelope xmlns:s=\"" + soapNamespaceNoSlash + "\"><s:Body><u:" + action + "Response xmlns:u=\"" + WANIPv1 + "\">" + inner + "</u:" + action + "Response></s:Body></s:Envelope>"
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
	}

	t.Run("create renew delete with no-slash envelope v1 namespace and empty delete", func(t *testing.T) {
		var deletes int
		client := &Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
			action, _ := readSOAPRequest(t, req)
			switch action {
			case "GetExternalIPAddress":
				return quirkyReply(action, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
			case "AddAnyPortMapping":
				return quirkyReply(action, "<NewReservedPort>54321</NewReservedPort>"), nil
			case "AddPortMapping":
				return quirkyReply(action, ""), nil
			case "GetSpecificPortMappingEntry":
				return quirkyReply(action, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>1</NewEnabled><NewLeaseDuration>120</NewLeaseDuration>"), nil
			case "DeletePortMapping":
				deletes++
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			default:
				t.Fatalf("unexpected action %s", action)
				return nil, nil
			}
		}}
		leaseResult := client.Create(t.Context(), request())
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil || lease.External.String() != "8.8.8.8:54321" {
			t.Fatalf("lease=%v err=%v", lease, err)
		}
		if err := client.Renew(t.Context(), request(), lease).Err; err != nil {
			t.Fatalf("renew err=%v", err)
		}
		if err := client.Delete(t.Context(), request(), lease); err != nil || deletes != 1 {
			t.Fatalf("delete err=%v deletes=%d", err, deletes)
		}
	})

	t.Run("WANPPP create renew delete with WANIPv1 response namespace", func(t *testing.T) {
		var deletes int
		client := &Client{Service: service(WANPPP), HTTP: func(req *http.Request) (*http.Response, error) {
			action, _ := readSOAPRequest(t, req)
			switch action {
			case "GetExternalIPAddress":
				return quirkyReply(action, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
			case "AddPortMapping":
				return quirkyReply(action, ""), nil
			case "GetSpecificPortMappingEntry":
				return quirkyReply(action, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>1</NewEnabled><NewLeaseDuration>120</NewLeaseDuration>"), nil
			case "DeletePortMapping":
				deletes++
				return quirkyReply(action, ""), nil
			default:
				t.Fatalf("unexpected action %s", action)
				return nil, nil
			}
		}}
		leaseResult := client.Create(t.Context(), request())
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil || lease.External.String() != "8.8.8.8:4000" {
			t.Fatalf("lease=%v err=%v", lease, err)
		}
		if err := client.Renew(t.Context(), request(), lease).Err; err != nil {
			t.Fatalf("renew err=%v", err)
		}
		if err := client.Delete(t.Context(), request(), lease); err != nil || deletes != 1 {
			t.Fatalf("delete err=%v deletes=%d", err, deletes)
		}
	})

	t.Run("empty 200 delete unblocks permanent mapping fallback to backup WAN", func(t *testing.T) {
		route := testUPnPRoute()
		backup := service(WANPPP)
		backup.URL = "http://192.168.1.1/backup"
		var deletedPrimary bool
		auto := Auto{Gateway: route.gateway, Egress: route.egress,
			discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
				publish.offer(service(WANIPv2), backup)
				return nil
			},
			HTTP: func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == backup.URL {
					return successfulMapping(req), nil
				}
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "GetExternalIPAddress":
					return quirkyReply(action, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
				case "AddAnyPortMapping":
					return quirkyReply(action, "<NewReservedPort>54321</NewReservedPort>"), nil
				case "GetSpecificPortMappingEntry":
					return quirkyReply(action, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>1</NewEnabled><NewLeaseDuration>0</NewLeaseDuration>"), nil
				case "DeletePortMapping":
					deletedPrimary = true
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				default:
					t.Fatalf("unexpected primary action %s", action)
					return nil, nil
				}
			},
		}
		leaseResult := auto.Create(t.Context(), request())
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil || !deletedPrimary || lease.Token.(autoToken).service.URL != backup.URL {
			t.Fatalf("lease=%v deletedPrimary=%v err=%v", lease, deletedPrimary, err)
		}
	})

	t.Run("create renew delete with nested and repeated vendor extensions", func(t *testing.T) {
		var deletes int
		var lastDescription string
		client := &Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
			action, args := readSOAPRequest(t, req)
			switch action {
			case "GetExternalIPAddress":
				return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress><X_Meta><Router>Vendor</Router></X_Meta>"), nil
			case "AddAnyPortMapping":
				lastDescription = args["NewPortMappingDescription"]
				return soapReply(req, "<NewReservedPort>54321</NewReservedPort><X_Ext>1</X_Ext><X_Ext>2</X_Ext>"), nil
			case "AddPortMapping":
				lastDescription = args["NewPortMappingDescription"]
				return soapReply(req, "<X_Result><Code>0</Code></X_Result><X_Flag/><X_Flag/>"), nil
			case "GetSpecificPortMappingEntry":
				return soapReply(req, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>1</NewEnabled><NewPortMappingDescription>"+lastDescription+"</NewPortMappingDescription><NewLeaseDuration>120</NewLeaseDuration><X_Meta><NewLeaseDuration>0</NewLeaseDuration></X_Meta>"), nil
			case "DeletePortMapping":
				deletes++
				return soapReply(req, "<X_Deleted><Ok>true</Ok></X_Deleted><X_Deleted/>"), nil
			default:
				t.Fatalf("unexpected action %s", action)
				return nil, nil
			}
		}}
		leaseResult := client.Create(t.Context(), request())
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil || lease.External.String() != "8.8.8.8:54321" {
			t.Fatalf("lease=%v err=%v", lease, err)
		}
		if err := client.Renew(t.Context(), request(), lease).Err; err != nil {
			t.Fatalf("renew err=%v", err)
		}
		if err := client.Delete(t.Context(), request(), lease); err != nil || deletes != 1 {
			t.Fatalf("delete err=%v deletes=%d", err, deletes)
		}
	})
}
