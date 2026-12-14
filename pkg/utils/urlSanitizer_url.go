package utils

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// endpointPattern matches any http(s) or ws(s) URL embedded in a message, so
// a credential carried in the query string or userinfo of an error's own
// text can be rewritten through the same RedactEndpoint rules.
//
//nolint:gochecknoglobals // precompiled pattern, same pattern as SupportedChainAdapters
var endpointPattern = regexp.MustCompile(`(?i)(?:https?|wss?)://[^\s"'<>]+`)

// RedactURLsInMessage rewrites every endpoint URL embedded in msg down to its
// scheme://host form via RedactEndpoint, for messages that carry URLs as
// plain text rather than as *url.Error values. Third-party clients embed the
// full request URL this way (e.g. a JSON-RPC client's "rpc call X() on <url>"
// decode-failure errors), and RedactHTTPError cannot see those because no
// *url.Error exists in their chain. Punctuation a sentence may append to a
// URL stays outside the replacement so the message structure is preserved.
func RedactURLsInMessage(msg string) string {
	return endpointPattern.ReplaceAllStringFunc(msg, func(raw string) string {
		trimmed := strings.TrimRight(raw, ".,;:)]}")
		return RedactEndpoint(trimmed) + raw[len(trimmed):]
	})
}

// RedactEndpoint reduces an endpoint URL to scheme://host[:port] so secrets
// embedded in the userinfo, path, or query never reach terminal or CI logs.
// u.Host carries the port when present, so custom ports stay visible for
// debugging. url.Parse rejects control characters, so a CR/LF-forged value
// falls into the unparseable branch, and any other unparseable input returns
// a fixed sentinel instead of the raw string.
func RedactEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "(endpoint hidden)"
	}
	return u.Scheme + "://" + u.Host
}

// RedactHTTPError rewrites the *url.Error that net/http's client attaches to
// every failed request and that url.Parse returns for malformed input. Both
// echo the full URL through Error(), so an RPC endpoint with credentials
// embedded in its path or query leaks them through error logs, e.g.
// Post "https://host/v2/KEY": dial tcp: connection refused. The rebuilt
// error keeps the operation, the redacted endpoint, and the wrapped cause,
// so errors.Is/As and timeout classification keep working. Errors without a
// *url.Error in their chain are returned unchanged; it is meant to be fed
// the raw transport error, before any additional wrapping.
func RedactHTTPError(err error) error {
	if uErr, ok := errors.AsType[*url.Error](err); ok {
		return &url.Error{Op: uErr.Op, URL: RedactEndpoint(uErr.URL), Err: uErr.Err}
	}
	return err
}
