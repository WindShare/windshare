package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func verifyBudgetRecovery(binary, database string, settings json.RawMessage) {
	process := startNode(binary, database, "127.0.0.1:0", settings)
	defer func() { process.kill() }()
	expectAnonymousBackoff(process.endpoint)
	f := newFixture()
	sender := registerRuntime(process.endpoint, f, false)
	address := process.address
	process.kill()
	_ = sender.Close()

	// Both RESUME and JOIN omit the owner bearer. Their allowance derives from
	// the persisted sender attribution, including the first write after restart.
	process = startWithLimits(binary, database, address, settings, map[string]int{
		"senders": 1, "senders_per_source": 1,
		"receivers": 1, "receivers_per_source": 1,
	})
	original := registerRuntime(process.endpoint, f, true)
	defer original.Close()
	// A duplicate fresh handshake on an already-published share stays in control
	// and receives AlreadyRegistered rather than a misleading capacity retry hint.
	duplicate, _ := dial(process.endpoint, f.init.Registration.ShareID)
	send(duplicate, f.init)
	dupErr, err := v2.ParseError(read(duplicate))
	check(err)
	require(dupErr.Code == v2.ErrorAlreadyRegistered, fmt.Sprintf("expected AlreadyRegistered, got %+v", dupErr))
	_ = duplicate.CloseNow()
	// A full sender pool must reject a new vacant share's fresh handshake
	// explicitly while still allowing the published share to replace its live
	// socket via handover and accept JOIN.
	other := newFixture()
	competing, _ := dial(process.endpoint, other.init.Registration.ShareID)
	send(competing, other.init)
	rejected, err := v2.ParseError(read(competing))
	check(err)
	require(rejected.Code == v2.ErrorAdmission && rejected.RetryAfter > 0, "missing capacity retry hint")
	_ = competing.CloseNow()
	sender = registerRuntime(process.endpoint, f, true)
	defer sender.Close()
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	pair := joinRuntime(ctx, process.endpoint, f, sender)
	rejectJoin(process.endpoint, f, v2.ErrorAdmission)
	pair.close()
	stopRuntime(process.endpoint, f)
	expectAnonymousBackoff(process.endpoint)
	process.kill()

	offline := map[string]any{"services": map[string]bool{"relay": false, "stun": true}, "relay_budget": nil}
	process = startNode(binary, database+".offline", address, offline)
	expectAnonymousBackoff(process.endpoint)
}

func expectAnonymousBackoff(endpoint string) {
	f := newFixture()
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	sender, err := relayv2.DialSender(ctx, relayv2.SenderConfig{
		RelayBaseURL: strings.TrimSuffix(endpoint, v2.WebSocketPath), Init: f.init.Registration,
		SenderPrivateKey: f.key, Descriptor: f.descriptor, ResumeToken: f.token,
		Dial: relayv2.DialOptions{ReceiveCapacity: f.init.ReceiveCapacity},
	})
	if sender != nil {
		_ = sender.Close()
	}
	_, unsent := errors.AsType[*relayv2.RegistrationNotSentError](err)
	upgrade, ok := errors.AsType[*relayv2.WebSocketDialError](err)
	require(unsent && ok && upgrade.StatusCode == http.StatusServiceUnavailable && upgrade.RetryAfter == 30*time.Second,
		fmt.Sprintf("expected unsent registration and HTTP 503 with 30s Retry-After, got %v", err))
}
