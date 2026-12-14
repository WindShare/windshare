//go:build unix

package terminalcanvas

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestPromptBrokenStderrReturnsEPIPE(t *testing.T) {
	// Only a real standard descriptor in a subprocess exercises Go's SIGPIPE
	// behavior without risking termination of the test runner itself.
	const helper = "WINDSHARE_TEST_PROMPT_BROKEN_STDERR"
	if os.Getenv(helper) == "1" {
		canvas := New(Config{Writer: os.Stderr})
		if err := canvas.Prompt(t.Context(), Plain("prompt")); !errors.Is(err, syscall.EPIPE) {
			t.Fatalf("broken stderr returned %v", err)
		}
		canvas.Insert([]Line{Plain("diagnostic")})
		return
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPromptBrokenStderrReturnsEPIPE$")
	cmd.Env = append(os.Environ(), helper+"=1")
	cmd.Stderr = writer
	if output, err := cmd.Output(); err != nil {
		t.Fatalf("broken stderr process: %v, %s", err, output)
	}
}
