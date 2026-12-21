package upnp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func foreignMapping() *http.Response {
	return soapSuccess("GetSpecificPortMappingEntry", "<NewLeaseDuration>120</NewLeaseDuration><NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>6000</NewInternalPort><NewEnabled>1</NewEnabled>")
}

func TestUPnPAlternateRequiresConfirmedVacancy(t *testing.T) {
	for _, tc := range []struct {
		name           string
		lookup         func() (*http.Response, error)
		wantRejections int
	}{
		{"another local listener", func() (*http.Response, error) { return foreignMapping(), nil }, 2},
		{"unknown", func() (*http.Response, error) { return nil, io.ErrUnexpectedEOF }, 1},
		{"denied", func() (*http.Response, error) { return soapFailure("606"), nil }, 1},
		{"contradictory status", func() (*http.Response, error) {
			resp := soapFailure("714")
			resp.StatusCode = http.StatusOK
			return resp, nil
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var actions []string
			client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				actions = append(actions, action)
				switch action {
				case "GetExternalIPAddress":
					return successfulMapping(req), nil
				case "AddPortMapping":
					return soapFailure("718"), nil
				case "GetSpecificPortMappingEntry":
					if args["NewExternalPort"] == "4000" {
						t.Fatal("checked the original port")
					}
					return tc.lookup()
				default:
					t.Fatal(action)
					return nil, nil
				}
			}}
			result := client.Create(t.Context(), request())
			if len(result.RejectedPorts) != tc.wantRejections || result.Outstanding != nil {
				t.Fatal("probe confused occupation, read failure or pending write", result)
			}
			err := result.Err
			if err == nil || !slices.Equal(actions, []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}) {
				t.Fatal(actions, err)
			}
		})
	}
}

func TestAutoUPnPUnsentCreation(t *testing.T) {
	dialFailure := &url.Error{Op: "Post", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}
	for _, tc := range []struct {
		name, serviceType, action string
		cancel                    bool
	}{
		{"fixed port", WANIPv1, "AddPortMapping", false},
		{"automatic port", WANIPv2, "AddAnyPortMapping", false},
		{"IPv6 pinhole", WANIPv6Firewall, "AddPinhole", false},
		{"caller canceled", WANIPv1, "AddPortMapping", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			route := testUPnPRoute()
			req := request()
			primary := service(tc.serviceType)
			backup := service(WANPPP)
			backup.URL = "http://192.168.1.1:8081/backup"
			if tc.serviceType == WANIPv6Firewall {
				route = firewallRoute()
				req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
				primary = ipv6Service(WANIPv6Firewall)
				backup = ipv6Service(WANIPv6Firewall)
				backup.URL = "http://[fe80::1]:8081/backup"
			}
			var attempts int
			auto := Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{primary, backup})
					return nil
				},
				HTTP: func(httpReq *http.Request) (*http.Response, error) {
					if httpReq.URL.String() == backup.URL {
						if tc.cancel {
							t.Error("used backup after cancellation")
						}
						return successfulMapping(httpReq), nil
					}
					action, _ := readSOAPRequest(t, httpReq)
					switch action {
					case "GetExternalIPAddress", "GetFirewallStatus":
						return successfulMapping(httpReq), nil
					case tc.action:
						attempts++
						if tc.cancel {
							cancel()
						}
						return nil, dialFailure
					case "GetSpecificPortMappingEntry":
						t.Error("queried an existing rule after an unsent write")
						return installedMapping("0"), nil
					default:
						t.Errorf("unexpected primary action %s", action)
						return nil, r.ErrInvalid
					}
				},
			}
			leaseResult := auto.Create(ctx, req)
			lease, err := leaseResult.Lease, leaseResult.Err
			if attempts != 1 {
				t.Fatal("primary creation attempts", attempts)
			}
			if tc.cancel {
				if !errors.Is(err, context.Canceled) || lease.External.IsValid() {
					t.Fatal(lease, err)
				}
			} else if err != nil || !lease.External.IsValid() || lease.Token.(autoToken).service.URL != backup.URL {
				t.Fatal(lease, err)
			}
		})
	}
}

func TestAutoUPnPReconcilesUncertainFixedPort(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		writeErr              error
		reply                 func(string) (*http.Response, error)
		wantLease, wantDelete bool
	}{
		{"matching finite rule", nil, func(id string) (*http.Response, error) { return describedMapping("120", id), nil }, true, false},
		{"lost response", io.ErrUnexpectedEOF, func(id string) (*http.Response, error) { return describedMapping("120", id), nil }, true, false},
		{"matching permanent rule", nil, func(id string) (*http.Response, error) { return describedMapping("0", id), nil }, false, true},
		{"anonymous finite rule", nil, func(string) (*http.Response, error) { return installedMapping("120"), nil }, false, false},
		{"anonymous permanent rule", nil, func(string) (*http.Response, error) { return installedMapping("0"), nil }, false, false},
		{"existing permanent rule", io.ErrUnexpectedEOF, func(string) (*http.Response, error) { return describedMapping("0", "user-rule"), nil }, false, false},
		{"another operation", nil, func(string) (*http.Response, error) { return describedMapping("120", "WindShare"), nil }, false, false},
		{"truncated description", nil, func(id string) (*http.Response, error) { return describedMapping("0", id[:len(id)-1]), nil }, false, false},
		{"different listener", nil, func(string) (*http.Response, error) { return foreignMapping(), nil }, false, false},
		{"missing", nil, func(string) (*http.Response, error) { return soapFailure("714"), nil }, false, false},
		{"unreadable", nil, func(string) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }, false, false},
		{"read action rejected", nil, func(string) (*http.Response, error) { return soapFailure("401"), nil }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testUPnPRoute()
			var actions []string
			var description string
			auto := Auto{Gateway: route.gateway, Egress: route.egress,
				discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
					publish([]Service{service(WANIPv1), service(WANPPP)})
					return nil
				},
				HTTP: func(req *http.Request) (*http.Response, error) {
					action, args := readSOAPRequest(t, req)
					actions = append(actions, action)
					if action != "GetExternalIPAddress" && args["NewExternalPort"] != "4000" {
						t.Fatal(args)
					}
					switch action {
					case "AddPortMapping":
						description = args["NewPortMappingDescription"]
						if description == "" {
							t.Fatal("missing write identifier")
						}
						if tc.writeErr != nil {
							return nil, tc.writeErr
						}
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					case "GetSpecificPortMappingEntry":
						return tc.reply(description)
					default:
						return successfulMapping(req), nil
					}
				},
			}
			leaseResult := auto.Create(t.Context(), request())
			lease, err := leaseResult.Lease, leaseResult.Err
			want := []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}
			if tc.wantDelete {
				want = append(want, "DeletePortMapping")
			}
			if !slices.Equal(actions, want) || (err == nil) != tc.wantLease || lease.External.IsValid() != tc.wantLease {
				t.Fatal(lease, err, actions)
			}
			if tc.wantDelete && !errors.Is(err, r.ErrLeaseLost) {
				t.Fatal(err)
			}
		})
	}
}

func TestUPnPUnconfirmedRenewalRequiresFreshEvidence(t *testing.T) {
	incompleteMapping := func(description string) *http.Response {
		return soapSuccess("GetSpecificPortMappingEntry", "<NewLeaseDuration>0</NewLeaseDuration><NewPortMappingDescription>"+description+"</NewPortMappingDescription>")
	}
	for _, tc := range []struct {
		name                            string
		reply                           func(previous, current string) *http.Response
		wantRenew, wantLost, wantDelete bool
	}{
		{"renewed", func(_, current string) *http.Response { return describedMapping("90", current) }, true, false, false},
		{"old lease", func(previous, _ string) *http.Response { return describedMapping("120", previous) }, false, false, false},
		{"old permanent", func(previous, _ string) *http.Response { return describedMapping("0", previous) }, false, true, false},
		{"foreign permanent", func(_, _ string) *http.Response { return describedMapping("0", "user-rule") }, false, true, false},
		{"anonymous permanent", func(_, _ string) *http.Response { return installedMapping("0") }, false, true, false},
		{"own permanent", func(_, current string) *http.Response { return describedMapping("0", current) }, false, true, true},
		{"incomplete renewal", func(_, current string) *http.Response { return incompleteMapping(current) }, false, true, true},
		{"incomplete old lease", func(previous, _ string) *http.Response { return incompleteMapping(previous) }, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var previous, current string
			var actions []string
			client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				actions = append(actions, action)
				switch action {
				case "AddPortMapping":
					if previous == "" {
						previous = args["NewPortMappingDescription"]
						return soapReply(req, ""), nil
					}
					current = args["NewPortMappingDescription"]
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				case "GetSpecificPortMappingEntry":
					if current == "" {
						return describedMapping("120", previous), nil
					}
					return tc.reply(previous, current), nil
				}
				return successfulMapping(req), nil
			}}
			leaseResult := client.Create(t.Context(), request())
			lease, err := leaseResult.Lease, leaseResult.Err
			if err != nil {
				t.Fatal(err)
			}
			actions = nil
			renewedResult := client.Renew(t.Context(), request(), lease)
			renewed, err := renewedResult.Lease, renewedResult.Err
			want := []string{"AddPortMapping", "GetSpecificPortMappingEntry"}
			if tc.wantDelete {
				want = append(want, "DeletePortMapping")
			}
			if current == "" || current == previous || !slices.Equal(actions, want) || (err == nil) != tc.wantRenew || (renewedResult.Status == r.LeaseLost) != tc.wantLost {
				t.Fatal(actions, renewed, err)
			}
			if (renewedResult.Retry == r.RetryWithBackoff) != (!tc.wantRenew && !tc.wantLost) {
				t.Fatal("renewal classification ignored the readback", err)
			}
			if tc.wantRenew && (renewed.External != lease.External || renewed.Lifetime != 90*time.Second) {
				t.Fatal(renewed)
			}
		})
	}
}

func TestUPnPRetainedMappingCleanup(t *testing.T) {
	for _, tc := range []struct {
		name            string
		validRenewals   int
		invalidDuration string
	}{
		{"permanent on first renewal", 0, "0"},
		{"over limit after two renewals", 2, "121"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			var actions []string
			var originalMarker string
			duration := "120"
			client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				actions = append(actions, action)
				switch action {
				case "AddPortMapping":
					marker := args["NewPortMappingDescription"]
					switch originalMarker {
					case "":
						originalMarker = marker
					case marker:
						t.Error("renewal reused the initial marker")
					}
				case "GetSpecificPortMappingEntry":
					return describedMapping(duration, originalMarker), nil
				case "DeletePortMapping":
					if args["NewExternalPort"] != "4000" || args["NewProtocol"] != "UDP" {
						t.Error("wrong cleanup target", args)
					}
				}
				return successfulMapping(req), nil
			}}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
			d := r.Demand{ID: "direct", Endpoint: request().Endpoint, Content: true}
			step := func(delta time.Duration) {
				t.Helper()
				now = now.Add(delta)
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}

			step(0)
			step(r.DefaultHeadStart)
			if originalMarker == "" || !slices.Equal(actions, []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}) {
				t.Fatal("unexpected installation", actions)
			}
			d.Direct, d.RetainLease = true, true
			renew := []string{"AddPortMapping", "GetSpecificPortMappingEntry"}
			for range tc.validRenewals {
				actions = nil
				step(r.DefaultLeaseTTL / 2)
				facts := a.Facts()
				if !slices.Equal(actions, renew) || len(facts) != 1 || !facts[0].ExpiresAt.Equal(now.Add(r.DefaultLeaseTTL)) {
					t.Fatal("valid renewal with unchanged description", actions, facts)
				}
			}

			actions = nil
			duration = tc.invalidDuration
			step(r.DefaultLeaseTTL / 2)
			if !slices.Equal(actions, append(renew, "DeletePortMapping")) || len(a.Facts()) != 0 {
				t.Fatal("expected a single rollback and withdrawal", actions, a.Facts())
			}
			actions = nil
			step(r.DefaultGrace)
			a.Close(t.Context())
			if len(actions) != 0 {
				t.Fatal("retained demand recreated or deleted a lost lease", actions)
			}
		})
	}
}

func TestUPnPAcknowledgedRenewalCleanup(t *testing.T) {
	const (
		client    = "<NewInternalClient>192.168.1.2</NewInternalClient>"
		port      = "<NewInternalPort>4000</NewInternalPort>"
		permanent = "<NewLeaseDuration>0</NewLeaseDuration>"
		overLimit = "<NewLeaseDuration>121</NewLeaseDuration>"
	)
	for _, tc := range []struct {
		name, initial, renewed, fields string
		wantDelete                     bool
	}{
		{"never echoed", "", "$original", client + port + permanent, true},
		{"rewritten by gateway", "router", "router", client + port + permanent, true},
		{"truncated description", "$original", "WindShare", client + port + permanent, true},
		{"other mapping", "$original", "other", client + port + permanent, true},
		{"over limit rewritten", "router", "router", client + port + overLimit, true},
		{"partial target", "$original", "$original", client + permanent, false},
		{"conflicting target", "$original", "$original", client + "<NewInternalPort>6000</NewInternalPort>" + permanent, false},
		{"missing duration", "$original", "$original", client + port, false},
		{"invalid duration", "$original", "$original", client + port + "<NewLeaseDuration>bad</NewLeaseDuration>", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var marker string
			renewing := false
			var actions []string
			gateway := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				actions = append(actions, action)
				switch action {
				case "AddPortMapping":
					if marker == "" {
						marker = args["NewPortMappingDescription"]
					}
				case "GetSpecificPortMappingEntry":
					if !renewing {
						return describedMapping("120", strings.Replace(tc.initial, "$original", marker, 1)), nil
					}
					description := strings.Replace(tc.renewed, "$original", marker, 1)
					return soapReply(req, "<NewEnabled>1</NewEnabled>"+tc.fields+"<NewPortMappingDescription>"+description+"</NewPortMappingDescription>"), nil
				case "DeletePortMapping":
					if args["NewExternalPort"] != "4000" || args["NewProtocol"] != "UDP" {
						t.Fatal("wrong cleanup target", args)
					}
				}
				return successfulMapping(req), nil
			}}
			leaseResult := gateway.Create(t.Context(), request())
			lease, err := leaseResult.Lease, leaseResult.Err
			if err != nil {
				t.Fatal(err)
			}
			renewing = true
			actions = nil
			err = gateway.Renew(t.Context(), request(), lease).Err
			want := []string{"AddPortMapping", "GetSpecificPortMappingEntry"}
			if tc.wantDelete {
				want = append(want, "DeletePortMapping")
			}
			if !errors.Is(err, r.ErrLeaseLost) || !slices.Equal(actions, want) {
				t.Fatal("unexpected renewal cleanup or error", actions, err)
			}
		})
	}
}

func TestUPnPMappingReadback(t *testing.T) {
	const (
		client    = "<NewInternalClient>192.168.1.2</NewInternalClient>"
		port      = "<NewInternalPort>4000</NewInternalPort>"
		current   = "<NewPortMappingDescription>$write</NewPortMappingDescription>"
		other     = "<NewPortMappingDescription>other-rule</NewPortMappingDescription>"
		truncated = "<NewPortMappingDescription>WindShare</NewPortMappingDescription>"
		permanent = "<NewLeaseDuration>0</NewLeaseDuration>"
		overLimit = "<NewLeaseDuration>121</NewLeaseDuration>"
		finite    = "<NewLeaseDuration>120</NewLeaseDuration>"
	)
	for _, tc := range []struct {
		name, fields          string
		writeErr              error
		wantLease, wantDelete bool
	}{
		{"missing client", port + permanent + current, nil, false, true},
		{"missing port", client + permanent + current, nil, false, true},
		{"lost reply and missing target", permanent + current, io.ErrUnexpectedEOF, false, true},
		{"finite but incomplete", client + finite + current, nil, false, true},
		{"missing client and marker", port + permanent, nil, false, false},
		{"missing port and foreign marker", client + permanent + other, nil, false, false},
		{"different client", "<NewInternalClient>192.168.1.3</NewInternalClient>" + permanent + current, nil, false, false},
		{"different port", "<NewInternalPort>6000</NewInternalPort>" + permanent + current, io.ErrUnexpectedEOF, false, false},
		{"acknowledged permanent rewritten", client + port + permanent + other, nil, false, true},
		{"acknowledged permanent truncated", client + port + permanent + truncated, nil, false, true},
		{"acknowledged over-limit rewritten", client + port + overLimit + other, nil, false, true},
		{"uncertain permanent rewritten", client + port + permanent + other, io.ErrUnexpectedEOF, false, false},
		{"uncertain over-limit rewritten", client + port + overLimit + other, io.ErrUnexpectedEOF, false, false},
		{"rewritten description", client + port + finite + other, nil, true, false},
		{"omitted description", client + port + finite, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var marker string
			var actions []string
			gateway := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				actions = append(actions, action)
				switch action {
				case "AddPortMapping":
					marker = args["NewPortMappingDescription"]
					if !strings.HasPrefix(marker, mappingDescriptionPrefix) || len(marker) != len(mappingDescriptionPrefix)+mappingIDLength || len(marker) > 15 {
						t.Fatalf("unexpected mapping description %q (len=%d)", marker, len(marker))
					}
					if tc.writeErr != nil {
						return nil, tc.writeErr
					}
				case "GetSpecificPortMappingEntry":
					return soapReply(req, "<NewEnabled>1</NewEnabled>"+strings.Replace(tc.fields, "$write", marker, 1)), nil
				case "DeletePortMapping":
					if args["NewExternalPort"] != "4000" || args["NewProtocol"] != "UDP" {
						t.Fatal("wrong cleanup target", args)
					}
				}
				return successfulMapping(req), nil
			}}
			leaseResult := gateway.Create(t.Context(), request())
			lease, err := leaseResult.Lease, leaseResult.Err
			want := []string{"GetExternalIPAddress", "AddPortMapping", "GetSpecificPortMappingEntry"}
			if tc.wantDelete {
				want = append(want, "DeletePortMapping")
			}
			if !slices.Equal(actions, want) || lease.External.IsValid() != tc.wantLease || (err == nil) != tc.wantLease {
				t.Fatal(actions, lease, err)
			}
			if tc.writeErr != nil && !errors.Is(err, tc.writeErr) {
				t.Fatal("lost original write error", err)
			}
		})
	}
}

func TestUPnPRejectsUnownedLeaseOperations(t *testing.T) {
	client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
		t.Fatal("unowned mapping reached the gateway", req.Header.Get("SOAPAction"))
		return nil, nil
	}}
	udp := request().Endpoint
	tcp := udp
	tcp.Protocol = r.TCP
	for _, token := range []any{
		nil,
		mappingToken{endpoint: udp, port: 45000, issuedMarker: "different-port"},
		mappingToken{endpoint: tcp, port: 4000, issuedMarker: "different-protocol"},
	} {
		lease := r.Lease{External: netip.MustParseAddrPort("8.8.8.8:4000"), Token: token}
		if err := client.Renew(t.Context(), request(), lease).Err; !errors.Is(err, r.ErrInvalid) {
			t.Fatal(err)
		}
		if err := client.Delete(t.Context(), request(), lease); !errors.Is(err, r.ErrInvalid) {
			t.Fatal(err)
		}
	}
}

func TestUPnPAlternatePortRequiresItsOwnWrite(t *testing.T) {
	for _, echoCurrent := range []bool{false, true} {
		var original, alternate, port string
		client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
			action, args := readSOAPRequest(t, req)
			switch action {
			case "AddPortMapping":
				if original == "" {
					original = args["NewPortMappingDescription"]
					return soapFailure("718"), nil
				}
				port, alternate = args["NewExternalPort"], args["NewPortMappingDescription"]
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			case "GetSpecificPortMappingEntry":
				if alternate == "" {
					return soapFailure("714"), nil
				}
				if args["NewExternalPort"] != port {
					t.Fatal(args, port)
				}
				if echoCurrent {
					return describedMapping("120", alternate), nil
				}
				return describedMapping("120", original), nil
			case "GetExternalIPAddress":
				return successfulMapping(req), nil
			default:
				t.Fatal(action)
				return nil, nil
			}
		}}
		leaseResult := client.Create(t.Context(), request())
		lease, err := leaseResult.Lease, leaseResult.Err
		if len(leaseResult.RejectedPorts) != 1 || leaseResult.RejectedPorts[0].ExternalPort != 4000 || (leaseResult.Outstanding != nil) == echoCurrent {
			t.Fatal("lost preferred rejection or confused it with alternate write evidence", leaseResult)
		}
		if alternate == "" || original == alternate || (err == nil) != echoCurrent || lease.External.IsValid() != echoCurrent {
			t.Fatal(echoCurrent, lease, err)
		}
	}
}

func TestUPnPUnconfirmedRenewalWithOmittedOrRewrittenDescription(t *testing.T) {
	disabled := func(description string) *http.Response {
		body := "<NewLeaseDuration>120</NewLeaseDuration><NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>0</NewEnabled>"
		if description != "" {
			body += "<NewPortMappingDescription>" + description + "</NewPortMappingDescription>"
		}
		return soapSuccess("GetSpecificPortMappingEntry", body)
	}
	for _, tc := range []struct {
		name     string
		initial  string
		reply    func(original string) *http.Response
		wantLost bool
	}{
		{"omitted stays omitted", "", func(string) *http.Response { return installedMapping("60") }, false},
		{"rewritten stays rewritten", "NAT", func(string) *http.Response { return describedMapping("60", "NAT") }, false},
		{"omitted replaced by foreign", "", func(string) *http.Response { return describedMapping("120", "another-program") }, true},
		{"rewritten replaced by foreign", "NAT", func(string) *http.Response { return describedMapping("120", "another-program") }, true},
		{"rewritten cleared", "NAT", func(string) *http.Response { return installedMapping("120") }, true},
		{"verified replaced by foreign", "$original", func(string) *http.Response { return describedMapping("120", "another-program") }, true},
		{"verified cleared", "$original", func(string) *http.Response { return installedMapping("120") }, true},
		{"omitted disabled", "", func(string) *http.Response { return disabled("") }, true},
		{"omitted permanent", "", func(string) *http.Response { return installedMapping("0") }, true},
		{"omitted conflicting target", "", func(string) *http.Response { return foreignMapping() }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var original string
			renewing := false
			var actions []string
			client := Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				actions = append(actions, action)
				switch action {
				case "AddPortMapping":
					if !renewing {
						original = args["NewPortMappingDescription"]
						return soapReply(req, ""), nil
					}
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				case "GetSpecificPortMappingEntry":
					if !renewing {
						return describedMapping("120", strings.Replace(tc.initial, "$original", original, 1)), nil
					}
					return tc.reply(original), nil
				}
				return successfulMapping(req), nil
			}}
			leaseResult := client.Create(t.Context(), request())
			lease, err := leaseResult.Lease, leaseResult.Err
			if err != nil {
				t.Fatal(err)
			}
			renewing = true
			actions = nil
			renewedResult := client.Renew(t.Context(), request(), lease)
			err = renewedResult.Err
			if !slices.Equal(actions, []string{"AddPortMapping", "GetSpecificPortMappingEntry"}) {
				t.Fatal("unexpected actions", actions)
			}
			if (renewedResult.Status == r.LeaseLost) != tc.wantLost || (renewedResult.Retry == r.RetryWithBackoff) == tc.wantLost {
				t.Fatalf("status=%v wantLost=%v (err=%v)", renewedResult.Status, tc.wantLost, err)
			}
		})
	}
}

func TestUPnPUnconfirmedRenewalBackoffPreservesUnverifiedLease(t *testing.T) {
	for _, tc := range []struct {
		name        string
		description string
		retainOnly  bool
		recoverAt   int
	}{
		{"omitted persistent active", "", false, 0},
		{"rewritten persistent retain-only", "NAT", true, 0},
		{"rewritten transient recovery", "NAT", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			createdAt := now.Add(r.DefaultHeadStart)
			initialExpiry := createdAt.Add(r.DefaultLeaseTTL)
			var renewTimes []int
			var adds, deletes int
			client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "AddPortMapping":
					adds++
					if adds == 1 {
						return soapReply(req, ""), nil
					}
					renewTimes = append(renewTimes, int(now.Sub(createdAt)/time.Second))
					if tc.recoverAt > 0 && len(renewTimes) >= tc.recoverAt {
						return soapReply(req, ""), nil
					}
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				case "GetSpecificPortMappingEntry":
					return describedMapping("120", tc.description), nil
				case "DeletePortMapping":
					deletes++
				}
				return successfulMapping(req), nil
			}}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
			d := r.Demand{ID: "live", Endpoint: request().Endpoint, Content: true}
			reconcile := func() time.Time {
				t.Helper()
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				for _, f := range a.Facts() {
					if f.Kind == "ipv4-mapping" {
						return f.ExpiresAt
					}
				}
				return time.Time{}
			}
			reconcile()
			now = createdAt
			if got := reconcile(); !got.Equal(initialExpiry) {
				t.Fatal("initial expiry", got)
			}
			d.Direct, d.RetainLease = tc.retainOnly, tc.retainOnly
			if tc.recoverAt > 0 {
				now = createdAt.Add(r.DefaultLeaseTTL / 2)
				if got := reconcile(); !got.Equal(initialExpiry) {
					t.Fatalf("first unconfirmed renewal dropped lease: got %v want %v", got, initialExpiry)
				}
				now = now.Add(2 * time.Second)
				wantExtended := now.Add(r.DefaultLeaseTTL)
				if got := reconcile(); !got.Equal(wantExtended) {
					t.Fatalf("recovery did not extend lease: got %v want %v", got, wantExtended)
				}
				a.Close(t.Context())
				if !slices.Equal(renewTimes, []int{60, 62}) || deletes != 1 {
					t.Fatalf("renewTimes=%v deletes=%d", renewTimes, deletes)
				}
				return
			}
			for second := 1; second <= 130; second++ {
				now = createdAt.Add(time.Duration(second) * time.Second)
				var want time.Time
				if now.Before(initialExpiry) {
					want = initialExpiry
				}
				if got := reconcile(); !got.Equal(want) {
					t.Fatalf("second %d: expires=%v want %v", second, got, want)
				}
			}
			a.Close(t.Context())
			if !slices.Equal(renewTimes, []int{60, 62, 66, 74, 90, 110}) || deletes != 0 {
				t.Fatalf("renewTimes=%v deletes=%d", renewTimes, deletes)
			}
		})
	}
}
