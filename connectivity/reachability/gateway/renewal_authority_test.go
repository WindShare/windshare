package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func installedMapping(seconds string) *http.Response {
	return describedMapping(seconds, "")
}

func describedMapping(seconds, description string) *http.Response {
	body := "<NewLeaseDuration>" + seconds + "</NewLeaseDuration><NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>1</NewEnabled>"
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
			client := &UPnP{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action := req.Header.Get("SOAPAction")
				switch {
				case strings.Contains(action, "GetExternalIPAddress"):
					return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
				case strings.Contains(action, "AddPortMapping"):
					if !renewing {
						message, err := readSOAP(req.Body)
						if err != nil {
							return nil, err
						}
						originalDescription = message.fields["NewPortMappingDescription"]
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

func TestDatagramRenewalExplicitLossAndTransientRetention(t *testing.T) {
	for _, protocol := range []string{"PCP", "NAT-PMP"} {
		for _, mode := range []string{"zero-lifetime", "invalid-lifetime", "timeout"} {
			t.Run(protocol+"/"+mode, func(t *testing.T) {
				renewing, deletes := false, 0
				exchange := func(ctx context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					if len(body) == 2 {
						return pmpResponse(body), nil
					}
					response := pcpResponse
					requestOffset, responseOffset := 4, 4
					if protocol == "NAT-PMP" {
						response = pmpResponse
						requestOffset, responseOffset = 8, 12
					}
					reply := response(body)
					if binary.BigEndian.Uint32(body[requestOffset:requestOffset+4]) == 0 {
						deletes++
						if ctx.Err() != nil {
							t.Error("cleanup inherited canceled context")
						}
						return reply, nil
					}
					if renewing {
						switch mode {
						case "timeout":
							return nil, context.DeadlineExceeded
						case "zero-lifetime":
							binary.BigEndian.PutUint32(reply[responseOffset:responseOffset+4], 0)
						case "invalid-lifetime":
							binary.BigEndian.PutUint32(reply[responseOffset:responseOffset+4], 121)
						}
					}
					return reply, nil
				}
				var client r.Gateway = &PCP{Egress: "7", Server: netip.MustParseAddrPort("192.168.1.1:5351"), Exchange: exchange}
				if protocol == "NAT-PMP" {
					client = &NATPMP{Egress: "7", Server: netip.MustParseAddrPort("192.168.1.1:5351"), Exchange: exchange}
				}
				now := time.Unix(100, 0)
				a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
				defer a.Close(context.Background())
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
				now = now.Add(time.Minute)
				d.Until = now.Add(time.Minute)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				renewing = true
				a.Reconcile(context.Background(), nil)
				wantFacts, wantDeletes := 0, 0
				if mode == "timeout" {
					wantFacts = 1
				}
				if mode == "invalid-lifetime" {
					wantDeletes = 1
				}
				if len(a.Facts()) != wantFacts || deletes != wantDeletes {
					t.Fatalf("facts=%d deletes=%d", len(a.Facts()), deletes)
				}
			})
		}
	}
}

func TestInvalidUPnPCreateCleansUpAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deleted := false
	client := &UPnP{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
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
	_, err := client.Create(ctx, request())
	if !errors.Is(err, r.ErrLeaseLost) || !deleted {
		t.Fatal("late invalid installation retained", err)
	}
}
