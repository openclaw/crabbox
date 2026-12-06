package cli

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

var detectOutboundIPv4CIDRFunc = detectOutboundIPv4CIDR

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

func prepareCoordinatorAWSSSHCIDRs(ctx context.Context, cfg *Config) error {
	cfg.AWSSSHCIDRsPinned = len(cfg.AWSSSHCIDRs) > 0
	ensureAWSSSHCIDRs(ctx, cfg)
	if cfg.Provider != "aws" || cfg.TargetOS != targetLinux || strings.TrimSpace(cfg.AWSSGID) != "" ||
		(cfg.Network == NetworkTailscale && cfg.Tailscale.Enabled) {
		return nil
	}
	for _, cidr := range cfg.AWSSSHCIDRs {
		if prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr)); err == nil && prefix.Addr().Is4() {
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return Exit(2, "AWS public SSH IPv4 source discovery or configuration failed; retry from a network with IPv4 access or set CRABBOX_AWS_SSH_CIDRS to your SSH source IPv4 CIDR")
}

func detectOutboundIPv4CIDR(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://checkip.amazonaws.com", nil)
	if err != nil {
		return "", err
	}
	res, err := http.DefaultClient.Do(req)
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
