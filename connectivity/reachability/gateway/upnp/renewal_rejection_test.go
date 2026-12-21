package upnp

import (
	"net/http"
	"net/netip"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestRejectedRenewalRespectsOriginalTerm(t *testing.T) {
	for _, mode := range []string{"persistent", "transient", "close at expiry"} {
		t.Run(mode, func(t *testing.T) {
			start := time.Unix(1000, 0)
			now := start
			var creates, renewals, deletes, backupWrites int
			client := &Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "AddAnyPortMapping":
					creates++
					return soapReply(req, "<NewReservedPort>5001</NewReservedPort>"), nil
				case "AddPortMapping":
					renewals++
					if mode != "transient" || renewals == 1 {
						return soapFailure("501"), nil
					}
				case "DeletePortMapping":
					deletes++
				}
				return successfulMapping(req), nil
			}}
			other := service(WANIPv1)
			other.Gateway = netip.MustParseAddr("192.168.1.254")
			other.URL = "http://192.168.1.254/control"
			backup := &Client{Service: other, HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				if action == "AddPortMapping" {
					backupWrites++
				}
				return successfulMapping(req), nil
			}}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client, backup}})
			step := func(age time.Duration) {
				t.Helper()
				now = start.Add(age)
				if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: now.Add(r.DefaultDemandTTL)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}
			step(-r.DefaultHeadStart)
			step(0)
			step(r.DefaultLeaseTTL / 2)
			if facts := a.Facts(); len(facts) != 1 || facts[0].ExpiresAt != start.Add(r.DefaultLeaseTTL) || renewals != 1 {
				t.Fatal("rejection changed the confirmed term", facts, renewals)
			}
			step(r.DefaultLeaseTTL/2 + r.DefaultOperationTimeout)
			if renewals != 2 || creates != 1 || backupWrites != 0 {
				t.Fatal("lost in-term retry", renewals, creates, backupWrites)
			}
			now = start.Add(r.DefaultLeaseTTL)
			if mode == "close at expiry" {
				a.Close(t.Context())
				if deletes != 0 || renewals != 2 {
					t.Fatal("closed using expired ownership", deletes, renewals)
				}
				return
			}
			a.RefreshUnavailable([]r.GatewayNetwork{request().Endpoint.GatewayNetwork()})
			step(r.DefaultLeaseTTL)
			facts := a.Facts()
			a.Close(t.Context())
			if mode == "transient" {
				if len(facts) != 1 || facts[0].GatewayID != client.Service.Gateway.String() || backupWrites != 0 || deletes != 1 {
					t.Fatal("transient rejection displaced the recovered mapping", facts, backupWrites, deletes)
				}
				return
			}
			if len(facts) != 1 || facts[0].GatewayID != other.Gateway.String() || creates != 1 || renewals != 2 || deletes != 0 || backupWrites != 1 {
				t.Fatal("rejected lease displaced independent fallback", facts, creates, renewals, deletes, backupWrites)
			}
		})
	}
}
