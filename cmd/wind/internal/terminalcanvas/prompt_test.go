package terminalcanvas

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
)

func TestPromptFailureDisablesFurtherWrites(t *testing.T) {
	writer := &shortWriter{}
	canvas := New(Config{Writer: writer})
	if err := canvas.Prompt(t.Context(), Plain("prompt")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("prompt returned %v", err)
	}
	canvas.Insert([]Line{Plain("diagnostic")})
	if err := canvas.Prompt(t.Context(), Plain("next")); !errors.Is(err, io.ErrShortWrite) || writer.calls != 1 {
		t.Fatalf("latched error=%v, writes=%d", err, writer.calls)
	}
}

func TestPromptCancellationDoesNotWaitForBlockedOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer reader.Close()
		defer writer.Close()
		canvas := New(Config{Writer: writer})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- canvas.Prompt(ctx, Plain("prompt")) }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("blocked prompt returned %v", err)
		}
		// Neither the error path nor teardown can wait for the abandoned write.
		canvas.Insert([]Line{Plain("diagnostic")})
		canvas.Close()
		if err := canvas.Err(); !errors.Is(err, context.Canceled) {
			t.Fatalf("latched error=%v", err)
		}
	})
}
