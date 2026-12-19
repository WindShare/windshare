//go:build !unix && !windows

package commandinput

import "errors"

const passwordEnter = '\n'

func (fileTerminal) enterPasswordMode() (func() error, error) {
	return nil, errors.ErrUnsupported
}
