package upnp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const nonstandardStandalone = "<?xml version='1.0' standalone='true'?>"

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

func TestUPnPControlURLUsesDeclaredEncodingEvenForValidUTF8Bytes(t *testing.T) {
	// C2 A3 is one UTF-8 character but two Latin-1 characters. Either path
	// parses as a URL, so successful discovery alone would miss the wrong one.
	const prolog = " \n<!-- router --><?xml version='1.0' encoding = 'ISO-8859-1'?>"
	body := prolog + "<root>" + serviceXML(WANIPv1, "/ctl/\xc2\xa3") + "</root>"
	doc, err := testUPnPRoute().resolveDescription(strings.NewReader(body), testDescriptionLocation)
	want := "http://192.168.1.1:1900/ctl/" + url.PathEscape("Â£")
	if err != nil || len(doc.services) != 1 || doc.services[0].URL != want {
		t.Fatalf("services = %+v, err = %v, want %s", doc.services, err, want)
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
		{"duplicate across padding", utf + "\n<!-- gateway -->" + latin, "", ""},
		{"after processing instruction", "<?router mode='igd'?>" + utf, "", ""},
		{"after character data", "junk" + latin, "", ""},
		{"malformed comment", "<!--router--x-->" + utf, "", ""},
		{"unterminated comment", "<!--router" + utf, "", ""},
		{"unterminated declaration", "<?xml version='1.0' encoding='UTF-8'", "", ""},
		{"empty declaration", "<?xml ?>", "", ""},
		{"unclosed quote", "<?xml version='1.0' encoding='latin1?>", "", ""},
		{"duplicate encoding", "<?xml version='1.0' encoding='UTF-8' encoding='latin1'?>", "", ""},
		{"missing encoding value", "<?xml version='1.0' encoding = ''?>", "", ""},
		{"unquoted encoding", "<?xml version='1.0' encoding = latin1?>", "", ""},
		{"missing separator", "<?xml version='1.0'encoding='latin1'?>", "", ""},
		{"unsupported version", "<?xml version = '1.1'?>", "", ""},
		{"unquoted standalone", "<?xml version='1.0' standalone=true?>", "", ""},
		{"empty standalone", "<?xml version='1.0' standalone=''?>", "", ""},
		{"duplicate standalone", "<?xml version='1.0' standalone='true' standalone='no'?>", "", ""},
		{"encoding after standalone", "<?xml version='1.0' standalone='true' encoding='latin1'?>", "", ""},
		{"inside root", "", latin, ""},
		{"inside UTF-8 document", utf, latin, ""},
		{"after root", "", "", utf},
		{"unencoded declaration in body", "", "<?xml version=\"1.0\"?>", ""},
		{"conflicting BOM", utf8BOM + latin, "", ""},
		{"conflicting padded BOM", utf8BOM + " <!--gateway--><?xml version='1.0' encoding = 'latin1'?>", "", ""},
		{"duplicate BOM", utf8BOM + utf8BOM, "", ""},
		{"non-ASCII byte", xmlDeclaration("US-ASCII"), "<Vendor>Caf\xe9</Vendor>", ""},
		// These bytes are valid UTF-8, so only the ASCII policy can reject them.
		{"UTF-8 under ASCII", xmlDeclaration("US-ASCII"), "<Vendor>Café</Vendor>", ""},
		{"spaced ASCII", "<?xml version='1.0' encoding = 'US-ASCII'?>", "<Vendor>Café</Vendor>", ""},
		{"non-ASCII prefix", "<!--Café-->" + xmlDeclaration("ascii"), "", ""},
		{"UTF-16", xmlDeclaration("UTF-16"), "", ""},
		{"Shift_JIS", xmlDeclaration("Shift_JIS"), "", ""},
		{"unknown", xmlDeclaration("bogus-charset"), "", ""},
		{"spaced unknown", "<?xml version='1.0' encoding = 'unknown'?>", "", ""},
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
		{"encoding only", "<?xml encoding = 'latin1'?>", "Caf\xe9", "Café"},
		{"numeric standalone", "<?xml version='1.0' encoding='latin1' standalone='1'?>", "Caf\xe9", "Café"},
		{"padded legacy declaration", "\r\n<!-- gateway -->\t<!-- v1 -->\n<?xml version = '1.0' encoding \t=\n'latin1' standalone = \"yes\"?>", "Caf\xe9", "Café"},
		{"UTF-8 with leading space", " \r\n" + xmlDeclaration("UTF-8"), "Café", "Café"},
		{"comment before declaration", "<!-- <?xml version='1.0' encoding='latin1'?> --><?xml version='1.0'?>", "Café", "Café"},
		{"comment without declaration", "<!-- <?xml version='1.0' encoding='latin1'?> -->", "Café", "Café"},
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

func TestUPnPCreateWithXMLDeclarations(t *testing.T) {
	latin := xmlDeclaration("ISO-8859-1")
	utf := xmlDeclaration("UTF-8")
	for _, tc := range []struct {
		name, description, label, reply, readback string
	}{
		{"Latin-1 IGD", latin, "Caf\xe9", latin, latin},
		{"padded description", "\n<!-- router -->\r\n<?xml version='1.0' encoding = 'latin1'?>", "Caf\xe9", utf, utf},
		{"padded probe", utf, "Café", " \n" + utf, utf},
		{"padded readback", utf, "Café", utf, "\r\n" + utf},
		{"nonstandard standalone in description", nonstandardStandalone, "Café", utf, utf},
		{"nonstandard standalone in probe and create", utf, "Café", nonstandardStandalone, utf},
		{"nonstandard standalone in readback", utf, "Café", utf, nonstandardStandalone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desc := tc.description + "<root><device><friendlyName>Routeur " + tc.label + "</friendlyName>" +
				serviceXML(WANIPv1, "/ctl/IPConn") + "</device></root>"
			verifyXMLMapping(t, desc, tc.reply, tc.readback)
		})
	}
}

func TestUPnPConflictingAndUnreadableXMLReadback(t *testing.T) {
	const unknown = "<?xml version='1.0' encoding='unknown' standalone='true'?>"
	for _, tc := range []struct {
		name        string
		readback    *http.Response
		wantDispute bool
	}{
		{"another listener", withXMLProlog(nonstandardStandalone, foreignMapping()), true},
		{"conflicting BOM", withXMLProlog(utf8BOM+xmlDeclaration("latin1"), installedMapping("120")), false},
		{"unknown encoding", withXMLProlog(unknown, installedMapping("120")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var actions []string
			client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				actions = append(actions, action)
				if action == "GetSpecificPortMappingEntry" {
					return tc.readback, nil
				}
				return successfulMapping(req), nil
			}}
			result := client.Create(t.Context(), request())
			want := []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}
			// Evidence of another listener rules out rollback even after a successful write.
			if !tc.wantDispute {
				want = append(want, "DeletePortMapping")
			}
			if result.Status != r.LeaseLost || !errors.Is(result.Err, r.ErrInvalidResponse) ||
				(result.DisputedPort != nil) != tc.wantDispute || !slices.Equal(actions, want) {
				t.Fatalf("Create status=%v disputed=%v actions=%v err=%v", result.Status, result.DisputedPort, actions, result.Err)
			}
		})
	}
}

func verifyXMLMapping(t *testing.T, desc, prolog, readback string) {
	t.Helper()
	route := testUPnPRoute()

	var actions []string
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
				return nil, fmt.Errorf("unexpected control URL %s", req.URL)
			}
			action, args, err := parseSOAPRequest(req)
			if err != nil {
				return nil, err
			}
			actions = append(actions, action)
			if action == "AddPortMapping" && args["NewPortMappingDescription"] == "" {
				return nil, errors.New("missing mapping marker")
			}
			if action == "GetSpecificPortMappingEntry" {
				// Echoing the marker could recover an undecodable AddPortMapping
				// reply and hide a regression in the creation acknowledgment.
				return withXMLProlog(readback, installedMapping("120")), nil
			}
			return withXMLProlog(prolog, successfulMapping(req)), nil
		},
	}
	result := auto.Create(t.Context(), request())
	want := []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}
	if result.Status != r.LeaseGranted || result.Err != nil ||
		result.Lease.External.Addr().String() != "8.8.8.8" || !slices.Equal(actions, want) {
		t.Fatalf("Create status=%v external=%v actions=%v err=%v", result.Status, result.Lease.External, actions, result.Err)
	}
}
