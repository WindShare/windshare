package upnp

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const testDescriptionLocation = "http://192.168.1.1:1900/desc/root.xml"

func serviceXML(kind, control string) string {
	return "<service><serviceType>" + kind + "</serviceType><controlURL>" + control + "</controlURL></service>"
}

func parseTestDescription(body string) ([]Service, error) {
	doc := `<root xmlns="urn:schemas-upnp-org:device-1-0" xmlns:v="urn:vendor">` + body + "</root>"
	return ParseDescription(strings.NewReader(doc), testDescriptionLocation, netip.MustParseAddr("192.168.1.1"), "7")
}

func TestDescriptionIsolatesUnusableServices(t *testing.T) {
	good := serviceXML(WANIPv1, "/ctl")
	for _, tc := range []struct{ name, bad string }{
		{"unused IPv6", serviceXML(WANIPv6Firewall, "")},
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
				if err != nil || !slices.Equal(got, []Service{want}) {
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
		<device><deviceList><device><serviceList>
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := serviceXML(WANIPv1, "ctl") + serviceXML(WANPPP, absolute) + tc.base
			got, err := parseTestDescription(raw)
			if err != nil || len(got) != 2 || got[0].URL != "http://192.168.1.1:1900/desc/ctl" || got[1].URL != absolute {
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
		good + strings.Repeat(serviceXML(WANIPv6Firewall, ""), maxServices),
		good + "</root><root>",
	} {
		if got, err := parseTestDescription(body); len(got) != 0 || !errors.Is(err, r.ErrInvalidResponse) {
			t.Fatalf("invalid document = %+v, %v", got, err)
		}
	}
}
