package upnp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	r "github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/core/diagnosticerror"
)

func assertPrivateRequest(t *testing.T, err error, path, query string) {
	t.Helper()
	if err == nil {
		t.Fatal("missing request failure")
	}
	for _, node := range diagnosticerror.Capture(err, "upnp").Nodes() {
		if strings.Contains(node.Message, "http://") || strings.Contains(node.Message, path) || strings.Contains(node.Message, query) {
			t.Fatalf("request address in diagnostic: %s", node.Message)
		}
	}
}

func TestSOAPProbeDiagnosticsPreserveRefusalAndFallback(t *testing.T) {
	primary := service(WANIPv1)
	primary.URL = "http://192.168.1.1/private-path?token=private-query"
	dial := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	failure := &url.Error{Op: "Post", URL: primary.URL, Err: dial}
	var rejected error
	auto := &Auto{Gateway: primary.Gateway, Egress: primary.Egress,
		discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
			publish([]serviceCandidate{{Service: primary, locationURL: locationEndpoint}})
			return nil
		},
		HTTP: func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case primary.URL:
				return nil, fmt.Errorf("request to %s: %w", req.URL, failure)
			case locationEndpoint:
				return successfulMapping(req), nil
			default:
				t.Errorf("unexpected request to %v", req.URL)
				return nil, r.ErrInvalid
			}
		},
		Observe: func(event r.Event) {
			if event.Kind == "upnp-probe-rejected" {
				rejected = event.Error
			}
		},
	}
	if result := auto.Create(t.Context(), request()); result.Status != r.LeaseGranted {
		t.Fatal(result.Err)
	}
	assertPrivateRequest(t, rejected, "private-path", "private-query")
	var transport *url.Error
	op, ok := errors.AsType[*net.OpError](rejected)
	if !errors.As(rejected, &transport) || transport != failure || !ok || op != dial ||
		!errors.Is(rejected, syscall.ECONNREFUSED) || !errors.Is(rejected, errRequestNotSent) ||
		!strings.Contains(rejected.Error(), "GetExternalIPAddress") || !strings.Contains(rejected.Error(), "dial") {
		t.Fatal("lost probe evidence", rejected)
	}
}

func TestSOAPRequestFailurePreservesWriteEvidence(t *testing.T) {
	const action = "AddPortMapping"
	for _, tc := range []struct {
		name      string
		cause     error
		outcome   writeOutcome
		transient bool
		body      bool
	}{
		{"dial", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, writeNotSent, true, false},
		{"read timeout", &net.OpError{Op: "read", Err: context.DeadlineExceeded}, writeUncertain, true, false},
		{"canceled", context.Canceled, writeUncertain, false, false},
		{"lost response", io.EOF, writeUncertain, true, false},
		{"broken body", io.ErrUnexpectedEOF, writeUncertain, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := service(WANIPv1)
			svc.URL += "/private-path?token=private-query"
			failure := &url.Error{Op: "Post", URL: svc.URL, Err: tc.cause}
			client := &Client{Service: svc, HTTP: func(*http.Request) (*http.Response, error) {
				if tc.body {
					failure.Err = fmt.Errorf("private-query: %w", tc.cause)
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(failure))}, nil
				}
				return nil, failure
			}}
			_, err := client.call(t.Context(), request(), action, nil)
			assertPrivateRequest(t, err, "private-path", "private-query")
			if !errors.Is(err, tc.cause) || !errors.Is(err, failure) || !strings.Contains(err.Error(), action) ||
				classifyWrite(err) != tc.outcome || transientProbeError(err) != tc.transient {
				t.Fatal("lost write evidence", err)
			}
		})
	}
}
