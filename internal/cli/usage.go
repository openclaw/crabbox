package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
)

func (a App) usage(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "resolve" {
		return a.usageResolve(ctx, args[1:])
	}
	fs := newFlagSet("usage", a.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: crabbox usage [flags]\n       crabbox usage resolve <lease-id> (--cost <usd> | --accept-estimate) --reason <text> [--json]\n\nresolve requires coordinator admin authorization.")
		fs.PrintDefaults()
	}
	scope := fs.String("scope", "user", "scope: user, org, or all")
	owner := fs.String("user", "", "owner identity")
	org := fs.String("org", "", "org name")
	month := fs.String("month", time.Now().UTC().Format("2006-01"), "month: YYYY-MM")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *scope != "user" && *scope != "org" && *scope != "all" {
		return Exit(2, "usage scope must be user, org, or all")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	coord, ok, err := newCoordinatorClient(cfg)
	if err != nil {
		return err
	}
	if !ok {
		return Exit(2, "usage requires a configured coordinator")
	}
	res, err := coord.Usage(ctx, *scope, *owner, *org, *month)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(res)
	}
	printUsageSummary(a.Stdout, res.Usage)
	printCostLimits(a.Stdout, res.Limits)
	return nil
}

func (a App) usageResolve(ctx context.Context, args []string) error {
	fs := newFlagSet("usage resolve <lease-id>", a.Stderr)
	cost := fs.Float64("cost", 0, "verified lease cost in USD (including zero)")
	accept := fs.Bool("accept-estimate", false, "explicitly accept the recorded committed estimate")
	reason := fs.String("reason", "", "required accounting resolution reason (1-2000 characters)")
	jsonOut := fs.Bool("json", false, "print the resolution audit history as JSON")
	args, leaseID := extractFirstPositionalArg(args, map[string]bool{"cost": true, "reason": true})
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if leaseID == "" || fs.NArg() != 0 {
		return Exit(2, "usage: crabbox usage resolve <lease-id> (--cost <usd> | --accept-estimate) --reason <text>")
	}
	if flagWasSet(fs, "cost") == *accept {
		return Exit(2, "usage resolve requires exactly one of --cost or --accept-estimate")
	}
	if math.IsNaN(*cost) || math.IsInf(*cost, 0) || *cost < 0 {
		return Exit(2, "usage resolve --cost must be a finite non-negative USD amount")
	}
	if strings.TrimSpace(*reason) == "" || len([]rune(*reason)) > 2000 {
		return Exit(2, "usage resolve requires --reason with 1-2000 characters")
	}
	input := CoordinatorUsageResolutionRequest{Kind: "accept-estimate", Reason: strings.TrimSpace(*reason)}
	if !*accept {
		input.Kind = "verified-cost"
		input.AmountUSD = cost
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	res, err := coord.ResolveUsage(ctx, leaseID, input)
	if err != nil {
		var httpErr CoordinatorHTTPError
		if errors.As(err, &httpErr) && coordinatorResponseErrorCode(err, http.StatusConflict) == "lease_still_live" {
			var body struct {
				Message string `json:"message"`
			}
			if json.Unmarshal([]byte(httpErr.Message), &body) == nil && body.Message != "" {
				return errors.New(body.Message)
			}
		}
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(res)
	}
	if len(res.Resolutions) == 0 {
		return fmt.Errorf("coordinator returned no accounting resolution")
	}
	resolution := res.Resolutions[len(res.Resolutions)-1]
	fmt.Fprintf(a.Stdout, "resolved lease=%s kind=%s amount=$%.2f actor=%s at=%s reason=%s\n", res.LeaseID, resolution.Kind, resolution.AmountUSD, resolution.Actor, resolution.Timestamp, resolution.Reason)
	return nil
}

func printUsageSummary(out interface{ Write([]byte) (int, error) }, usage CoordinatorUsageSummary) {
	scopeParts := []string{"scope=" + usage.Scope}
	if usage.Owner != "" {
		scopeParts = append(scopeParts, "user="+usage.Owner)
	}
	if usage.Org != "" {
		scopeParts = append(scopeParts, "org="+usage.Org)
	}
	fmt.Fprintf(out, "usage month=%s %s\n", usage.Month, strings.Join(scopeParts, " "))
	fmt.Fprintf(out, "total leases=%d active=%d runtime=%s estimated=$%.2f reserved=$%.2f%s\n",
		usage.Leases, usage.ActiveLeases, formatDurationSeconds(usage.RuntimeSeconds), usage.EstimatedUSD, usage.ReservedUSD, formatCommittedUSD(usage.CommittedUSD))
	printUsageGroups(out, "owners", usage.ByOwner)
	printUsageGroups(out, "orgs", usage.ByOrg)
	printUsageGroups(out, "providers", usage.ByProvider)
	printUsageGroups(out, "server_types", usage.ByServerType)
	printUsageGroups(out, "by machine", usage.ByMachine)
	for _, fallback := range usage.PricingFallbacks {
		fmt.Fprintf(out, "warning: cost estimate fallback provider=%s type=%s leases=%d reason=%s: %s\n", fallback.Provider, fallback.ServerType, fallback.Leases, fallback.Reason, fallback.Message)
	}
}

func printUsageGroups(out interface{ Write([]byte) (int, error) }, title string, groups []CoordinatorUsageGroup) {
	if len(groups) == 0 {
		return
	}
	fmt.Fprintf(out, "%s:\n", title)
	for _, group := range groups {
		name := group.Key
		if group.Label != "" {
			name = group.Label + " (" + group.Key + ")"
		}
		cpu := ""
		if group.CPUSeconds != nil {
			cpu = fmt.Sprintf(" cpu-hours=%.2f", float64(*group.CPUSeconds)/3600)
		}
		fmt.Fprintf(out, "  %-24s leases=%-3d active=%-3d runtime=%-9s estimated=$%-8.2f reserved=$%.2f%s\n",
			name, group.Leases, group.ActiveLeases, formatDurationSeconds(group.RuntimeSeconds), group.EstimatedUSD, group.ReservedUSD, formatCommittedUSD(group.CommittedUSD)+cpu)
	}
}

func formatCommittedUSD(value *float64) string {
	if value == nil {
		return ""
	}
	return fmt.Sprintf(" committed=$%.2f", *value)
}

func printCostLimits(out interface{ Write([]byte) (int, error) }, limits CoordinatorCostLimits) {
	fmt.Fprintln(out, "limits:")
	fmt.Fprintf(out, "  active leases: fleet=%s user=%s org=%s\n",
		formatIntLimit(limits.MaxActiveLeases), formatIntLimit(limits.MaxActiveLeasesPerOwner), formatIntLimit(limits.MaxActiveLeasesPerOrg))
	if limits.MaxActiveLeasesPerCapacityAdmin > 0 || len(limits.CapacityAdminOwners) > 0 {
		fmt.Fprintf(out, "  capacity admin: user=%s owners=%d\n",
			formatIntLimit(limits.MaxActiveLeasesPerCapacityAdmin), len(limits.CapacityAdminOwners))
	}
	fmt.Fprintf(out, "  monthly usd:   fleet=%s user=%s org=%s\n",
		formatUSDLimit(limits.MaxMonthlyUSD), formatUSDLimit(limits.MaxMonthlyUSDPerOwner), formatUSDLimit(limits.MaxMonthlyUSDPerOrg))
}

func formatDurationSeconds(seconds int64) string {
	if seconds <= 0 {
		return "0s"
	}
	return (time.Duration(seconds) * time.Second).Round(time.Second).String()
}

func formatIntLimit(value int) string {
	if value <= 0 {
		return "off"
	}
	return fmt.Sprint(value)
}

func formatUSDLimit(value float64) string {
	if value <= 0 {
		return "off"
	}
	return fmt.Sprintf("$%.2f", value)
}
