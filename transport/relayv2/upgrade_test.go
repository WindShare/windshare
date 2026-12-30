package relayv2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

func TestOwnerReserveIsScopedToOneDirectUpgrade(t *testing.T) {
	const localKey = "configured-local-key"
	for _, tc := range []struct {
		name                                    string
		firstStatus                             int
		hint, cooldown, redirect, retryRedirect bool
		want                                    []string
	}{
		{name: "capacity", firstStatus: 503, hint: true, want: []string{"", "Bearer " + localKey}},
		{name: "redirect on retry", firstStatus: 503, hint: true, retryRedirect: true, want: []string{"", "Bearer " + localKey}},
		{name: "proxy outage", firstStatus: 503, want: []string{""}},
		{name: "explicit cooldown", firstStatus: 503, hint: true, cooldown: true, want: []string{""}},
		{name: "rate limit", firstStatus: 429, hint: true, want: []string{""}},
		{name: "redirected hint", firstStatus: 503, redirect: true, hint: true, want: []string{"", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []string
			base := &http.Client{Transport: relayUpgradeRoundTripper(func(r *http.Request) (*http.Response, error) {
				seen = append(seen, r.Header.Get("Authorization"))
				if r.Header.Get("Origin") != "https://share.example" {
					t.Fatal("origin changed")
				}
				resp := &http.Response{Request: r, StatusCode: tc.firstStatus, Header: make(http.Header), Body: http.NoBody}
				switch {
				case tc.redirect && len(seen) == 1, tc.retryRedirect && len(seen) == 2:
					resp.StatusCode = http.StatusTemporaryRedirect
					resp.Header.Set("Location", "/elsewhere")
				case tc.hint:
					resp.Header.Set(admissionHeader, ownerReserve)
				}
				if tc.cooldown {
					resp.Header.Set("Retry-After", "30")
				}
				return resp, nil
			})}
			opts := DialOptions{HTTPClient: base, Header: http.Header{"Origin": {"https://share.example"}}}.WithOwnerReserve(localKey)
			_, err := opts.dial(t.Context(), "wss://relay.example/v2/ws", "https://relay.example")
			if err == nil || !slices.Equal(seen, tc.want) || base.CheckRedirect != nil || opts.Header.Get("Authorization") != "" {
				t.Fatalf("incorrect reserve retry or mutated defaults: requests=%d err=%v", len(seen), err)
			}
		})
	}
}

func TestInterruptedUpgradeKeepsRoutingQueryOutOfFailures(t *testing.T) {
	const query = "?ticket=private-route"
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
		client := &http.Client{Transport: relayUpgradeRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.URL.RawQuery != query[1:] {
				t.Fatal("routing query missing from handshake")
			}
			return nil, cause
		})}
		_, err := (DialOptions{HTTPClient: client}).dial(t.Context(), "wss://relay.example/v2/ws"+query, "https://relay.example"+query)
		if !errors.Is(err, cause) || strings.Contains(err.Error(), "private-route") {
			t.Errorf("interrupted handshake lost its cause or exposed the route: %v", err)
		}
	}
}

func TestDialWrapsHTTPUpgradeRejection(t *testing.T) {
	fixture := newClientFixture(t)
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusUpgradeRequired, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "30")
				http.Error(w, "nope", status)
			}))
			t.Cleanup(server.Close)
			assertDialError(t, fixture, server.URL, true, func(t *testing.T, err error) {
				t.Helper()
				var dialErr *WebSocketDialError
				var wait time.Duration
				if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
					wait = 30 * time.Second
				}
				if !errors.As(err, &dialErr) || dialErr.StatusCode != status || dialErr.RetryAfter != wait || strings.Contains(err.Error(), "101") || strings.Contains(err.Error(), "nope") {
					t.Fatalf("upgrade rejection = %v", err)
				}
			})
		})
	}
}

func TestDialWrapsCloseAfterHandshake(t *testing.T) {
	fixture := newClientFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_ = connection.Close(websocket.StatusNormalClosure, "bye")
	}))
	t.Cleanup(server.Close)
	assertDialError(t, fixture, server.URL, false, func(t *testing.T, err error) {
		t.Helper()
		var socketErr *SocketError
		if !errors.As(err, &socketErr) || !errors.Is(err, ErrClosed) ||
			strings.Contains(err.Error(), "bye") || strings.Contains(err.Error(), "close frame") {
			t.Fatalf("close after handshake = %v", err)
		}
	})
}

func TestReceiverAndStopSuggestBaseForDirect404(t *testing.T) {
	fixture := newClientFixture(t)
	client := &http.Client{Transport: relayUpgradeRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{Request: req, StatusCode: http.StatusNotFound, Header: make(http.Header), Body: http.NoBody}, nil
	})}
	const address = "https://relay.example/team%2Fone/v2/ws/?token=secret-canary"
	const wantBase = "https://relay.example/team%2Fone"
	receiver, err := DialReceiver(t.Context(), ReceiverConfig{
		RelayBaseURL: address, ShareID: fixture.fresh.ShareID, Dial: DialOptions{HTTPClient: client},
	})
	if receiver != nil || !routeHintIs(err, wantBase) || strings.Contains(fmt.Sprint(err), "secret-canary") {
		t.Fatalf("JOIN 404 = (%v, %v)", receiver, err)
	}
	if _, err := Stop(t.Context(), StopConfig{
		RelayBaseURL: address, ShareID: fixture.fresh.ShareID, ShareInstance: fixture.fresh.ShareInstance,
		PKHash: fixture.fresh.PKHash, StopID: v2.StopID{1}, SenderPrivateKey: fixture.privateKey,
		Dial: DialOptions{HTTPClient: client},
	}); !routeHintIs(err, wantBase) || strings.Contains(fmt.Sprint(err), "secret-canary") {
		t.Fatalf("STOP 404 = %v", err)
	}
}

func assertDialError(t *testing.T, fixture clientFixture, base string, registrationNotSent bool, check func(*testing.T, error)) {
	t.Helper()
	_, err := DialSender(t.Context(), SenderConfig{
		RelayBaseURL: base, Init: fixture.fresh, SenderPrivateKey: fixture.privateKey,
		Descriptor: fixture.descriptor,
	})
	if _, unsent := errors.AsType[*RegistrationNotSentError](err); unsent != registrationNotSent {
		t.Fatalf("REGISTER delivery state = %v unsent=%t want %t", err, unsent, registrationNotSent)
	}
	check(t, err)
	_, err = DialReceiver(t.Context(), ReceiverConfig{RelayBaseURL: base, ShareID: fixture.fresh.ShareID})
	check(t, err)
	_, err = Stop(t.Context(), StopConfig{
		RelayBaseURL: base, ShareID: fixture.fresh.ShareID, ShareInstance: fixture.fresh.ShareInstance,
		PKHash: fixture.fresh.PKHash, StopID: v2.StopID{1}, SenderPrivateKey: fixture.privateKey,
	})
	check(t, err)
}

func routeHintIs(err error, want string) bool {
	hint, ok := errors.AsType[*WebSocketRouteError](err)
	return ok && hint.BaseHint.URL() == want
}

func TestRetryAfterSecondsAndHTTPDates(t *testing.T) {
	now := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{
		{" 30 ", 30 * time.Second}, {"0", 0}, {"-1", 0}, {"+1", 0}, {"1.5", 0}, {"", 0},
		{strings.Repeat("9", 90), time.Duration(math.MaxInt64/int64(time.Second)) * time.Second},
		{strings.Repeat("9", 90) + "x", 0},
		{now.Add(45 * time.Second).Format(http.TimeFormat), 45 * time.Second},
		{now.Add(-time.Second).Format(http.TimeFormat), 0},
	} {
		if got := parseRetryAfter(tc.header, now); got != tc.want {
			t.Errorf("%q = %v, want %v", tc.header, got, tc.want)
		}
	}
}
