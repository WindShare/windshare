package terminalcanvas

import (
	"context"
	"io"
)

// Prompt requires delivery before accepting input. If cancellation abandons
// a blocked write, the canvas must never reuse that writer, even to report
// the cancellation or close a progress row.
func (canvas *Canvas) Prompt(ctx context.Context, line Line) error {
	canvas.mu.Lock()
	defer canvas.mu.Unlock()
	if canvas.err != nil {
		return canvas.err
	}
	if canvas.closed {
		return io.ErrClosedPipe
	}
	canvas.insertLocked([]Line{line}, func(payload []byte) (int, error) {
		return writePrompt(ctx, canvas.writer, payload)
	})
	return canvas.err
}

func writePrompt(ctx context.Context, writer io.Writer, payload []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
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
