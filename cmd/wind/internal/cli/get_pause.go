package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/windshare/windshare/cmd/wind/internal/commandinput"
	"github.com/windshare/windshare/cmd/wind/internal/humanoutput"
	"github.com/windshare/windshare/engine"
)

// A one-time pickup can't be replayed by restarting the command. In a
// pipeline allow one extra default JOIN window, but honor an explicit limit.
// Ordinary links only prompt once a real output operation exists.
func receivePauseHandler(pause *receivePauseCoordinator, fromPickup bool, wait time.Duration) receivePausePrompt {
	prompt := pause.handler()
	if prompt != nil {
		return func(ctx context.Context, p engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
			if p.Operation.IsZero() && !fromPickup {
				return engine.ReceiveRecoveryExit, nil
			}
			return prompt(ctx, p)
		}
	}
	if !fromPickup || wait != 0 {
		return nil
	}
	retried := false
	return func(_ context.Context, p engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
		if retried || !p.Operation.IsZero() || !p.Allows(engine.ReceiveRecoveryRetry) {
			return engine.ReceiveRecoveryExit, nil
		}
		retried = true
		return engine.ReceiveRecoveryRetry, nil
	}
}

func receiveRecoveryChoices(pause engine.ReceivePause) (string, string) {
	var choices, keys []string
	for _, option := range []struct {
		action     engine.ReceiveRecoveryAction
		label, key string
	}{
		{engine.ReceiveRecoveryRetry, "retry", "r"},
		{engine.ReceiveRecoveryDiscard, "discard unfinished output", "d"},
		{engine.ReceiveRecoveryExit, "exit", "e"},
	} {
		if pause.Allows(option.action) {
			choices, keys = append(choices, option.label), append(keys, option.key)
		}
	}
	return strings.Join(choices, ", "), strings.Join(keys, "/")
}

func parseReceiveRecoveryAction(pause engine.ReceivePause, input string) (engine.ReceiveRecoveryAction, bool) {
	var action engine.ReceiveRecoveryAction
	switch strings.ToLower(strings.TrimSpace(input)) {
	case "r", "retry":
		action = engine.ReceiveRecoveryRetry
	case "d", "discard":
		action = engine.ReceiveRecoveryDiscard
	case "e", "exit", "":
		action = engine.ReceiveRecoveryExit
	default:
		return 0, false
	}
	return action, pause.Allows(action)
}

type receivePausePrompt func(context.Context, engine.ReceivePause) (engine.ReceiveRecoveryAction, error)

type receivePauseDecision struct {
	action engine.ReceiveRecoveryAction
	err    error
}

type receivePauseRequest struct {
	ctx   context.Context
	pause engine.ReceivePause
	reply chan receivePauseDecision
}

// receivePauseCoordinator keeps terminal ownership on the observation loop
// goroutine. The engine invokes OnPause from its task worker while observations
// may still sit buffered in the stream; marshaling prompts onto the consumer
// loop guarantees pending progress drains and FinishProgress runs before stdin
// interaction begins.
type receivePauseCoordinator struct {
	requests  chan receivePauseRequest
	done      chan struct{}
	closeOnce sync.Once
	prompt    receivePausePrompt
}

func newReceivePauseCoordinator(prompt receivePausePrompt) *receivePauseCoordinator {
	if prompt == nil {
		return nil
	}
	return &receivePauseCoordinator{
		requests: make(chan receivePauseRequest),
		done:     make(chan struct{}),
		prompt:   prompt,
	}
}

func (c *receivePauseCoordinator) handler() receivePausePrompt {
	if c == nil {
		return nil
	}
	return c.requestPause
}

func (c *receivePauseCoordinator) close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() { close(c.done) })
}

func (c *receivePauseCoordinator) requestPause(ctx context.Context, pause engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
	if err := ctx.Err(); err != nil {
		return engine.ReceiveRecoveryExit, err
	}
	req := receivePauseRequest{
		ctx:   ctx,
		pause: pause,
		reply: make(chan receivePauseDecision, 1),
	}
	select {
	case c.requests <- req:
	case <-ctx.Done():
		return engine.ReceiveRecoveryExit, ctx.Err()
	case <-c.done:
		return engine.ReceiveRecoveryExit, nil
	}
	select {
	case decision := <-req.reply:
		return decision.action, decision.err
	case <-ctx.Done():
		return engine.ReceiveRecoveryExit, ctx.Err()
	case <-c.done:
		return engine.ReceiveRecoveryExit, nil
	}
}

func observeReceive(observations <-chan engine.Observation, runtime *commandRuntime, pause *receivePauseCoordinator) {
	var requests <-chan receivePauseRequest
	if pause != nil {
		defer pause.close()
		requests = pause.requests
	}
	for observations != nil {
		select {
		case value, ok := <-observations:
			if !ok {
				observations = nil
				continue
			}
			runtime.ObserveEngine(value)
		case req := <-requests:
			observations = drainPendingObservations(observations, runtime)
			runtime.FinishProgress()
			if err := req.ctx.Err(); err != nil {
				req.reply <- receivePauseDecision{action: engine.ReceiveRecoveryExit, err: err}
				continue
			}
			action, err := pause.prompt(req.ctx, req.pause)
			req.reply <- receivePauseDecision{action: action, err: err}
		}
	}
}

func drainPendingObservations(observations <-chan engine.Observation, runtime *commandRuntime) <-chan engine.Observation {
	for observations != nil {
		select {
		case value, ok := <-observations:
			if !ok {
				return nil
			}
			runtime.ObserveEngine(value)
		default:
			return observations
		}
	}
	return nil
}

func (a *App) interactiveReceivePause() *receivePauseCoordinator {
	input, inputOK := a.Stdin.(interface{ Fd() uintptr })
	output, outputOK := a.Stderr.(interface{ Fd() uintptr })
	if !inputOK || !outputOK || !term.IsTerminal(int(input.Fd())) || !term.IsTerminal(int(output.Fd())) {
		return nil
	}
	reader := bufio.NewReader(a.Stdin)
	return newReceivePauseCoordinator(func(ctx context.Context, pause engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
		return a.promptReceiveRecovery(ctx, reader, pause)
	})
}

func (a *App) promptReceiveRecovery(ctx context.Context, reader *bufio.Reader, pause engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
	if err := ctx.Err(); err != nil {
		return engine.ReceiveRecoveryExit, err
	}
	if pause.Operation.IsZero() && pause.Recovery.Retention == engine.ReceiveRetentionNone && pause.Allows(engine.ReceiveRecoveryRetry) {
		a.writeCompleteLine("Could not connect to the share. Retry here without another pickup code.")
	} else {
		a.describePausedDownload(pause)
	}
	if message := humanoutput.RelayCooldownMessage(pause.RelayRetryAfter); message != "" {
		a.writeCompleteLine("%s", message)
	}
	for {
		if err := ctx.Err(); err != nil {
			return engine.ReceiveRecoveryExit, err
		}
		choices, keys := receiveRecoveryChoices(pause)
		a.writeCompleteLine("Choose %s [%s]:", choices, keys)
		line, err := commandinput.ReadLine(ctx, reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return engine.ReceiveRecoveryExit, nil
			}
			return engine.ReceiveRecoveryExit, err
		}
		if action, allowed := parseReceiveRecoveryAction(pause, line); allowed {
			return action, nil
		}
	}
}

func (a *App) describePausedDownload(pause engine.ReceivePause) {
	retained, ok := humanoutput.FormatRetainedProgress(pause.Transfer.Progress)
	if !ok && pause.Allows(engine.ReceiveRecoveryDiscard) {
		// A pre-transfer failure can still leave the previous operation at risk.
		retained = humanoutput.UncheckedProgress
	}
	if retained != "" {
		a.writeCompleteLine("Download paused: %s. %s", receivePauseReason(pause), retained)
	} else {
		a.writeCompleteLine("Download paused: %s.", receivePauseReason(pause))
	}
	a.reportBlockedReceiveItems(pause.ItemFailures)
	if pause.Allows(engine.ReceiveRecoveryRetry) && pause.Recovery.HasSourceDrift() {
		a.writeCompleteLine("%s Retry can finish the rest.", partialSourceChangeNote)
	}
}

func receivePauseReason(pause engine.ReceivePause) string {
	switch pause.Recovery.Reason {
	case engine.ReceiveRecoveryCollision:
		return "a destination collision. Check the existing file before retrying"
	case engine.ReceiveRecoveryOwnershipUnknown:
		return "blocked output ownership; unknown objects will remain untouched"
	case engine.ReceiveRecoveryCheckpointRevisionConflict:
		return "a checkpoint revision conflict; prior verified progress remains isolated"
	}
	if pause.Failure.Valid() {
		return strings.TrimSuffix(humanoutput.FailureReason(pause.Failure), ".")
	}
	return "the transfer could not finish"
}
