package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
)

type httpDiagnosticError struct {
	message string
	cause   error
}

func (e *httpDiagnosticError) Error() string             { return e.message }
func (e *httpDiagnosticError) DiagnosticMessage() string { return e.message }
func (e *httpDiagnosticError) Unwrap() error             { return e.cause }

// The CLI selects ExitError.Message separately from the outer Error string.
func (e *httpDiagnosticError) As(target any) bool {
	exit, ok := target.(*ExitError)
	if !ok || !errors.As(e.cause, exit) {
		return false
	}
	exit.Message = e.message
	return true
}

var errHTTPRedirectLimit = errors.New("stopped after 10 redirects")

// OriginCheckedHTTPClient preserves the supplied transport and redirect policy.
// A provider refusal receives only the destination origin.
func OriginCheckedHTTPClient(source *http.Client, trusted *url.URL, refusal func(*url.URL) error) *http.Client {
	if source == nil {
		source = http.DefaultClient
	}
	client := *source
	originalCheckRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !SameHTTPOrigin(trusted, req.URL) {
			var origin *url.URL
			if req.URL != nil {
				origin = &url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host}
			}
			return &httpDiagnosticError{"refused cross-origin redirect", refusal(origin)}
		}
		if originalCheckRedirect != nil {
			err := originalCheckRedirect(req, via)
			if err == nil || err == http.ErrUseLastResponse {
				return err
			}
			return &httpDiagnosticError{"redirect refused by client policy", err}
		}
		if len(via) >= 10 {
			return errHTTPRedirectLimit
		}
		return nil
	}
	return &client
}

// HTTPRequestError takes a static operation label. net/http may quote
// both the request URL and an invalid Location in separate parts of one error.
func HTTPRequestError(operation string, err error) error {
	var failure *url.Error
	if !errors.As(err, &failure) {
		return err
	}
	method := strings.ToUpper(failure.Op)
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "CONNECT", "TRACE":
		operation += " " + method
	}
	reason := "HTTP request failed"
	var policy *httpDiagnosticError
	var verification *tls.CertificateVerificationError
	var dns *net.DNSError
	switch {
	case errors.As(failure.Err, &policy):
		reason = policy.message
	case errors.Is(err, errHTTPRedirectLimit):
		reason = errHTTPRedirectLimit.Error()
	case errors.Is(err, context.Canceled):
		reason = "context canceled"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "context deadline exceeded"
	case errors.As(err, &verification):
		reason = "TLS certificate verification failed"
	case failure.Timeout():
		reason = "request timed out"
	case errors.As(err, &dns):
		reason = "DNS lookup failed"
	case errors.Is(err, syscall.ECONNREFUSED):
		reason = "connection refused"
	case errors.Is(err, syscall.ECONNRESET):
		reason = "connection reset"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		reason = "connection closed"
	case failure.Op == "parse":
		reason = "invalid request URL"
	case failure.Err != nil && strings.HasPrefix(failure.Err.Error(), "failed to parse Location header "):
		reason = "invalid redirect Location"
	}
	return &httpDiagnosticError{operation + ": " + reason, err}
}
