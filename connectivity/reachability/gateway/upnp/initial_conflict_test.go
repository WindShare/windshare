package upnp

import (
	"context"
	"net/http"
	"net/netip"
	"strconv"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

type conflictDownload struct {
	t      *testing.T
	a      *r.Authority
	now    time.Time
	demand r.Demand
}

func newConflictDownload(t *testing.T, g r.Gateway) *conflictDownload {
	d := &conflictDownload{t: t, now: time.Unix(1000, 0), demand: r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true}}
	d.a = r.New(r.Config{Now: func() time.Time { return d.now }, Gateways: []r.Gateway{g}})
	t.Cleanup(func() { d.a.Close(context.Background()) })
	d.step(0)
	d.step(r.DefaultHeadStart)
	return d
}

func (d *conflictDownload) step(delta time.Duration) bool {
	d.t.Helper()
	d.now = d.now.Add(delta)
	d.demand.Until = d.now.Add(r.DefaultDemandTTL)
	if err := d.a.SetDemand(d.demand); err != nil {
		d.t.Fatal(err)
	}
	return d.a.Reconcile(d.t.Context(), nil).FallbackPending
}

func (d *conflictDownload) resume() {
	d.a.Withdraw(d.demand.ID)
	d.a.Reconcile(d.t.Context(), nil)
	d.now = d.now.Add(r.DefaultGrace)
	d.a.Reconcile(d.t.Context(), nil)
	d.demand.ID += "-resumed"
	d.step(0)
	d.step(r.DefaultHeadStart)
}

func conflictGateway(httpDo HTTPDo, services ...Service) *Auto {
	route := testUPnPRoute()
	return &Auto{Gateway: route.gateway, Egress: route.egress, HTTP: httpDo,
		discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
			publish.offer(services...)
			return nil
		}}
}

func TestInitialConflictPreservesAlternateOnResume(t *testing.T) {
	for _, tc := range []struct {
		name, kind, alternateFault string
		refresh                    bool
	}{
		{"occupied alternate", WANIPv1, "occupied", false},
		{"rejected alternate", WANPPP, "724", false},
		{"second conflict", WANIPv1, "718", false},
		{"successful alternate", WANIPv1, "", false},
		{"catalog refresh after fixed fallback", WANIPv2, "occupied", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var preferred, suggestions, checks, grants, deletes int
			var installed, rejected string
			fault := tc.alternateFault
			g := conflictGateway(func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				port := args["NewExternalPort"]
				switch action {
				case "AddAnyPortMapping":
					if port == "4000" {
						suggestions++
					}
					return soapFailure("501"), nil
				case "AddPortMapping":
					if port == "4000" {
						preferred++
						return soapFailure("718"), nil
					}
					if port == rejected {
						t.Errorf("retried rejected alternate %s", port)
					}
					if fault != "" {
						if fault == "718" {
							rejected = port
						}
						return soapFailure(fault), nil
					}
					installed = port
					grants++
				case "GetSpecificPortMappingEntry":
					if port == "4000" {
						checks++
						return foreignMapping(), nil
					}
					if port != installed {
						if fault == "occupied" {
							rejected = port
							return foreignMapping(), nil
						}
						return soapFailure("714"), nil
					}
				case "DeletePortMapping":
					if port != installed {
						t.Errorf("deleted %s, own %s", port, installed)
					}
					deletes++
					installed = ""
				}
				return successfulMapping(req), nil
			}, service(tc.kind))
			d := newConflictDownload(t, g)
			if preferred != 1 || (len(d.a.Facts()) == 1) != (fault == "") {
				t.Fatal("initial reservation", preferred, d.a.Facts())
			}
			initialGrants, initialSuggestions := grants, suggestions
			fault = ""
			if tc.refresh {
				d.a.RefreshUnavailable([]r.GatewayNetwork{d.demand.Endpoint.GatewayNetwork()})
				d.step(0)
			} else {
				d.demand.Endpoint.Generation++
				d.resume()
			}
			d.resume()
			if preferred != 1 || checks != 0 || suggestions != initialSuggestions || grants != initialGrants+2 || deletes != grants-1 || len(d.a.Facts()) != 1 {
				t.Fatalf("preferred=%d checks=%d suggestions=%d grants=%d deletes=%d facts=%v", preferred, checks, suggestions, grants, deletes, d.a.Facts())
			}
			if rejected != "" {
				// A new listener can prefer the port that was occupied during the probe or the write.
				port, err := strconv.ParseUint(rejected, 10, 16)
				if err != nil {
					t.Fatal(err)
				}
				d.demand.Endpoint.Local = netip.AddrPortFrom(d.demand.Endpoint.Local.Addr(), uint16(port))
				fault = "occupied"
				d.resume()
				if len(d.a.Facts()) != 0 {
					t.Fatal("reused rejected alternate")
				}
			}
		})
	}
}

func TestInitialConflictRequiresConfirmedVacancy(t *testing.T) {
	for _, vacant := range []bool{false, true} {
		t.Run(strconv.FormatBool(vacant), func(t *testing.T) {
			var writes, checks int
			client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				switch action {
				case "AddPortMapping":
					writes++
					if writes == 1 {
						return soapFailure("718"), nil
					}
					if !vacant || checks != 1 || args["NewExternalPort"] != "4000" {
						t.Errorf("unverified write %v", args)
					}
				case "GetSpecificPortMappingEntry":
					if args["NewExternalPort"] != "4000" {
						return foreignMapping(), nil
					}
					if writes == 1 {
						checks++
						if vacant {
							return soapFailure("714"), nil
						}
						return foreignMapping(), nil
					}
				}
				return successfulMapping(req), nil
			}}
			d := newConflictDownload(t, client)
			recorded := d.now
			d.demand.Endpoint.Generation++
			d.a.SetGateways(d.demand.Endpoint.Generation, []r.Gateway{&Client{Service: client.Service, HTTP: client.HTTP}})
			d.resume()
			d.a.RefreshUnavailable([]r.GatewayNetwork{d.demand.Endpoint.GatewayNetwork()})
			d.step(0)
			if writes != 1 || checks != 0 {
				t.Fatal("early access", writes, checks)
			}
			if pending := d.step(recorded.Add(r.DefaultLeaseTTL).Sub(d.now)); pending != vacant || checks != 1 || writes != 1 {
				t.Fatal("expected one read before recovery", pending, checks, writes)
			}
			d.step(0)
			d.step(r.DefaultOperationTimeout)
			if checks != 1 || (len(d.a.Facts()) == 1) != vacant {
				t.Fatal(checks, d.a.Facts())
			}
		})
	}
}

func TestInitialConflictSurvivesIndependentWANGrant(t *testing.T) {
	primary := service(WANIPv1)
	second, third := service(WANPPP), service(WANIPv1)
	second.URL = "http://192.168.1.1/other"
	third.URL = "http://192.168.1.1/backup"
	rejections := make(map[string]int)
	var backupUnavailable bool
	var alternateChecks, tcpWrites int
	g := conflictGateway(func(req *http.Request) (*http.Response, error) {
		action, args := readSOAPRequest(t, req)
		if action == "GetExternalIPAddress" {
			return successfulMapping(req), nil
		}
		if args["NewProtocol"] == "TCP" {
			if action == "AddPortMapping" {
				tcpWrites++
				if args["NewExternalPort"] != "4000" {
					t.Error("UDP rejection moved TCP to an alternate port")
				}
			}
			return successfulMapping(req), nil
		}
		if req.URL.String() == third.URL {
			if action == "AddPortMapping" && backupUnavailable {
				return soapFailure("501"), nil
			}
			return successfulMapping(req), nil
		}
		switch action {
		case "AddPortMapping":
			rejections[req.URL.String()]++
			return soapFailure("718"), nil
		case "GetSpecificPortMappingEntry":
			if args["NewExternalPort"] == "4000" {
				t.Error("premature read of rejected port")
			}
			alternateChecks++
			return foreignMapping(), nil
		}
		t.Errorf("unexpected %s on %s", action, req.URL)
		return nil, r.ErrInvalid
	}, primary, second, third)
	d := newConflictDownload(t, g)
	if facts := d.a.Facts(); len(facts) != 1 || facts[0].External.Port() != 4000 || alternateChecks != 2 {
		t.Fatal("independent WAN blocked", facts, alternateChecks)
	}
	backupUnavailable = true
	d.resume()
	if rejections[primary.URL] != 1 || rejections[second.URL] != 1 || alternateChecks != 4 || len(d.a.Facts()) != 0 {
		t.Fatal("lost WAN-specific conflict", rejections, alternateChecks, d.a.Facts())
	}
	d.demand.Endpoint.Protocol = r.TCP
	d.resume()
	if tcpWrites != 1 || len(d.a.Facts()) != 1 {
		t.Fatal("TCP blocked", tcpWrites, d.a.Facts())
	}
}
