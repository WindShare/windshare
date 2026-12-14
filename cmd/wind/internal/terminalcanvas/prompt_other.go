//go:build !unix

package terminalcanvas

import "io"

func writePromptBytes(writer io.Writer, payload []byte) (int, error) {
	return writer.Write(payload)
}
