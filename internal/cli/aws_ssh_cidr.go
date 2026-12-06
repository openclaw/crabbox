package cli

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

var detectOutboundIPv4CIDRFunc = detectOutboundIPv4CIDR
var retryOutboundIPv4CIDRFunc = retryOutboundIPv4CIDR

func ensureAWSSSHCIDRs(ctx context.Context, cfg *Config) {
	if cfg.Provider != "aws" || len(cfg.AWSSSHCIDRs) > 0 {
		return
	}
	cidr, err := detectOutboundIPv4CIDRFunc(ctx)
	if err != nil || cidr == "" {
		return
	}
	cfg.AWSSSHCIDRs = []string{cidr}
}

func EnsureAWSSSHCIDRs(ctx context.Context, cfg *Config) {
	ensureAWSSSHCIDRs(ctx, cfg)
}

func ensureCoordinatorAWSSSHCIDRs(ctx context.Context, cfg *Config) {
	ensureAWSSSHCIDRs(ctx, cfg)
	if cfg.Provider != "aws" || cfg.TargetOS != targetLinux || len(cfg.AWSSSHCIDRs) != 0 ||
		strings.TrimSpace(cfg.AWSSGID) != "" || (cfg.Network == NetworkTailscale && cfg.Tailscale.Enabled) || ctx.Err() != nil {
		return
	}
	if cidr, err := retryOutboundIPv4CIDRFunc(ctx); err == nil && cidr != "" {
		cfg.AWSSSHCIDRs = []string{cidr}
	}
}

func detectOutboundIPv4CIDR(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return lookupOutboundIPv4CIDR(ctx, http.DefaultClient)
}

func retryOutboundIPv4CIDR(ctx context.Context) (string, error) {
	const timeout = 2 * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// With a proxy, the dial preference applies to the proxy, not its upstream connection.
	transport := &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DialContext:       coordinatorIPv4FirstDialer(&net.Dialer{Timeout: timeout}),
		ForceAttemptHTTP2: true,
	}
	defer transport.CloseIdleConnections()
	return lookupOutboundIPv4CIDR(ctx, &http.Client{Transport: transport})
}

func lookupOutboundIPv4CIDR(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://checkip.amazonaws.com", nil)
	if err != nil {
		return "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 128))
	if err != nil {
		return "", err
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(string(body)))
	if err != nil {
		return "", err
	}
	if !addr.Is4() {
		return "", nil
	}
	return netip.PrefixFrom(addr, 32).String(), nil
}
