package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func xmlDeclaration(encoding string) string {
	return "<?xml version=\"1.0\" encoding=\"" + encoding + "\"?>"
}

func withXMLProlog(prolog string, reply *http.Response) *http.Response {
	reply.Body = io.NopCloser(io.MultiReader(strings.NewReader(prolog), reply.Body))
	return reply
}

func TestUPnPDescriptionXMLCharsets(t *testing.T) {
	route := testUPnPRoute()
	const base = "http://192.168.1.1:5431/upnp/"
	for _, tc := range []struct {
		encoding string
		path     string
		want     string
	}{
		{"ISO-8859-1", "caf\xe9", "café"},
		{"iso-8859-1", "fran\xe7ais", "français"},
		{"ISO_8859-1", "ger\xe4t", "gerät"},
		{"latin1", "\xfcber", "über"},
		{"latin-1", "\xfcber", "über"},
		{"US-ASCII", "ctl", "ctl"},
		{"ascii", "ctl", "ctl"},
		{"windows-1252", "\x80", "€"},
		{"cp1252", "\x99", "™"},
	} {
		t.Run(tc.encoding, func(t *testing.T) {
			body := xmlDeclaration(tc.encoding) + "<root xmlns=\"" + deviceNamespace + "\">" +
				"<URLBase>" + base + "</URLBase><device><serviceList>" +
				serviceXML(WANIPv2, tc.path) + "</serviceList></device></root>"
			doc, err := route.resolveDescription(strings.NewReader(body), testDescriptionLocation)
			want := base + url.PathEscape(tc.want)
			if err != nil || len(doc.services) != 1 || doc.services[0].URL != want {
				t.Fatalf("services = %+v, err = %v, want %s", doc.services, err, want)
			}
		})
	}
}

func TestUPnPRejectsInvalidXMLDeclarations(t *testing.T) {
	route := testUPnPRoute()
	latin := xmlDeclaration("ISO-8859-1")
	utf := xmlDeclaration("UTF-8")
	for _, tc := range []struct {
		name, prefix, inside, suffix string
	}{
		{"duplicate legacy", latin + latin, "", ""},
		{"duplicate UTF-8", utf + utf, "", ""},
		{"reserved processing instruction", "<?XML version=\"1.0\"?>", "", ""},
		{"switch from UTF-8", utf + latin, "", ""},
		{"switch to UTF-8", latin + utf, "", ""},
		{"after comment", "<!-- gateway -->" + latin, "", ""},
		{"after whitespace", " " + utf, "", ""},
		{"inside root", "", latin, ""},
		{"inside UTF-8 document", utf, latin, ""},
		{"after root", "", "", utf},
		{"unencoded declaration in body", "", "<?xml version=\"1.0\"?>", ""},
		{"conflicting BOM", utf8BOM + latin, "", ""},
		{"duplicate BOM", utf8BOM + utf8BOM, "", ""},
		{"non-ASCII byte", xmlDeclaration("US-ASCII"), "<Vendor>Caf\xe9</Vendor>", ""},
		// These bytes are valid UTF-8, so only the ASCII policy can reject them.
		{"UTF-8 under ASCII", xmlDeclaration("US-ASCII"), "<Vendor>Café</Vendor>", ""},
		{"UTF-16", xmlDeclaration("UTF-16"), "", ""},
		{"Shift_JIS", xmlDeclaration("Shift_JIS"), "", ""},
		{"unknown", xmlDeclaration("bogus-charset"), "", ""},
		{"directive", latin + "<!DOCTYPE root>", "", ""},
		{"oversized", latin + strings.Repeat(" ", maxXMLBytes), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			description := tc.prefix + "<root>" + tc.inside + serviceXML(WANIPv2, "/ctl") + "</root>" + tc.suffix
			if _, err := route.resolveDescription(strings.NewReader(description), testDescriptionLocation); !errors.Is(err, r.ErrInvalidResponse) {
				t.Errorf("description: want ErrInvalidResponse, got %v", err)
			}
			body := tc.prefix + "<Envelope><Body><AddPortMappingResponse>" + tc.inside +
				"</AddPortMappingResponse></Body></Envelope>" + tc.suffix
			reply := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
			if _, err := decodeSOAPResponse(reply, "AddPortMapping", WANIPv2); !errors.Is(err, r.ErrInvalidResponse) {
				t.Errorf("SOAP: want ErrInvalidResponse, got %v", err)
			}
		})
	}
}

func TestUPnPSOAPResponseXMLCharsets(t *testing.T) {
	for _, enc := range []string{"ISO-8859-1", "iso-8859-1", "latin1", "US-ASCII", "windows-1252"} {
		t.Run(enc, func(t *testing.T) {
			prolog := xmlDeclaration(enc)
			reply := soapSuccess("GetExternalIPAddress", "<NewExternalIPAddress>198.51.100.7</NewExternalIPAddress>")
			fields, err := decodeSOAPResponse(withXMLProlog(prolog, reply), "GetExternalIPAddress", WANIPv2)
			if err != nil || fields["NewExternalIPAddress"] != "198.51.100.7" {
				t.Fatalf("address fields = %+v, err = %v", fields, err)
			}
			_, err = decodeSOAPResponse(withXMLProlog(prolog, soapFailure("718")), "AddPortMapping", WANIPv2)
			if !isSOAPFault(err, soapConflict) {
				t.Fatalf("expected SOAPFault 718, got %v", err)
			}
		})
	}

	for _, tc := range []struct {
		name, prefix, raw, want string
	}{
		{"Latin-1", xmlDeclaration("ISO-8859-1"), "Caf\xe9", "Café"},
		{"Windows-1252", xmlDeclaration("windows-1252"), "\x93Pro\x94 \x80", "“Pro” €"},
		{"UTF-8 BOM", utf8BOM + xmlDeclaration("UTF-8"), "Café", "Café"},
		{"BOM without declaration", utf8BOM, "Café", "Café"},
		{"ordinary processing instruction", "<?xml-stylesheet type=\"text/xsl\"?>", "Café", "Café"},
		{"ASCII character reference", xmlDeclaration("US-ASCII"), "Caf&#233;", "Café"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := withXMLProlog(tc.prefix, describedMapping("120", tc.raw))
			fields, err := decodeSOAPResponse(reply, "GetSpecificPortMappingEntry", WANIPv2)
			if err != nil || fields["NewPortMappingDescription"] != tc.want {
				t.Fatalf("mapping fields = %+v, err = %v, want %q", fields, err, tc.want)
			}
		})
	}

	t.Run("GetFirewallStatus", func(t *testing.T) {
		reply := soapSuccess("GetFirewallStatus", "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>1</InboundPinholeAllowed>")
		fields, err := decodeSOAPResponse(withXMLProlog(xmlDeclaration("ISO-8859-1"), reply), "GetFirewallStatus", WANIPv6Firewall)
		if err != nil || fields["FirewallEnabled"] != "1" || fields["InboundPinholeAllowed"] != "1" {
			t.Fatalf("firewall fields = %+v, err = %v", fields, err)
		}
	})
}

func TestUPnPCreateEndToEndWithISO88591IGD(t *testing.T) {
	route := testUPnPRoute()
	prolog := xmlDeclaration("ISO-8859-1")
	desc := prolog + "<root><device><friendlyName>Routeur Caf\xe9</friendlyName>" +
		serviceXML(WANIPv1, "/ctl/IPConn") + "</device></root>"

	var marker string
	auto := Auto{
		Gateway: route.gateway,
		Egress:  route.egress,
		discover: func(_ context.Context, rt upnpRoute, publish publishServices) error {
			doc, err := rt.resolveDescription(strings.NewReader(desc), testDescriptionLocation)
			if err != nil {
				return err
			}
			publish(doc.services)
			return nil
		},
		HTTP: func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "http://192.168.1.1:1900/ctl/IPConn" {
				t.Fatalf("unexpected control URL %s", req.URL)
			}
			action, args := readSOAPRequest(t, req)
			var reply *http.Response
			switch action {
			case "GetExternalIPAddress":
				reply = successfulMapping(req)
			case "AddPortMapping":
				marker = args["NewPortMappingDescription"]
				reply = soapSuccess(action, "")
			case "GetSpecificPortMappingEntry":
				if marker == "" {
					t.Fatal("readback without an issued mapping marker")
				}
				reply = describedMapping("120", marker)
			default:
				t.Fatalf("unexpected SOAPAction %q", action)
			}
			return withXMLProlog(prolog, reply), nil
		},
	}
	result := auto.Create(t.Context(), request())
	if result.Status != r.LeaseGranted || result.Err != nil || result.Lease.External.Addr().String() != "8.8.8.8" {
		t.Fatalf("Create status=%v external=%v err=%v", result.Status, result.Lease.External, result.Err)
	}
}
