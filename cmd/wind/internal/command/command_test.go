package command

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

type failingWriter struct {
	err error
}

func (writer failingWriter) Write([]byte) (int, error) {
	return 0, writer.err
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

func TestWriteLinesToleratesNilOutput(t *testing.T) {
	WriteLines(nil, "ignored")
	WriteLinef(nil, "ignored %d", 1)
}

func TestWriteJSONEnforcesPrimaryOutputContract(t *testing.T) {
	t.Run("writes single JSON line", func(t *testing.T) {
		var dst bytes.Buffer
		if err := WriteJSON(&dst, struct {
			Choice string `json:"choice"`
		}{Choice: "skip"}); err != nil {
			t.Fatalf("WriteJSON failed: %v", err)
		}
		if got, want := dst.String(), "{\"choice\":\"skip\"}\n"; got != want {
			t.Fatalf("WriteJSON output = %q, want %q", got, want)
		}
	})

	t.Run("nil writer fails closed", func(t *testing.T) {
		err := WriteJSON(nil, struct{}{})
		if !errors.Is(err, ErrOutputUnavailable) {
			t.Fatalf("WriteJSON(nil) err = %v, want %v", err, ErrOutputUnavailable)
		}
	})

	t.Run("write error is wrapped", func(t *testing.T) {
		boom := errors.New("broken pipe")
		err := WriteJSON(failingWriter{err: boom}, struct{}{})
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "write output:") {
			t.Fatalf("WriteJSON write err = %v", err)
		}
	})

	t.Run("short write fails closed", func(t *testing.T) {
		err := WriteJSON(shortWriter{}, struct{}{})
		if !errors.Is(err, io.ErrShortWrite) || !strings.Contains(err.Error(), "write output:") {
			t.Fatalf("WriteJSON short write err = %v", err)
		}
	})

	t.Run("encode error is reported without writing", func(t *testing.T) {
		var dst bytes.Buffer
		err := WriteJSON(&dst, func() {})
		if err == nil || !strings.Contains(err.Error(), "encode output:") || dst.Len() != 0 {
			t.Fatalf("WriteJSON encode err = %v, dst = %q", err, dst.String())
		}
	})
}

func TestWriteOutputLineEnforcesPrimaryOutputContract(t *testing.T) {
	t.Run("writes newline-terminated line", func(t *testing.T) {
		var dst bytes.Buffer
		if err := WriteOutputLine(&dst, "wind v0.1.8"); err != nil {
			t.Fatalf("WriteOutputLine failed: %v", err)
		}
		if got, want := dst.String(), "wind v0.1.8\n"; got != want {
			t.Fatalf("WriteOutputLine output = %q, want %q", got, want)
		}
	})

	t.Run("nil writer fails closed", func(t *testing.T) {
		err := WriteOutputLine(nil, "wind v0.1.8")
		if !errors.Is(err, ErrOutputUnavailable) {
			t.Fatalf("WriteOutputLine(nil) err = %v, want %v", err, ErrOutputUnavailable)
		}
	})

	t.Run("write error and short write fail closed", func(t *testing.T) {
		boom := errors.New("broken pipe")
		if err := WriteOutputLine(failingWriter{err: boom}, "wind"); !errors.Is(err, boom) || !strings.Contains(err.Error(), "write output:") {
			t.Fatalf("WriteOutputLine write err = %v", err)
		}
		if err := WriteOutputLine(shortWriter{}, "wind"); !errors.Is(err, io.ErrShortWrite) || !strings.Contains(err.Error(), "write output:") {
			t.Fatalf("WriteOutputLine short write err = %v", err)
		}
	})
}
