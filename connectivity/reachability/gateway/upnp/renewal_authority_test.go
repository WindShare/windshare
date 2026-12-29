package upnp

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func installedMapping(seconds string) *http.Response {
	return describedMapping(seconds, "")
}

func describedMapping(seconds, description string) *http.Response {
	return mappingEntry(seconds, "1", description)
}

func mappingEntry(seconds, enabled, description string) *http.Response {
	body := "<NewLeaseDuration>" + seconds + "</NewLeaseDuration>" +
		"<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort>" +
		"<NewEnabled>" + enabled + "</NewEnabled>"
	if description != "" {
		body += "<NewPortMappingDescription>" + description + "</NewPortMappingDescription>"
	}
	return soapSuccess("GetSpecificPortMappingEntry", body)
}

func TestUPnPRenewalPublicationAuthority(t *testing.T) {
	for _, mode := range []string{"permanent", "missing", "missing-http-ok", "verification-timeout", "renewal-timeout", "foreign-rule", "old-reply"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Unix(100, 0)
			renewing, deleted := false, 0
			var originalDescription string
			client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action := req.Header.Get("SOAPAction")
				switch {
				case strings.Contains(action, "GetExternalIPAddress"):
					return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
				case strings.Contains(action, "AddPortMapping"):
					if !renewing {
						_, fields, err := readSOAPRequestBody(req.Body)
						if err != nil {
							return nil, err
						}
						originalDescription = fields["NewPortMappingDescription"]
					}
					if renewing && (mode == "foreign-rule" || mode == "old-reply") {
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					}
					if renewing && mode == "renewal-timeout" {
						return nil, context.DeadlineExceeded
					}
				case strings.Contains(action, "GetSpecificPortMappingEntry"):
					if renewing {
						switch mode {
						case "foreign-rule":
							return describedMapping("120", "another-program"), nil
						case "old-reply":
							return describedMapping("120", originalDescription), nil
						case "permanent":
							return installedMapping("0"), nil
						case "missing":
							return soapFailure("714"), nil
						case "missing-http-ok":
							response := soapFailure("714")
							response.StatusCode = http.StatusOK
							return response, nil
						case "verification-timeout":
							return nil, context.DeadlineExceeded
						}
					}
					return installedMapping("120"), nil
				case strings.Contains(action, "DeletePortMapping"):
					deleted++
				}
				return soapReply(req, ""), nil
			}}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
			d := r.Demand{ID: "path", Endpoint: request().Endpoint, Until: now.Add(time.Minute), Content: true}
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
			a.Reconcile(context.Background(), nil)
			now = now.Add(r.DefaultHeadStart)
			a.Reconcile(context.Background(), nil)
			if len(a.Facts()) != 1 {
				t.Fatal("initial mapping not published")
			}
			original := a.Facts()[0]
			now = now.Add(time.Minute)
			d.Until = now.Add(time.Minute)
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
			<-a.Changes()
			renewing = true
			a.Reconcile(context.Background(), nil)
			lost := mode == "permanent" || mode == "missing" || mode == "missing-http-ok" || mode == "foreign-rule"
			if lost {
				if len(a.Facts()) != 0 {
					t.Fatal("revoked/missing mapping remains published")
				}
				select {
				case <-a.Changes():
				default:
					t.Fatal("candidate consumers were not notified")
				}
			} else if facts := a.Facts(); len(facts) != 1 || facts[0] != original {
				t.Fatal("transient error changed unexpired authority", facts)
			}
			wantDeletes := 0
			if mode == "permanent" {
				wantDeletes = 1
			}
			if deleted != wantDeletes {
				t.Fatalf("deletions %d, want %d", deleted, wantDeletes)
			}
			a.Close(t.Context())
			if lost && deleted != wantDeletes {
				t.Fatal("close must not delete a lost mapping")
			}
		})
	}
}

func TestUPnPPinholeRenewalLoss(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		direct bool
	}{
		{"missing", http.StatusInternalServerError, false},
		{"missing-http-ok", http.StatusOK, false},
		{"retain-only", http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var created int
			var renewed, deleted []string
			client := &Client{Service: ipv6Service(WANIPv6Firewall), HTTP: func(req *http.Request) (*http.Response, error) {
				action, fields, err := readSOAPRequestBody(req.Body)
				if err != nil {
					return nil, err
				}
				switch action {
				case "GetFirewallStatus":
					return soapReply(req, "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>1</InboundPinholeAllowed>"), nil
				case "AddPinhole":
					created++
					return soapReply(req, "<UniqueID>"+strconv.Itoa(created)+"</UniqueID>"), nil
				case "UpdatePinhole":
					renewed = append(renewed, fields["UniqueID"])
					if len(renewed) == 1 {
						return nil, context.DeadlineExceeded
					}
					response := soapFailure("704")
					response.StatusCode = tc.status
					return response, nil
				case "DeletePinhole":
					deleted = append(deleted, fields["UniqueID"])
				default:
					t.Errorf("unexpected action %s", action)
				}
				return soapReply(req, ""), nil
			}}
			now := time.Unix(100, 0)
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
			d := r.Demand{ID: "path", Endpoint: request().Endpoint, Content: true}
			d.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
			reconcile := func(after time.Duration) []r.Fact {
				t.Helper()
				now = now.Add(after)
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				return a.Facts()
			}
			reconcile(0)
			initial := reconcile(r.DefaultHeadStart)
			if len(initial) != 2 {
				t.Fatal("expected native IPv6 and a pinhole", initial)
			}
			d.Direct, d.RetainLease = tc.direct, tc.direct
			if facts := reconcile(r.DefaultLeaseTTL / 2); !slices.Equal(facts, initial) {
				t.Fatal("timeout changed the unexpired lease", facts)
			}
			if facts := reconcile(r.DefaultOperationTimeout); len(facts) != 1 || facts[0].Kind != "native-ipv6" {
				t.Fatal("missing pinhole must leave only native IPv6", facts)
			}
			facts := reconcile(r.DefaultOperationTimeout)
			a.Close(t.Context())
			if !slices.Equal(renewed, []string{"1", "1"}) {
				t.Fatal("unexpected renewal attempts", renewed)
			}
			if tc.direct {
				if created != 1 || len(deleted) != 0 {
					t.Fatal("retain-only demand recreated or deleted a missing pinhole", created, deleted)
				}
			} else if created != 2 || len(facts) != 2 || !slices.Equal(deleted, []string{"2"}) {
				t.Fatal("expected only the replacement pinhole to be published and cleaned up", created, facts, deleted)
			}
		})
	}
}

func TestInvalidUPnPCreateCleansUpAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deleted := false
	client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
		switch action := req.Header.Get("SOAPAction"); {
		case strings.Contains(action, "GetExternalIPAddress"):
			return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
		case strings.Contains(action, "GetSpecificPortMappingEntry"):
			cancel()
			return nil, ctx.Err()
		case strings.Contains(action, "DeletePortMapping"):
			deleted = true
			deadline, ok := req.Context().Deadline()
			if req.Context().Err() != nil || !ok || time.Until(deadline) > r.DefaultOperationTimeout {
				t.Error("cleanup not independently bounded")
			}
		}
		return soapReply(req, ""), nil
	}}
	err := client.Create(ctx, request()).Err
	if !errors.Is(err, r.ErrLeaseLost) || !deleted {
		t.Fatal("late invalid installation retained", err)
	}
}
