package account

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"runtime"
	"syscall"
)

type ConnectionIssue string

const (
	ConnectionProxy   ConnectionIssue = "proxy"
	ConnectionDNS     ConnectionIssue = "dns"
	ConnectionTLS     ConnectionIssue = "tls_certificate"
	ConnectionTimeout ConnectionIssue = "timeout"
	ConnectionRefused ConnectionIssue = "refused"
)

// Proxy and DNS operations can themselves time out or be refused. Report the
// most specific failing step without exposing hosts, URLs or proxy credentials.
func describeConnectionIssue(err error) ConnectionIssue {
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "proxyconnect" {
		return ConnectionProxy
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return ConnectionDNS
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return ConnectionTLS
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return ConnectionTLS
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return ConnectionTLS
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return ConnectionTLS
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() || errors.Is(err, context.DeadlineExceeded) {
		return ConnectionTimeout
	}
	const winConnectionRefused syscall.Errno = 10061 // WSAECONNREFUSED
	if errors.Is(err, syscall.ECONNREFUSED) || runtime.GOOS == "windows" && errors.Is(err, winConnectionRefused) {
		return ConnectionRefused
	}
	return ""
}
