package upnp

import (
	"errors"
	"strings"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const testDescriptionLocation = "http://192.168.1.1:1900/desc/root.xml"

func serviceXML(kind, control string) string {
	return "<service><serviceType>" + kind + "</serviceType><controlURL>" + control + "</controlURL></service>"
}

func parseTestDescription(body string) ([]serviceCandidate, error) {
	doc := `<root xmlns="urn:schemas-upnp-org:device-1-0" xmlns:v="urn:vendor">` + body + "</root>"
	result, err := testUPnPRoute().resolveDescription(strings.NewReader(doc), testDescriptionLocation)
	return result.services, err
}

func TestDescriptionURLBaseResolution(t *testing.T) {
	const (
		root     = "http://192.168.1.1:5431"
		prefix   = root + "/upnp/"
		original = "http://192.168.1.1:1900"
		absolute = "http://192.168.1.1:49152/ctl"
	)
	for _, tc := range []struct{ name, base, control, primary, alternate string }{
		{"different port", prefix, "/ctl", root + "/ctl", original + "/ctl"},
		{"path prefix", prefix, "ctl", prefix + "ctl", original + "/desc/ctl"},
		{"no trailing slash", root, "ctl", root + "/ctl", original + "/desc/ctl"},
		{"split text", root + "<!--split-->&#x2f;upnp/", "ctl<!--split-->&#x2f;ip", prefix + "ctl/ip", original + "/desc/ctl/ip"},
		{"absolute", prefix, absolute, absolute, ""},
		{"network path", prefix, "//192.168.1.1:49152/ctl", absolute, ""},
		{"same endpoint", original + "/other/", "/ctl", original + "/ctl", ""},
		{"empty base port", "http://192.168.1.1:/upnp/", "ctl", "http://192.168.1.1/upnp/ctl", original + "/desc/ctl"},
		{"empty control port", prefix, "http://192.168.1.1:/ctl", "http://192.168.1.1/ctl", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := "<device><serviceList>" + serviceXML(WANPPP, tc.control) + "</serviceList></device>"
			base := "<URLBase>\n " + tc.base + " \n</URLBase>"
			for _, body := range []string{base + device, device + base} {
				got, err := parseTestDescription(body)
				if err != nil || len(got) != 1 || got[0].URL != tc.primary || got[0].locationURL != tc.alternate {
					t.Fatalf("services = %+v, %v", got, err)
				}
			}
		})
	}
}

func TestDescriptionIPv6Base(t *testing.T) {
	const location = "http://[fe80::1]:1900/desc.xml"
	const fallback = "http://[fe80::1]:1900/pinhole"
	for _, tc := range []struct{ host, primary, alternate string }{
		{"[fe80::1]", "http://[fe80::1]:5431/upnp/pinhole", fallback},
		{"[fe80::1%257]", "http://[fe80::1%257]:5431/upnp/pinhole", fallback},
		{"[fe80::1%2512]", fallback, ""},
	} {
		body := "<root><URLBase>http://" + tc.host + ":5431/upnp/</URLBase>" + serviceXML(WANIPv6Firewall, "pinhole") + "</root>"
		doc, err := firewallRoute().resolveDescription(strings.NewReader(body), location)
		if err != nil || len(doc.services) != 1 || doc.services[0].URL != tc.primary || doc.services[0].locationURL != tc.alternate {
			t.Errorf("host %s: %+v, %v", tc.host, doc, err)
		}
	}
}

func TestDescriptionBoundsAndTrust(t *testing.T) {
	const location = "http://192.168.1.1:/root.xml"
	const bom = "\xef\xbb\xbf"
	body := `<?xml version="1.0" encoding="UTF-8"?><root>` + serviceXML(WANIPv2, "/ctl") + serviceXML(WANIPv6Firewall, "pin") + "</root>"
	route := testUPnPRoute()
	doc, err := route.resolveDescription(strings.NewReader(bom+body), location)
	if err != nil || len(doc.services) != 2 || doc.services[0].URL != "http://192.168.1.1/ctl" || doc.services[1].URL != "http://192.168.1.1/pin" {
		t.Fatalf("services = %+v, %v", doc, err)
	}
	for _, bad := range []string{
		"junk" + body, body + "junk", bom + bom + body, body + bom,
		bom + body + strings.Repeat(" ", maxXMLBytes-len(body)), "<root>", "<!DOCTYPE x><root/>",
		"<root><service><service></service></service></root>",
	} {
		if _, err := route.resolveDescription(strings.NewReader(bad), location); !errors.Is(err, r.ErrInvalidResponse) {
			t.Fatalf("accepted invalid description, err = %v", err)
		}
	}
	if _, err := route.resolveDescription(strings.NewReader(body), "http://8.8.8.8/root.xml"); !errors.Is(err, r.ErrInvalidResponse) {
		t.Fatal("accepted untrusted location")
	}
}

func TestDescriptionIsolatesUnusableServices(t *testing.T) {
	good := serviceXML(WANIPv1, "/ctl")
	for _, tc := range []struct{ name, bad string }{
		{"blank PPP", serviceXML(WANPPP, "   ")},
		{"missing control", "<service><serviceType>" + WANIPv2 + "</serviceType></service>"},
		{"nested type", serviceXML(WANIPv2+"<x/>", "/other")},
		{"nested control", serviceXML(WANIPv2, "/other<x/>")},
		{"duplicate control", "<service><serviceType>" + WANIPv2 + "</serviceType><controlURL>/a</controlURL><controlURL>/b</controlURL></service>"},
		{"duplicate type", "<service><serviceType>" + WANIPv2 + "</serviceType><serviceType>" + WANIPv1 + "</serviceType><controlURL>/other</controlURL></service>"},
		{"malformed reference", serviceXML(WANIPv2, "%zz")},
		{"cross gateway", serviceXML(WANIPv2, "http://192.168.1.2/ctl")},
		{"invalid port", serviceXML(WANIPv2, "http://192.168.1.1:65536/ctl")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := service(WANIPv1)
			want.URL = "http://192.168.1.1:1900/ctl"
			for _, pair := range []string{good + tc.bad, tc.bad + good} {
				got, err := parseTestDescription("<device><serviceList>" + pair + "</serviceList></device>")
				if err != nil || len(got) != 1 || got[0].Service != want {
					t.Fatalf("mixed services = %+v, %v", got, err)
				}
			}
			if got, err := parseTestDescription(tc.bad); len(got) != 0 || !errors.Is(err, r.ErrInvalidResponse) {
				t.Fatalf("only unusable service = %+v, %v", got, err)
			}
		})
	}
}

func TestDescriptionIgnoresExtensionSubtrees(t *testing.T) {
	fake := serviceXML(WANIPv2, "/wrong")
	raw := `<v:URLBase>http://192.168.1.1:5431/</v:URLBase>
		<device><URLBase>http://192.168.1.1:5431/ignored/</URLBase><deviceList><device><serviceList>
		<v:X_Extension><v:service><v:controlURL><v:meta/></v:controlURL></v:service></v:X_Extension>
		<X_Unknown>` + fake + `</X_Unknown>
		<v:service><serviceType>` + WANPPP + `</serviceType><controlURL>/wrong</controlURL></v:service>
		<service><serviceType>` + WANIPv1 + `</serviceType><v:serviceType>other</v:serviceType>
		<controlURL>ctl</controlURL><v:controlURL>/wrong</v:controlURL>
		<v:X_Settings>` + fake + `</v:X_Settings></service>
		</serviceList></device></deviceList></device>`
	got, err := parseTestDescription(raw)
	if err != nil || len(got) != 1 || got[0].Type != WANIPv1 || got[0].URL != "http://192.168.1.1:1900/desc/ctl" {
		t.Fatalf("services = %+v, %v", got, err)
	}
}

func TestDescriptionUnusableBaseKeepsLocationAndAbsoluteReferences(t *testing.T) {
	const first = "<URLBase>http://192.168.1.1:5431/upnp/</URLBase>"
	const absolute = "http://192.168.1.1:65535/ctl"
	for _, tc := range []struct{ name, base string }{
		{"duplicate", first + "<URLBase>http://192.168.1.1:5432/</URLBase>"},
		{"repeated identical", first + first + first},
		{"nested", "<URLBase>http://192.168.1.1:5431/<x/></URLBase>"},
		{"zero port", "<URLBase>http://192.168.1.1:0/</URLBase>"},
		{"port overflow", "<URLBase>http://192.168.1.1:65536/</URLBase>"},
		{"empty", "<URLBase>   </URLBase>"},
		{"hostname", "<URLBase>http://router.local:5000/upnp/</URLBase>"},
		{"unspecified", "<URLBase>http://0.0.0.0:5431/upnp/</URLBase>"},
		{"other gateway", "<URLBase>http://8.8.8.8:5431/upnp/</URLBase>"},
		{"non-http", "<URLBase>https://192.168.1.1:5431/upnp/</URLBase>"},
		{"relative", "<URLBase>/upnp/</URLBase>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := serviceXML(WANIPv1, "ctl") + serviceXML(WANPPP, absolute) + tc.base
			got, err := parseTestDescription(raw)
			if err != nil || len(got) != 2 || got[0].URL != "http://192.168.1.1:1900/desc/ctl" || got[1].URL != absolute || got[0].locationURL != "" {
				t.Fatalf("services = %+v, %v", got, err)
			}
		})
	}
}

func TestDescriptionPreservesDocumentLimitsAcrossIgnoredData(t *testing.T) {
	good := serviceXML(WANIPv1, "/ctl")
	for _, body := range []string{
		good + "<v:X_Extension>" + strings.Repeat("<x>", maxXMLDepth) + strings.Repeat("</x>", maxXMLDepth) + "</v:X_Extension>",
		good + "<v:X_Extension><!DOCTYPE ignored></v:X_Extension>",
		strings.Repeat(good, maxServices+1),
		good + "</root><root>",
	} {
		if got, err := parseTestDescription(body); len(got) != 0 || !errors.Is(err, r.ErrInvalidResponse) {
			t.Fatalf("invalid document = %+v, %v", got, err)
		}
	}
}

func TestRejectedServicesDoNotConsumeDiscoverySlots(t *testing.T) {
	good := strings.Repeat(serviceXML(WANIPv1, "/ctl"), maxServices)
	bad := strings.Repeat(serviceXML("other<x/>", "ctl")+serviceXML(WANIPv6Firewall, "")+serviceXML(WANPPP, "%zz"), maxServices)
	for _, body := range []string{bad + good, good + bad} {
		doc, err := testUPnPRoute().resolveDescription(strings.NewReader("<root>"+body+"</root>"), testDescriptionLocation)
		want := serviceRejections{ipv4: maxServices, ipv6: maxServices, unknown: maxServices}
		if err != nil || len(doc.services) != maxServices || doc.rejected != want {
			t.Fatalf("description = %+v, %v", doc, err)
		}
	}
}
