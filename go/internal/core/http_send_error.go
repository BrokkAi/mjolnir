package core

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
)

// HTTPSendClient marks the errors of the requests it sends as HTTPSendError.
// An SDK reports a failed credential request with the same error type as a
// failed service request; give it this client for the service alone and the
// mark tells the two apart.
type HTTPSendClient struct{ *http.Client }

func (c HTTPSendClient) Do(r *http.Request) (*http.Response, error) {
	resp, err := c.Client.Do(r)
	if err != nil {
		err = &HTTPSendError{err}
	}
	return resp, err
}

// HTTPSendError carries the raw cause to the SDK, which decides from it whether
// to retry. The cause can hold the URL, so show HTTPSendReason instead.
type HTTPSendError struct{ err error }

func (e *HTTPSendError) Error() string { return e.err.Error() }
func (e *HTTPSendError) Unwrap() error { return e.err }

// HTTPSendReason says why an HTTP request got no answer, in text that is safe
// to show where the request itself is private. It builds the text from constants, operating system error
// numbers and IP addresses. It must not print any other part of err: net/http
// puts URLs, proxy passwords and response headers in its errors.
func HTTPSendReason(err error) string {
	var dns *net.DNSError
	var errno syscall.Errno
	var authority x509.UnknownAuthorityError
	var host x509.HostnameError
	var invalid x509.CertificateInvalidError
	var certificate *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var timeout interface{ Timeout() bool }
	reason := "HTTP client error (details withheld)"
	switch {
	case errors.As(err, &dns) && dns.IsNotFound:
		reason = "DNS lookup failed: no such host"
	case errors.As(err, &dns) && dns.IsTimeout:
		reason = "DNS lookup timed out"
	case errors.As(err, &dns):
		reason = "DNS lookup failed"
	case errors.As(err, &errno):
		reason = errno.Error()
	case errors.As(err, &authority):
		reason = "TLS certificate signed by an unknown authority"
	case errors.As(err, &host):
		reason = "TLS certificate is not valid for the host name"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		reason = "TLS certificate has expired or is not yet valid"
	case errors.As(err, &certificate):
		reason = "TLS certificate verification failed"
	case errors.Is(err, http.ErrSchemeMismatch), errors.As(err, &record):
		reason = "the server did not answer with TLS"
	case errors.As(err, &timeout) && timeout.Timeout():
		reason = "timed out"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		reason = "the server closed the connection"
	}
	proxy := ""
	var op *net.OpError
	for cause := err; errors.As(cause, &op); cause = op.Err {
		if addr, ok := op.Addr.(*net.TCPAddr); ok {
			reason = addr.String() + ": " + reason
		}
		switch op.Op {
		case "proxyconnect":
			proxy = "proxy "
		case "remote error":
			reason = "the server sent a TLS alert"
		}
	}
	return proxy + reason
}
