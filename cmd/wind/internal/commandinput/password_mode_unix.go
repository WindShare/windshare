//go:build unix

package commandinput

import "golang.org/x/sys/unix"

const passwordEnter = '\n'

func (t fileTerminal) enterPasswordMode() (func() error, error) {
	fd := int(t.Fd())
	original, err := unix.IoctlGetTermios(fd, getTermios)
	if err != nil {
		return nil, err
	}

	// Keep line editing and Ctrl+C in the terminal driver even if the parent
	// used a noncanonical mode. Raw mode would turn the interrupt into input.
	mode := *original
	mode.Lflag &^= unix.ECHO
	mode.Lflag |= unix.ICANON | unix.ISIG
	mode.Iflag |= unix.ICRNL
	if err := unix.IoctlSetTermios(fd, setTermios, &mode); err != nil {
		return nil, err
	}
	return func() error {
		return unix.IoctlSetTermios(fd, setTermios, original)
	}, nil
}
