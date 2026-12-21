package shared

import (
	"net/http"
	"net/url"

	core "github.com/openclaw/crabbox/internal/cli"
)

// SecureHTTPClient returns a copy of source whose CheckRedirect refuses
// redirects leaving the trusted origin, preserves source's CheckRedirect, and
// applies net/http's default 10-redirect cap when source has no redirect hook.
// newError receives only the rejected origin. Render Do errors with core.HTTPRequestError.
func SecureHTTPClient(source *http.Client, trusted *url.URL, newError func(dest *url.URL) error) *http.Client {
	return core.OriginCheckedHTTPClient(source, trusted, newError)
}
