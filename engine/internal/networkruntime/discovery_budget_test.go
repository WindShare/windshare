package networkruntime

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/relayprofile"
)

// Each request fits its own timeout, but their sum crosses the seed budget.
const weakNetworkDelay = 3250 * time.Millisecond

type slowCommunityClient struct {
	*publicdial.CommunityClient
	gossip, live            []byte
	pulls, checks, upgrades int
}

func (c *slowCommunityClient) DoObserved(req *http.Request) (*http.Response, publicdial.Peer, error) {
	c.checks++
	resp, err := delayedResponse(req, c.live)
	return resp, publicdial.Peer{Route: publicdial.ExplicitProxy}, err
}

func delayedResponse(req *http.Request, body []byte) (*http.Response, error) {
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(weakNetworkDelay):
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
	}
}

func (c *slowCommunityClient) HTTPClient() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/discovery/v1/peers" {
			c.pulls++
			return delayedResponse(req, c.gossip)
		}
		// Keep the Origin upgrade inside the virtual clock. A real socket can
		// leave synctest waiting on wall time instead of the request deadline.
		c.upgrades++
		const websocketGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
		accept := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + websocketGUID))
		header := make(http.Header)
		header.Set("Upgrade", "websocket")
		header.Set("Connection", "Upgrade")
		header.Set("Sec-WebSocket-Accept", base64.StdEncoding.EncodeToString(accept[:]))
		conn, peer := net.Pipe()
		_ = peer.Close()
		return &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: header, Body: conn}, nil
	})}
}

func TestShareKeepsCommunityProofAcrossDiscoveryDeadline(t *testing.T) {
	for _, source := range []string{"foreground", "background"} {
		t.Run(source, func(t *testing.T) {
			cfg := fixtureDirectory(t)
			synctest.Test(t, func(t *testing.T) {
				r := fixtureRuntimeWithDirectory(t, cfg)
				const seed, relay = "https://seed.example", "https://peer.example"
				const identity = "wss://peer.example/v2/ws"
				gossip := makeCommunityPeerEnvelope(t, 92, identity, "peer.example", serviceauthority.GossipDomain, r.now(), time.Hour, false)
				client := &slowCommunityClient{
					CommunityClient: publicdial.Policy{}.CommunityClient(),
					gossip:          []byte("[" + string(gossip) + "]"),
					live:            makeCommunityPeerEnvelope(t, 92, identity, "peer.example", serviceauthority.DescriptorDomain, r.now(), 5*time.Minute, false),
				}
				r.community = community.New("", client, r.now, diagnostics.Sink{})
				ctx := t.Context()
				start := time.Now()
				if source == "background" {
					go r.community.Refresh(ctx, r.scope(r.config.LinkHost), community.Seeds{Active: []string{seed}})
					synctest.Wait()
				} else {
					r.config.BootstrapNodes = []string{seed}
				}
				sel, err := r.Plan(ctx, relayprofile.Plan(nil), "")
				if err != nil {
					t.Fatal(err)
				}
				defer sel.ReleaseAuthorization()
				admissions := relayset.NewNetworkAdmissions(sel.Plan, nil, r.ServerRetryAt)
				set, err := relayset.NewPlannedSender(ctx, sel.Plan, func(_ context.Context, url string) (relayset.SenderEndpoint, error) {
					if url == relay {
						return startupEndpoint{relayset.RegistrationAvailable}, nil
					}
					return startupEndpoint{relayset.RegistrationNeedsUserAuthorization}, nil
				}, sel.SenderStartup(admissions, diagnostics.Sink{}))
				if err != nil {
					t.Fatal(err)
				}
				defer set.Cleanup(ctx)
				set.ObserveStatus(func(status relayset.SenderStatus) {
					if status.Authorization == relayset.AuthorizationRequired {
						t.Errorf("login required after %v with a viable anonymous route", time.Since(start))
					}
				})
				wait, cancel := context.WithTimeout(ctx, 3*weakNetworkDelay)
				defer cancel()
				if err := set.WaitReady(wait); err != nil || set.ReadyRelayURL() != relay || time.Since(start) != 2*weakNetworkDelay {
					t.Fatalf("winner=%q elapsed=%v err=%v", set.ReadyRelayURL(), time.Since(start), err)
				}
				if client.pulls != 1 || client.checks != 1 || client.upgrades != 1 {
					t.Fatalf("pulls=%d checks=%d upgrades=%d", client.pulls, client.checks, client.upgrades)
				}
			})
		})
	}
}
