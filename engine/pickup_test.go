package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/pairing"
)

func TestPickupAdmissionAndShutdown(t *testing.T) {
	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	app := newTestEngine(t, Config{Diagnostics: stream.Sink()})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{}, 1)
	var requests atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.RequestURI() != "/.well-known/windshare" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected discovery request")
		}
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer front.Close()
	code, err := pairing.ParseCode("007-481-935")
	if err != nil {
		t.Fatal(err)
	}
	request := PickupRequest{Frontend: front.URL}
	if err := app.Pickup(ctx, request); !errors.Is(err, pairing.ErrInvalidCode) {
		t.Fatal(err)
	}
	request.Code = code
	if err := app.Pickup(ctx, request); !errors.Is(err, ErrPickupBlocked) {
		t.Fatal("missing recipient", err)
	}
	request.Accept = func(link.Link) bool { t.Error("unexpected adoption"); return false }
	request.CanAccept = func() bool { return false }
	if err := app.Pickup(ctx, request); !errors.Is(err, ErrPickupBlocked) || requests.Load() != 0 {
		t.Fatal("blocked pickup contacted a service", err)
	}
	request.CanAccept = nil
	result := make(chan error, 1)
	go func() { result <- app.Pickup(ctx, request) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	app.mu.Lock()
	users, tasks := app.refreshUsers, len(app.tasks)
	app.mu.Unlock()
	if users != 0 || tasks != 1 {
		t.Fatal("unexpected transfer activity or orphaned pickup", users, tasks)
	}
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal("shutdown did not cancel pickup", err)
	}
	if err := app.Pickup(ctx, request); !errors.Is(err, ErrClosed) || requests.Load() != 1 {
		t.Fatal("shutdown allowed another pickup", err)
	}
	stream.Close()
	operations := map[string]bool{}
	for record := range stream.Records() {
		if record.Scope().Workflow != "pickup" {
			continue
		}
		operations[record.Scope().TaskID] = true
		payload, err := json.Marshal(record.Payload())
		if err != nil || bytes.Contains(payload, []byte(code.Secret().Digits())) || bytes.Contains(payload, []byte(front.URL)) {
			t.Fatal("pickup diagnostics contain private data")
		}
	}
	if operations[""] || len(operations) != 4 {
		t.Fatal("missing pickup operation identities")
	}
}
