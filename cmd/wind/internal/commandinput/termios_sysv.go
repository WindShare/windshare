//go:build aix || linux || solaris || zos

package commandinput

import "golang.org/x/sys/unix"

const (
	getTermios = unix.TCGETS
	setTermios = unix.TCSETS
)
