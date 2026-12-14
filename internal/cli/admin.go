package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"regexp"
	"strings"
)

func (a App) adminLeases(ctx context.Context, args []string) error {
	fs := newFlagSet("admin leases", a.Stderr)
	id := fs.String("id", "", "read one canonical lease ID")
	state := fs.String("state", "", "filter by state")
	owner := fs.String("owner", "", "filter by owner")
	org := fs.String("org", "", "filter by org")
	limit := fs.Int("limit", 100, "maximum leases")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	var exact, filtered bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "id":
			exact = true
		case "state", "owner", "org", "limit":
			filtered = true
		}
	})
	if fs.NArg() != 0 {
		return Exit(2, "admin leases does not accept positional arguments")
	}
	if exact && (!canonicalLeaseIDPattern.MatchString(*id) || filtered) {
		return Exit(2, "usage: crabbox admin leases --id <canonical-lease-id> [--json]")
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	var leases []CoordinatorLease
	if exact {
		var lease CoordinatorLease
		lease, err = coord.AdminLease(ctx, *id)
		leases = []CoordinatorLease{lease}
	} else {
		leases, err = coord.AdminLeases(ctx, *state, *owner, *org, *limit)
	}
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(leases))
	}
	for _, lease := range leases {
		fmt.Fprintf(a.Stdout, "%-16s %-16s %-8s %-10s %-14s %-24s owner=%s org=%s idle=%s expires=%s%s%s\n",
			lease.ID, blank(lease.Slug, "-"), lease.Provider, lease.State, lease.ServerType, lease.Host, lease.Owner, lease.Org, formatSecondsDuration(lease.IdleTimeoutSeconds), blank(lease.ExpiresAt, "-"), lifetimePolicySummary(lease.LifetimePolicy), leaseCleanupSummary(lease))
	}
	return nil
}

func (a App) adminLeaseAudit(ctx context.Context, args []string) error {
	fs := newFlagSet("admin lease-audit", a.Stderr)
	state := fs.String("state", "expired", "filter by state")
	provider := fs.String("provider", "aws", "filter by provider")
	owner := fs.String("owner", "", "filter by owner")
	org := fs.String("org", "", "filter by org")
	limit := fs.Int("limit", 100, "maximum leases")
	failOnLive := fs.Bool("fail-on-live", false, "exit non-zero when expired leases still have live cloud instances or audit errors")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	audits, err := coord.AdminLeaseAudit(ctx, *state, *provider, *owner, *org, *limit)
	if err != nil {
		return err
	}
	if *jsonOut {
		if err := json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(audits)); err != nil {
			return err
		}
	} else {
		for _, audit := range audits {
			fmt.Fprintf(a.Stdout, "%-16s %-16s %-8s %-8s %-14s cloud=%-7s cloud_state=%s host=%s expires=%s cleanup=%s\n",
				audit.LeaseID, blank(audit.Slug, "-"), audit.Provider, audit.State, audit.ServerType, audit.CloudStatus, blank(audit.CloudState, "-"), blank(audit.CloudHost, "-"), blank(audit.ExpiresAt, "-"), leaseAuditCleanupSummary(audit))
		}
	}
	if *failOnLive {
		for _, audit := range audits {
			if audit.CloudStatus == "found" || audit.CloudStatus == "error" {
				return Exit(1, "lease audit found unreconciled cloud instances or audit errors")
			}
		}
	}
	return nil
}

func cleanupBlockedSummary(at, message string, deferred *CoordinatorDeferredCleanupBlocked) string {
	if at == "" && deferred != nil && deferred.RetryingAt == "" {
		at, message = deferred.BlockedAt, deferred.Error
	}
	if at == "" {
		return ""
	}
	return fmt.Sprintf("blocked since=%s error=%s", at, message)
}

func leaseCleanupSummary(lease CoordinatorLease) string {
	if lease.CleanupStartedAt != "" || lease.CleanupStatus == "pending" {
		return ""
	}
	if summary := cleanupBlockedSummary(lease.CleanupBlockedAt, lease.CleanupError, lease.DeferredCleanupBlocked); summary != "" {
		return " cleanup=" + summary
	}
	if lease.CleanupStatus == "blocked" {
		return " cleanup=blocked error=" + lease.CleanupError
	}
	if lease.CleanupStatus == "failed" || lease.CleanupError != "" {
		return " cleanup=failed error=" + lease.CleanupError
	}
	return ""
}

func leaseAuditCleanupSummary(audit CoordinatorLeaseCloudAudit) string {
	if summary := cleanupBlockedSummary(audit.CleanupBlockedAt, audit.CleanupError, audit.DeferredCleanupBlocked); summary != "" {
		return summary
	}
	if audit.CleanupAttempts == 0 && audit.CleanupError == "" {
		return "-"
	}
	if audit.CleanupError == "" {
		return fmt.Sprintf("attempts=%d", audit.CleanupAttempts)
	}
	return fmt.Sprintf("attempts=%d error=%s", audit.CleanupAttempts, audit.CleanupError)
}

func (a App) adminAWSIdentity(ctx context.Context, args []string) error {
	return a.adminProviderIdentity(ctx, "admin aws-identity", "aws", args)
}

func (a App) adminProviders(ctx context.Context, args []string) error {
	args = stripKongCommandPath(args, "admin", "providers")
	if len(args) == 0 || isHelpArg(args[0]) {
		return Exit(2, "usage: crabbox admin providers <identity|policy> --provider <provider> [flags]")
	}
	switch args[0] {
	case "identity":
		return a.adminProviderIdentity(ctx, "admin providers identity", "", args[1:])
	case "policy":
		return a.adminProviderPolicy("admin providers policy", "", args[1:])
	default:
		return Exit(2, "usage: crabbox admin providers <identity|policy> --provider <provider> [flags]")
	}
}

func (a App) adminProviderIdentity(ctx context.Context, commandName, defaultProvider string, args []string) error {
	fs := newFlagSet("admin aws-identity", a.Stderr)
	provider := fs.String("provider", defaultProvider, "provider")
	region := fs.String("region", "", "AWS region used for the STS endpoint")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return Exit(2, "usage: crabbox %s --provider aws [--region <region>] [--json]", commandName)
	}
	if strings.ToLower(strings.TrimSpace(*provider)) != "aws" {
		return Exit(2, "admin provider identity currently supports --provider aws")
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	identity, err := coord.AdminAWSIdentity(ctx, *region)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(identity)
	}
	policyTarget := "-"
	if identity.PolicyTarget != nil {
		policyTarget = fmt.Sprintf("%s/%s", blank(identity.PolicyTarget.Type, "-"), blank(identity.PolicyTarget.Name, "-"))
	}
	fmt.Fprintf(a.Stdout, "aws identity account=%s arn=%s user_id=%s region=%s policy_target=%s\n",
		blank(identity.Account, "-"), blank(identity.ARN, "-"), blank(identity.UserID, "-"), blank(identity.Region, "-"), policyTarget)
	return nil
}

const awsProviderPolicyJSON = `{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "ec2:DescribeImages",
        "ec2:DescribeInstances",
        "ec2:DescribeInstanceTypes",
        "ec2:DescribeSpotPriceHistory",
        "ec2:DescribeKeyPairs",
        "ec2:DescribeSecurityGroups",
        "ec2:DescribeFastSnapshotRestores",
        "ec2:DescribeSnapshots",
        "ec2:DescribeSubnets",
        "ec2:DescribeVpcs",
        "ec2:DescribeHosts"
      ],
      "Resource": "*"
    },
    {
      "Effect": "Allow",
      "Action": [
        "ec2:ImportKeyPair",
        "ec2:DeleteKeyPair",
        "ec2:RunInstances",
        "ec2:CreateSecurityGroup",
        "ec2:AuthorizeSecurityGroupIngress",
        "ec2:RevokeSecurityGroupIngress",
        "ec2:CreateImage",
        "ec2:RegisterImage",
        "ec2:DeregisterImage",
        "ec2:CreateSnapshot",
        "ec2:DeleteSnapshot",
        "ec2:EnableFastSnapshotRestores",
        "ec2:CreateTags"
      ],
      "Resource": "*"
    },
    {
      "Sid": "DescribeRetainedVolumes",
      "Effect": "Allow",
      "Action": "ec2:DescribeVolumes",
      "Resource": "*",
      "Condition": {"StringEquals": {"aws:RequestedRegion": "<aws-region>"}}
    },
    {
      "Sid": "DeleteOwnedRootVolumes",
      "Effect": "Allow",
      "Action": "ec2:DeleteVolume",
      "Resource": "arn:aws:ec2:<aws-region>:<aws-resource-account>:volume/*",
      "Condition": {
        "StringEquals": {
          "aws:RequestedRegion": "<aws-region>",
          "aws:ResourceAccount": "<aws-account>",
          "ec2:ResourceTag/crabbox": "true",
          "ec2:ResourceTag/created_by": "crabbox"
        },
        "StringLike": {"ec2:ResourceTag/lease": "cbx_????????????"}
      }
    },
    {
      "Sid": "StopAndTerminateOwnedInstances",
      "Effect": "Allow",
      "Action": ["ec2:StopInstances", "ec2:TerminateInstances"],
      "Resource": "arn:aws:ec2:<aws-region>:<aws-resource-account>:instance/*",
      "Condition": {
        "StringEquals": {
          "aws:RequestedRegion": "<aws-region>",
          "aws:ResourceAccount": "<aws-account>",
          "ec2:ResourceTag/crabbox": "true",
          "ec2:ResourceTag/created_by": "crabbox"
        }
      }
    },
    {
      "Effect": "Allow",
      "Action": "servicequotas:GetServiceQuota",
      "Resource": "*"
    }
  ]
}`

func (a App) adminAWSPolicy(args []string) error {
	return a.adminProviderPolicy("admin aws-policy", "aws", args)
}

func (a App) adminProviderPolicy(commandName, defaultProvider string, args []string) error {
	fs := newFlagSet(commandName, a.Stderr)
	provider := fs.String("provider", defaultProvider, "provider")
	region := fs.String("region", "", "AWS region for owned-instance stop and termination permissions")
	account := fs.String("account", "", "AWS account ID for owned-instance stop and termination permissions (default: principal account)")
	target := fs.String("target", "", "target operating system")
	includeMacHosts := fs.Bool("mac-hosts", false, "include EC2 Mac Dedicated Host lifecycle permissions")
	hostLifecycle := fs.Bool("host-lifecycle", false, "include provider host lifecycle permissions")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return Exit(2, "usage: crabbox %s --provider aws [--region <region>] [--account <account-id>] [--target macos|--host-lifecycle|--mac-hosts]", commandName)
	}
	if strings.ToLower(strings.TrimSpace(*provider)) != "aws" {
		return Exit(2, "admin provider policy currently supports --provider aws")
	}
	if strings.EqualFold(strings.TrimSpace(*target), targetMacOS) {
		*hostLifecycle = true
	}
	if *account != "" && !regexp.MustCompile(`^\d{12}$`).MatchString(*account) {
		return Exit(2, "--account must be a 12-digit AWS account ID")
	}
	if *region != "" && !regexp.MustCompile(`^[a-z]{2}(?:-[a-z]+)+-\d+$`).MatchString(*region) {
		return Exit(2, "--region must be an AWS region such as eu-west-1")
	}
	policyRegion := "<aws-region>"
	if *region != "" {
		policyRegion = *region
	}
	policyAccount := "${aws:PrincipalAccount}"
	resourceAccount := "*"
	if *account != "" {
		policyAccount = *account
		resourceAccount = *account
	}
	policy := strings.NewReplacer("<aws-region>", policyRegion, "<aws-account>", policyAccount, "<aws-resource-account>", resourceAccount).Replace(awsProviderPolicyJSON)
	if *includeMacHosts || *hostLifecycle {
		combined, err := combineIAMPolicyJSON(policy, macHostLifecyclePolicyJSON)
		if err != nil {
			return err
		}
		policy = combined
	}
	fmt.Fprintln(a.Stdout, policy)
	return nil
}

type iamPolicyDocument struct {
	Version   string            `json:"Version"`
	Statement []json.RawMessage `json:"Statement"`
}

func combineIAMPolicyJSON(policies ...string) (string, error) {
	combined := iamPolicyDocument{Version: "2012-10-17"}
	for _, policy := range policies {
		var doc iamPolicyDocument
		if err := json.Unmarshal([]byte(policy), &doc); err != nil {
			return "", err
		}
		if doc.Version != "" {
			combined.Version = doc.Version
		}
		combined.Statement = append(combined.Statement, doc.Statement...)
	}
	out, err := json.MarshalIndent(combined, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func (a App) adminMacHosts(ctx context.Context, args []string) error {
	args = stripKongCommandPath(args, "admin", "mac-hosts")
	return a.adminHostsWithCommand(ctx, "admin mac-hosts", args)
}

func (a App) adminHosts(ctx context.Context, args []string) error {
	args = stripKongCommandPath(args, "admin", "hosts")
	return a.adminHostsWithCommand(ctx, "admin hosts", args)
}

func (a App) adminHostsWithCommand(ctx context.Context, commandName string, args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		return Exit(2, "usage: crabbox %s <list|offerings|quota|allocate|release|reservation|clear|policy> [--provider aws] [--target macos] [flags]", commandName)
	}
	switch args[0] {
	case "list":
		return a.adminMacHostsList(ctx, args[1:])
	case "offerings":
		return a.adminMacHostOfferings(ctx, args[1:])
	case "quota":
		return a.adminMacHostQuota(ctx, args[1:])
	case "allocate":
		return a.adminMacHostsAllocate(ctx, args[1:])
	case "release":
		return a.adminMacHostsRelease(ctx, args[1:])
	case "reservation", "clear":
		return a.adminHostReservation(ctx, args[0], args[1:])
	case "policy":
		return a.adminMacHostsPolicy(args[1:])
	default:
		return Exit(2, "usage: crabbox %s <list|offerings|quota|allocate|release|reservation|clear|policy> [--provider aws] [--target macos] [flags]", commandName)
	}
}

func (a App) adminHostReservation(ctx context.Context, action string, args []string) error {
	args, force := extractBoolFlag(args, "force")
	args, jsonOut := extractBoolFlag(args, "json")
	args, hostID := extractFirstPositionalArg(args, map[string]bool{"provider": true, "target": true, "region": true})
	fs := newFlagSet("admin hosts "+action, a.Stderr)
	provider, target := adminHostScopeFlags(fs)
	region := fs.String("region", "", "AWS region")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateAdminHostScope(*provider, *target); err != nil {
		return err
	}
	if hostID == "" || fs.NArg() != 0 || (action == "reservation" && force) {
		return Exit(2, "usage: crabbox admin hosts %s <host-id> [--region <region>] [--json]%s", action, map[bool]string{true: " [--force]"}[action == "clear"])
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	result, err := coord.AdminHostReservation(ctx, *region, hostID, action == "clear", force)
	if err != nil {
		return err
	}
	if jsonOut {
		return json.NewEncoder(a.Stdout).Encode(result)
	}
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

func adminHostScopeFlags(fs flagSetLike) (*string, *string) {
	provider := fs.String("provider", "aws", "host provider")
	target := fs.String("target", targetMacOS, "host target operating system")
	return provider, target
}

type flagSetLike interface {
	String(name, value, usage string) *string
}

func validateAdminHostScope(provider, target string) error {
	provider = strings.ToLower(strings.TrimSpace(provider))
	target = strings.ToLower(strings.TrimSpace(target))
	if provider == "" {
		provider = "aws"
	}
	if target == "" {
		target = targetMacOS
	}
	if provider != "aws" || target != targetMacOS {
		return Exit(2, "admin hosts currently supports --provider aws --target macos")
	}
	return nil
}

const macHostLifecyclePolicyJSON = `{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "ec2:DescribeHosts",
        "ec2:DescribeInstanceTypeOfferings"
      ],
      "Resource": "*"
    },
    {
      "Effect": "Allow",
      "Action": [
        "ec2:AllocateHosts",
        "ec2:ReleaseHosts"
      ],
      "Resource": "*"
    },
    {
      "Effect": "Allow",
      "Action": "ec2:CreateTags",
      "Resource": "*",
      "Condition": {
        "StringEquals": {
          "ec2:CreateAction": "AllocateHosts"
        }
      }
    },
    {
      "Effect": "Allow",
      "Action": [
        "servicequotas:GetServiceQuota",
        "servicequotas:ListServiceQuotas"
      ],
      "Resource": "*"
    }
  ]
}`

func (a App) adminMacHostsPolicy(args []string) error {
	fs := newFlagSet("admin mac-hosts policy", a.Stderr)
	provider, target := adminHostScopeFlags(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return Exit(2, "usage: crabbox admin mac-hosts policy")
	}
	if err := validateAdminHostScope(*provider, *target); err != nil {
		return err
	}
	fmt.Fprintln(a.Stdout, macHostLifecyclePolicyJSON)
	return nil
}

func (a App) adminMacHostsList(ctx context.Context, args []string) error {
	fs := newFlagSet("admin mac-hosts list", a.Stderr)
	provider, target := adminHostScopeFlags(fs)
	region := fs.String("region", "", "AWS region")
	serverType := fs.String("type", "", "filter by EC2 Mac instance type")
	state := fs.String("state", "", "filter by host state")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateAdminHostScope(*provider, *target); err != nil {
		return err
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	hosts, err := coord.AdminMacHosts(ctx, *region, *serverType, *state)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(hosts))
	}
	for _, host := range hosts {
		fmt.Fprintf(a.Stdout, "%-18s %-12s %-14s %-12s %-10s auto=%s allocated=%s\n",
			host.ID, host.Region, host.AvailabilityZone, host.InstanceType, host.State,
			blank(host.AutoPlacement, "-"), blank(host.AllocationTime, "-"))
	}
	return nil
}

func (a App) adminMacHostOfferings(ctx context.Context, args []string) error {
	fs := newFlagSet("admin mac-hosts offerings", a.Stderr)
	provider, target := adminHostScopeFlags(fs)
	region := fs.String("region", "", "AWS region")
	serverType := fs.String("type", "mac2.metal", "EC2 Mac instance type")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateAdminHostScope(*provider, *target); err != nil {
		return err
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	offerings, err := coord.AdminMacHostOfferings(ctx, *region, *serverType)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(offerings))
	}
	for _, offering := range offerings {
		fmt.Fprintf(a.Stdout, "%-12s %-14s %-12s\n",
			offering.Region, offering.AvailabilityZone, offering.InstanceType)
	}
	return nil
}

func (a App) adminMacHostQuota(ctx context.Context, args []string) error {
	fs := newFlagSet("admin mac-hosts quota", a.Stderr)
	provider, target := adminHostScopeFlags(fs)
	region := fs.String("region", "", "AWS region")
	serverType := fs.String("type", "mac2.metal", "EC2 Mac instance type")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateAdminHostScope(*provider, *target); err != nil {
		return err
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	quotas, err := coord.AdminMacHostQuotas(ctx, *region, *serverType)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(quotas))
	}
	if len(quotas) == 0 {
		fmt.Fprintf(a.Stdout, "no EC2 Mac Dedicated Host quota found for type=%s region=%s\n", *serverType, blank(*region, "-"))
		return nil
	}
	for _, quota := range quotas {
		fmt.Fprintf(a.Stdout, "quota region=%s type=%s code=%s name=%q value=%g adjustable=%t global=%t unit=%s\n",
			blank(*region, "-"), *serverType, quota.QuotaCode, quota.QuotaName, quota.Value, quota.Adjustable, quota.GlobalQuota, blank(quota.Unit, "-"))
	}
	return nil
}

func (a App) adminMacHostsAllocate(ctx context.Context, args []string) error {
	args, forceAnywhere := extractBoolFlag(args, "force")
	args, jsonAnywhere := extractBoolFlag(args, "json")
	args, dryRunAnywhere := extractBoolFlag(args, "dry-run")
	fs := newFlagSet("admin mac-hosts allocate", a.Stderr)
	provider, target := adminHostScopeFlags(fs)
	region := fs.String("region", "", "AWS region")
	serverType := fs.String("type", "mac2.metal", "EC2 Mac instance type")
	availabilityZone := fs.String("availability-zone", "", "AWS availability zone")
	dryRun := fs.Bool("dry-run", false, "validate allocation request without allocating a host")
	force := fs.Bool("force", false, "confirm host allocation")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateAdminHostScope(*provider, *target); err != nil {
		return err
	}
	if forceAnywhere {
		*force = true
	}
	if jsonAnywhere {
		*jsonOut = true
	}
	if dryRunAnywhere {
		*dryRun = true
	}
	if !*dryRun && !*force {
		return Exit(2, "admin mac-hosts allocate requires --force")
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	if *dryRun {
		checks, err := coord.AdminDryRunAllocateMacHost(ctx, *region, *serverType, *availabilityZone)
		if err != nil {
			return err
		}
		checks = sanitizeMacHostDryRunChecks(checks)
		if *jsonOut {
			return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(checks))
		}
		for _, check := range checks {
			status := "blocked"
			if check.OK {
				status = "ok"
			}
			fmt.Fprintf(a.Stdout, "dry-run %s region=%s az=%s type=%s message=%s\n",
				status, check.Region, check.AvailabilityZone, check.InstanceType, summarizeMacHostDryRunMessage(check.Message))
		}
		return nil
	}
	hosts, err := coord.AdminAllocateMacHost(ctx, *region, *serverType, *availabilityZone)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(hosts))
	}
	for _, host := range hosts {
		fmt.Fprintf(a.Stdout, "allocated host=%s region=%s az=%s type=%s state=%s\n",
			host.ID, host.Region, host.AvailabilityZone, host.InstanceType, host.State)
	}
	return nil
}

func sanitizeMacHostDryRunChecks(checks []CoordinatorMacHostAllocationDryRun) []CoordinatorMacHostAllocationDryRun {
	sanitized := make([]CoordinatorMacHostAllocationDryRun, len(checks))
	for i, check := range checks {
		check.Message = summarizeMacHostDryRunMessage(check.Message)
		sanitized[i] = check
	}
	return sanitized
}

func summarizeMacHostDryRunMessage(message string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		return "-"
	}
	code := xmlTagValue(message, "Code")
	if code == "DryRunOperation" || strings.Contains(message, "DryRunOperation") {
		return "DryRunOperation: request would have succeeded"
	}
	if code == "UnauthorizedOperation" || strings.Contains(message, "UnauthorizedOperation") {
		return "UnauthorizedOperation: coordinator AWS identity needs EC2 Mac host lifecycle permissions, including ec2:AllocateHosts and ec2:CreateTags"
	}
	if code != "" {
		return code
	}
	const max = 240
	if len(message) > max {
		return strings.TrimSpace(message[:max]) + "..."
	}
	return message
}

func xmlTagValue(input, tag string) string {
	open := "<" + tag + ">"
	close := "</" + tag + ">"
	start := strings.Index(input, open)
	if start < 0 {
		return ""
	}
	start += len(open)
	end := strings.Index(input[start:], close)
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(input[start : start+end])
}

func (a App) adminMacHostsRelease(ctx context.Context, args []string) error {
	args, forceAnywhere := extractBoolFlag(args, "force")
	args, jsonAnywhere := extractBoolFlag(args, "json")
	var positionalID string
	args, positionalID = extractFirstPositionalArg(args, map[string]bool{
		"id":       true,
		"provider": true,
		"region":   true,
		"target":   true,
	})
	fs := newFlagSet("admin mac-hosts release", a.Stderr)
	provider, target := adminHostScopeFlags(fs)
	id := fs.String("id", "", "EC2 Mac Dedicated Host id")
	region := fs.String("region", "", "AWS region")
	force := fs.Bool("force", false, "confirm host release")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateAdminHostScope(*provider, *target); err != nil {
		return err
	}
	if *id == "" {
		*id = positionalID
	}
	if forceAnywhere {
		*force = true
	}
	if jsonAnywhere {
		*jsonOut = true
	}
	if *id == "" {
		return Exit(2, "usage: crabbox admin mac-hosts release <host-id> [--region <region>] --force")
	}
	if !*force {
		return Exit(2, "admin mac-hosts release requires --force")
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	released, err := coord.AdminReleaseMacHost(ctx, *region, *id)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(released))
	}
	fmt.Fprintf(a.Stdout, "released host=%s region=%s released=%s\n", *id, blank(*region, "-"), strings.Join(released, ","))
	return nil
}

func (a App) adminRelease(ctx context.Context, args []string) error {
	args, deleteAnywhere := extractBoolFlag(args, "delete")
	args, jsonAnywhere := extractBoolFlag(args, "json")
	fs := newFlagSet("admin release", a.Stderr)
	id := fs.String("id", "", "lease id or slug")
	deleteServer := fs.Bool("delete", false, "delete server while releasing")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *id == "" && fs.NArg() > 0 {
		*id = fs.Arg(0)
	}
	if *id == "" {
		return Exit(2, "usage: crabbox admin release --id <lease-id-or-slug>")
	}
	if deleteAnywhere {
		*deleteServer = true
	}
	if jsonAnywhere {
		*jsonOut = true
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	current, err := coord.GetLease(ctx, *id)
	if err != nil {
		return err
	}
	expectedProvider, err := canonicalProviderName(current.Provider)
	if err != nil {
		return err
	}
	lease, err := coord.AdminReleaseLeaseForProvider(ctx, *id, *deleteServer, expectedProvider)
	if err != nil {
		return err
	}
	if err := validateCoordinatorProviderIdentity(expectedProvider, lease.ID, lease.Provider, true); err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(lease)
	}
	fmt.Fprintf(a.Stdout, "released %s slug=%s state=%s delete=%t\n", lease.ID, blank(lease.Slug, "-"), lease.State, *deleteServer)
	return nil
}

func (a App) adminDelete(ctx context.Context, args []string) error {
	args, forceAnywhere := extractBoolFlag(args, "force")
	args, jsonAnywhere := extractBoolFlag(args, "json")
	fs := newFlagSet("admin delete", a.Stderr)
	id := fs.String("id", "", "lease id or slug")
	force := fs.Bool("force", false, "confirm deletion")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *id == "" && fs.NArg() > 0 {
		*id = fs.Arg(0)
	}
	if *id == "" {
		return Exit(2, "usage: crabbox admin delete --id <lease-id-or-slug> --force")
	}
	if forceAnywhere {
		*force = true
	}
	if jsonAnywhere {
		*jsonOut = true
	}
	if !*force {
		return Exit(2, "admin delete requires --force")
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	lease, err := coord.AdminDeleteLease(ctx, *id)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(lease)
	}
	fmt.Fprintf(a.Stdout, "deleted %s slug=%s state=%s\n", lease.ID, blank(lease.Slug, "-"), lease.State)
	return nil
}

func configuredCoordinator() (*CoordinatorClient, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	coord, ok, err := newCoordinatorClient(cfg)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, Exit(2, "command requires a configured coordinator")
	}
	return coord, nil
}

func configuredAdminCoordinator() (*CoordinatorClient, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	coord, ok, err := newCoordinatorClient(adminCoordinatorConfig(cfg))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, Exit(2, "admin command requires a configured coordinator")
	}
	// Reject missing credentials before callers perform guest-side preparation.
	if !coord.hasConfiguredAuth() {
		return nil, Exit(2, "admin command requires broker authentication; run crabbox login or configure broker credentials")
	}
	return coord, nil
}
