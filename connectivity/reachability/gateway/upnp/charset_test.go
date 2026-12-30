package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestUPnPDescriptionXMLCharsets(t *testing.T) {
	route := testUPnPRoute()
	const (
		location = "http://192.168.1.1:1900/rootDesc.xml"
		control  = "http://192.168.1.1:5431/upnp/ctl/IPConn"
	)

	// Valid single-byte XML encodings commonly emitted by home-router IGDs.
	for _, tc := range []struct {
		name     string
		encoding string
		friendly string
	}{
		{"ISO-8859-1 uppercase with Latin-1 text", "ISO-8859-1", "FRITZ!Box Caf\xe9 \xa9"},
		{"iso-8859-1 lowercase", "iso-8859-1", "Routeur Fran\xe7ais"},
		{"ISO_8859-1 underscore alias", "ISO_8859-1", "Ger\xe4t"},
		{"latin1 alias", "latin1", "Router \xfcber"},
		{"latin-1 alias", "latin-1", "Router \xfcber"},
		{"US-ASCII pure ASCII", "US-ASCII", "Home Gateway"},
		{"ascii lowercase alias", "ascii", "Home Gateway"},
		{"windows-1252 with CP1252 punctuation", "windows-1252", "Gateway \x80\x99"},
		{"cp1252 alias", "cp1252", "Gateway \x93Pro\x94"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "<?xml version=\"1.0\" encoding=\"" + tc.encoding + "\"?>" +
				"<root xmlns=\"urn:schemas-upnp-org:device-1-0\">" +
				"<URLBase>http://192.168.1.1:5431/upnp/</URLBase>" +
				"<device><friendlyName>" + tc.friendly + "</friendlyName>" +
				"<serviceList>" + serviceXML(WANIPv2, "ctl/IPConn") + "</serviceList>" +
				"</device></root>"
			doc, err := route.resolveDescription(strings.NewReader(body), location)
			if err != nil {
				t.Fatalf("resolveDescription(%s) failed: %v", tc.encoding, err)
			}
			if len(doc.services) != 1 || doc.services[0].URL != control {
				t.Fatalf("services = %+v, want single %s", doc.services, control)
			}
		})
	}

	// Non-ASCII bytes in US-ASCII, unsupported charsets, and XML directives must fail closed.
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			"US-ASCII with non-ASCII byte",
			"<?xml version=\"1.0\" encoding=\"US-ASCII\"?><root><device><friendlyName>Caf\xe9</friendlyName>" +
				serviceXML(WANIPv2, "/ctl") + "</device></root>",
		},
		{
			"unsupported UTF-16",
			"<?xml version=\"1.0\" encoding=\"UTF-16\"?><root>" + serviceXML(WANIPv2, "/ctl") + "</root>",
		},
		{
			"unsupported Shift_JIS",
			"<?xml version=\"1.0\" encoding=\"Shift_JIS\"?><root>" + serviceXML(WANIPv2, "/ctl") + "</root>",
		},
		{
			"unknown charset",
			"<?xml version=\"1.0\" encoding=\"bogus-charset\"?><root>" + serviceXML(WANIPv2, "/ctl") + "</root>",
		},
		{
			"ISO-8859-1 with DOCTYPE directive",
			"<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><!DOCTYPE root><root>" + serviceXML(WANIPv2, "/ctl") + "</root>",
		},
		{
			"ISO-8859-1 exceeding maxXMLBytes",
			"<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><root>" + strings.Repeat(" ", maxXMLBytes) + "</root>",
		},
	} {
		t.Run("reject "+tc.name, func(t *testing.T) {
			if _, err := route.resolveDescription(strings.NewReader(tc.body), location); !errors.Is(err, r.ErrInvalidResponse) {
				t.Fatalf("expected ErrInvalidResponse, got %v", err)
			}
		})
	}
}

func TestUPnPSOAPResponseXMLCharsets(t *testing.T) {
	for _, enc := range []string{"ISO-8859-1", "iso-8859-1", "latin1", "US-ASCII", "windows-1252"} {
		t.Run("GetExternalIPAddress/"+enc, func(t *testing.T) {
			body := "<?xml version=\"1.0\" encoding=\"" + enc + "\"?>" +
				"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body>" +
				"<u:GetExternalIPAddressResponse xmlns:u=\"" + WANIPv2 + "\">" +
				"<NewExternalIPAddress>198.51.100.7</NewExternalIPAddress>" +
				"</u:GetExternalIPAddressResponse></s:Body></s:Envelope>"
			fields, err := decodeSOAPResponse(&http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
			}, "GetExternalIPAddress", WANIPv2)
			if err != nil {
				t.Fatalf("decodeSOAPResponse(%s) failed: %v", enc, err)
			}
			if fields["NewExternalIPAddress"] != "198.51.100.7" {
				t.Fatalf("NewExternalIPAddress = %q, want 198.51.100.7", fields["NewExternalIPAddress"])
			}
		})

		t.Run("SOAPFault/"+enc, func(t *testing.T) {
			body := "<?xml version=\"1.0\" encoding=\"" + enc + "\"?>" +
				"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body><s:Fault>" +
				"<faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring>" +
				"<detail><UPnPError xmlns=\"" + upnpErrorNamespace + "\"><errorCode>718</errorCode></UPnPError></detail>" +
				"</s:Fault></s:Body></s:Envelope>"
			_, err := decodeSOAPResponse(&http.Response{
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(strings.NewReader(body)),
			}, "AddPortMapping", WANIPv2)
			fault, ok := errors.AsType[*SOAPFault](err)
			if !ok || fault.Code != soapConflict {
				t.Fatalf("expected SOAPFault 718, got %v", err)
			}
		})
	}

	t.Run("GetSpecificPortMappingEntry/ISO-8859-1 decodes Latin-1 text", func(t *testing.T) {
		body := "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>" +
			"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body>" +
			"<u:GetSpecificPortMappingEntryResponse xmlns:u=\"" + WANIPv2 + "\">" +
			"<NewInternalClient>192.168.1.20</NewInternalClient>" +
			"<NewInternalPort>41234</NewInternalPort>" +
			"<NewEnabled>1</NewEnabled>" +
			"<NewPortMappingDescription>Caf\xe9</NewPortMappingDescription>" +
			"<NewLeaseDuration>3600</NewLeaseDuration>" +
			"<VendorNote>FRITZ!Box \xa9</VendorNote>" +
			"</u:GetSpecificPortMappingEntryResponse></s:Body></s:Envelope>"
		fields, err := decodeSOAPResponse(&http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, "GetSpecificPortMappingEntry", WANIPv2)
		if err != nil {
			t.Fatalf("decodeSOAPResponse failed: %v", err)
		}
		if fields["NewInternalClient"] != "192.168.1.20" ||
			fields["NewEnabled"] != "1" ||
			fields["NewPortMappingDescription"] != "Caf\u00e9" {
			t.Fatalf("fields = %+v", fields)
		}
	})

	t.Run("GetFirewallStatus/ISO-8859-1", func(t *testing.T) {
		body := "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>" +
			"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body>" +
			"<u:GetFirewallStatusResponse xmlns:u=\"" + WANIPv6Firewall + "\">" +
			"<FirewallEnabled>1</FirewallEnabled>" +
			"<InboundPinholeAllowed>1</InboundPinholeAllowed>" +
			"</u:GetFirewallStatusResponse></s:Body></s:Envelope>"
		fields, err := decodeSOAPResponse(&http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, "GetFirewallStatus", WANIPv6Firewall)
		if err != nil {
			t.Fatalf("decodeSOAPResponse failed: %v", err)
		}
		if fields["FirewallEnabled"] != "1" || fields["InboundPinholeAllowed"] != "1" {
			t.Fatalf("fields = %+v", fields)
		}
	})

	t.Run("reject US-ASCII SOAP with non-ASCII byte", func(t *testing.T) {
		body := "<?xml version=\"1.0\" encoding=\"US-ASCII\"?>" +
			"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body>" +
			"<u:GetExternalIPAddressResponse xmlns:u=\"" + WANIPv2 + "\">" +
			"<NewExternalIPAddress>198.51.100.7</NewExternalIPAddress>" +
			"<VendorNote>Caf\xe9</VendorNote>" +
			"</u:GetExternalIPAddressResponse></s:Body></s:Envelope>"
		if _, err := decodeSOAPResponse(&http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, "GetExternalIPAddress", WANIPv2); !errors.Is(err, r.ErrInvalidResponse) {
			t.Fatalf("expected ErrInvalidResponse, got %v", err)
		}
	})

	t.Run("reject unsupported SOAP charset", func(t *testing.T) {
		body := "<?xml version=\"1.0\" encoding=\"Shift_JIS\"?>" +
			"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body>" +
			"<u:GetExternalIPAddressResponse xmlns:u=\"" + WANIPv2 + "\">" +
			"<NewExternalIPAddress>198.51.100.7</NewExternalIPAddress>" +
			"</u:GetExternalIPAddressResponse></s:Body></s:Envelope>"
		if _, err := decodeSOAPResponse(&http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, "GetExternalIPAddress", WANIPv2); !errors.Is(err, r.ErrInvalidResponse) {
			t.Fatalf("expected ErrInvalidResponse, got %v", err)
		}
	})
}

func TestUPnPCreateEndToEndWithISO88591IGD(t *testing.T) {
	route := testUPnPRoute()
	const descURL = "http://192.168.1.1:1900/rootDesc.xml"
	const ctrlURL = "http://192.168.1.1:1900/ctl/IPConn"
	descXML := "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>" +
		"<root xmlns=\"urn:schemas-upnp-org:device-1-0\"><device>" +
		"<friendlyName>FRITZ!Box 7590 \xa9</friendlyName>" +
		"<serviceList>" + serviceXML(WANIPv1, "/ctl/IPConn") + "</serviceList>" +
		"</device></root>"

	req := request()
	var marker string
	auto := Auto{
		Gateway: route.gateway,
		Egress:  route.egress,
		discover: func(_ context.Context, rt upnpRoute, publish publishServices) error {
			doc, err := rt.resolveDescription(strings.NewReader(descXML), descURL)
			if err != nil {
				return err
			}
			publish(doc.services)
			return nil
		},
		HTTP: func(httpReq *http.Request) (*http.Response, error) {
			if httpReq.URL.String() != ctrlURL {
				t.Fatalf("unexpected control URL %s", httpReq.URL.String())
			}
			action, args := readSOAPRequest(t, httpReq)
			var body string
			switch action {
			case "GetExternalIPAddress":
				body = "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>" +
					"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body>" +
					"<u:GetExternalIPAddressResponse xmlns:u=\"" + WANIPv1 + "\">" +
					"<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>" +
					"</u:GetExternalIPAddressResponse></s:Body></s:Envelope>"
			case "AddPortMapping":
				marker = args["NewPortMappingDescription"]
				body = "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>" +
					"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body>" +
					"<u:AddPortMappingResponse xmlns:u=\"" + WANIPv1 + "\"/>" +
					"</s:Body></s:Envelope>"
			case "GetSpecificPortMappingEntry":
				if marker == "" {
					// Pre-create vacancy check: no existing mapping.
					body = "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>" +
						"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body><s:Fault>" +
						"<faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring>" +
						"<detail><UPnPError xmlns=\"" + upnpErrorNamespace + "\"><errorCode>714</errorCode></UPnPError></detail>" +
						"</s:Fault></s:Body></s:Envelope>"
					return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				body = "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>" +
					"<s:Envelope xmlns:s=\"" + soapNamespace + "\"><s:Body>" +
					"<u:GetSpecificPortMappingEntryResponse xmlns:u=\"" + WANIPv1 + "\">" +
					"<NewInternalClient>" + req.Endpoint.Local.Addr().String() + "</NewInternalClient>" +
					"<NewInternalPort>" + strconv.Itoa(int(req.Endpoint.Local.Port())) + "</NewInternalPort>" +
					"<NewEnabled>1</NewEnabled>" +
					"<NewPortMappingDescription>" + marker + "</NewPortMappingDescription>" +
					"<NewLeaseDuration>" + strconv.Itoa(int(req.Lifetime.Seconds())) + "</NewLeaseDuration>" +
					"</u:GetSpecificPortMappingEntryResponse></s:Body></s:Envelope>"
			default:
				t.Fatalf("unexpected SOAPAction %q", action)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		},
	}

	result := auto.Create(t.Context(), req)
	if result.Status != r.LeaseGranted || result.Err != nil {
		t.Fatalf("Create status=%v err=%v", result.Status, result.Err)
	}
	if result.Lease.External.Addr().String() != "8.8.8.8" {
		t.Fatalf("external = %v, want 8.8.8.8", result.Lease.External)
	}
}
