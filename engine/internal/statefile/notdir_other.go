//go:build !unix

package statefile

func isNotDirError(error) bool { return false }
