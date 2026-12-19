package terminalcanvas

import (
	"context"
	"io"
)

// Prompt requires a successful write before accepting input. Cancellation
// while waiting for the canvas or rendering leaves the writer untouched.
func (canvas *Canvas) Prompt(ctx context.Context, line Line) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case canvas.mu <- struct{}{}:
		defer canvas.mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if canvas.err != nil {
		return canvas.err
	}
	if canvas.closed {
		return io.ErrClosedPipe
	}
	canvas.insertLocked([]Line{line}, func(payload []byte) bool {
		if ctx.Err() != nil {
			return false
		}
		// Once dispatched, a canceled write may still own the writer. Latch
		// that failure so diagnostics and Close cannot race or wait behind it.
		n, err := writePrompt(ctx, canvas.writer, payload)
		return canvas.recordWriteLocked(len(payload), n, err)
	})
	if canvas.err != nil {
		return canvas.err
	}
	return ctx.Err()
}

func writePrompt(ctx context.Context, writer io.Writer, payload []byte) (int, error) {
	if ctx.Done() == nil {
		return writePromptBytes(writer, payload)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := writePromptBytes(writer, payload)
		done <- result{n, err}
	}()
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case r := <-done:
		return r.n, r.err
	}
}
