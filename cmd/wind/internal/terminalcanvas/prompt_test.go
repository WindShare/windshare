package terminalcanvas

import (
	"bytes"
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

func TestCanceledPromptKeepsUnusedWriterAvailable(t *testing.T) {
	for _, stage := range []string{"before prompt", "during render"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var output bytes.Buffer
			canvas := New(Config{Writer: &output, Capabilities: CapabilityProviderFunc(func() Capabilities {
				cancel()
				return Capabilities{}
			})})
			if stage == "before prompt" {
				cancel()
			}
			if err := canvas.Prompt(ctx, Plain("prompt")); !errors.Is(err, context.Canceled) {
				t.Fatalf("prompt returned %v", err)
			}
			if output.Len() != 0 || canvas.Err() != nil {
				t.Fatalf("unused writer received %d bytes, err=%v", output.Len(), canvas.Err())
			}
			canvas.Insert([]Line{Plain("diagnostic")})
			if output.Len() == 0 {
				t.Fatal("cancellation disabled a healthy writer")
			}
		})
	}
}

func TestPromptCancellationWhileWaitingForEarlierWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer reader.Close()
		defer writer.Close()
		canvas := New(Config{Writer: writer})
		go func() {
			canvas.Insert([]Line{Plain("earlier")})
			writer.Close()
		}()
		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- canvas.Prompt(ctx, Plain("prompt")) }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting prompt returned %v", err)
		}
		// The earlier write still owns the canvas and must be able to finish.
		if n, err := io.Copy(io.Discard, reader); err != nil || n == 0 {
			t.Fatalf("earlier write returned %d bytes, err=%v", n, err)
		}
		if err := canvas.Err(); err != nil {
			t.Fatalf("waiting prompt disabled the writer: %v", err)
		}
	})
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
