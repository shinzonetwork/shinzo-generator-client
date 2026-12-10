package chains

import (
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
)

// StatusUnavailable reports whether an HTTP status says that the server may answer later: 429, 502, 503 or 504.
func StatusUnavailable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// ConnectionUnavailable reports whether err is a timeout, a refused, reset or closed connection, or a temporary DNS
// failure.
func ConnectionUnavailable(err error) bool {
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		return !dnsErr.IsNotFound && (dnsErr.IsTemporary || dnsErr.IsTimeout)
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
