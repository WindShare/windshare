package commandinput

import "golang.org/x/sys/windows"

const passwordEnter = '\r'

func (t fileTerminal) enterPasswordMode() (func() error, error) {
	handle := windows.Handle(t.Fd())
	var original uint32
	if err := windows.GetConsoleMode(handle, &original); err != nil {
		return nil, err
	}

	// Let the console deliver Ctrl+C to the CLI while we handle Enter and
	// backspace directly without echo or console line editing.
	mode := original &^ (windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT)
	mode |= windows.ENABLE_PROCESSED_INPUT
	if err := windows.SetConsoleMode(handle, mode); err != nil {
		return nil, err
	}
	return func() error {
		return windows.SetConsoleMode(handle, original)
	}, nil
}
