package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const maxClaimBytes = 8 << 10

// RFC 6750 section 2.1 (b64token); the response is the token, not an auth header.
var egressBearer = regexp.MustCompile(`^[a-zA-Z0-9._~+/-]+=*$`)

func parseEgressClaim(spec string) (string, *url.URL, error) {
	name, locator, _ := strings.Cut(spec, "=")
	u, err := url.ParseRequestURI(locator)
	if !ValidShellEnvName(name) || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.Contains(locator, "#") {
		return "", nil, Exit(2, "--claim-env requires NAME=https://host/path without user information or a fragment")
	}
	if IsRunExecutionMetadataEnvName(name) {
		return "", nil, Exit(2, "--claim-env cannot replace reserved run metadata")
	}
	if port := u.Port(); port != "" || strings.HasSuffix(u.Host, ":") {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", nil, Exit(2, "invalid --claim-env HTTPS port")
		}
	}
	return name, u, nil
}

func egressClaimProxy(listen string) (*url.URL, error) {
	// Do not consult ambient proxy variables, DNS or NO_PROXY for this hop.
	if host, port, ok := strings.Cut(listen, ":"); ok && strings.EqualFold(host, "localhost") {
		listen = "127.0.0.1:" + port
	}
	addr, err := netip.ParseAddrPort(listen)
	if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" || addr.Port() == 0 {
		return nil, Exit(2, "credential claim requires a loopback --listen address and nonzero TCP port")
	}
	return &url.URL{Scheme: "http", Host: addr.String()}, nil
}

// Prepare the argv before provisioning: in script mode these are the setup
// script's positional arguments; otherwise run must pass them literally.
func (a *App) prepareClaimCommand(spec, listen string, command []string) ([]string, error) {
	name, _, err := parseEgressClaim(spec)
	if err != nil {
		return nil, err
	}
	if len(command) == 0 || command[0] == "" {
		return nil, Exit(2, "--claim-env requires a command after --")
	}
	a.runLiteralArgv = true
	a.runEnvDenylist = append(a.runEnvDenylist, name)
	return append([]string{egressRemoteBinary, "egress", "claim-exec", "--listen", listen, "--claim-env", spec, "--"}, command...), nil
}

// RunEgressClaimExec is the provisioned Linux helper's private workload handoff.
func RunEgressClaimExec(ctx context.Context, args []string) error {
	if runtime.GOOS != "linux" || len(args) < 6 || args[0] != "--listen" || args[2] != "--claim-env" || args[4] != "--" || args[5] == "" {
		return Exit(2, "invalid Linux egress claim-exec invocation")
	}
	proxy, err := egressClaimProxy(args[1])
	if err != nil {
		return err
	}
	name, locator, err := parseEgressClaim(args[3])
	if err != nil {
		return err
	}
	command := args[5:]
	path, err := exec.LookPath(command[0])
	if err != nil {
		return errors.New("egress claim workload executable not found")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if file, set := os.LookupEnv("SSL_CERT_FILE"); set {
		pem, err := os.ReadFile(file)
		tlsConfig.RootCAs = x509.NewCertPool()
		if err != nil || !tlsConfig.RootCAs.AppendCertsFromPEM(pem) {
			return errors.New("egress claim could not load CA certificates from SSL_CERT_FILE")
		}
	}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxy), TLSClientConfig: tlsConfig,
			DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10,
		},
		Timeout:       egressDialTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, locator.String(), nil)
	if err != nil {
		return errors.New("invalid HTTPS credential claim request")
	}
	res, err := client.Do(req)
	if err != nil {
		// Transport errors can contain untrusted response text or URLs.
		return errors.New("HTTPS credential claim failed; check the job bridge and TLS trust")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Exit(1, "HTTPS credential claim returned HTTP %d", res.StatusCode)
	}
	// HTTP/1 EOF alone cannot distinguish a complete bearer from a valid prefix.
	if res.ProtoMajor == 1 && res.ContentLength < 0 && !slices.Contains(res.TransferEncoding, "chunked") {
		return errors.New("HTTPS credential claim response requires a length or chunked framing")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxClaimBytes+1))
	if err != nil || len(body) > maxClaimBytes || !egressBearer.Match(body) {
		return errors.New("invalid HTTPS credential claim response")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, name+"=") })
	return syscall.Exec(path, command, append(env, name+"="+string(body)))
}
