package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"time"
)

type adminRunLogInventoryKongCmd struct {
	Args []string `arg:"" optional:""`
}

type runLogInventoryPage struct {
	Cutoff     string                       `json:"cutoff"`
	Counts     map[string]map[string]*int64 `json:"counts"`
	NextCursor json.RawMessage              `json:"nextCursor"`
}

var inventoryCutoffPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)
var inventoryGroups = []string{"finishedBefore", "active", "finishedAtOrAfter", "invalidOrMissingEndedAt", "unknownState"}

var inventoryDispositions = []string{"retained", "evicted", "empty", "unknown"}

func (p runLogInventoryPage) accumulate(cutoff string, totals map[string]map[string]int64) (string, error) {
	const pageSize = 32
	var next string
	if len(p.NextCursor) == 0 || (string(p.NextCursor) != "null" && (json.Unmarshal(p.NextCursor, &next) != nil || next == "" || len(next) > 512)) {
		return "", fmt.Errorf("invalid run log inventory continuation")
	}
	if p.Cutoff != cutoff {
		return "", fmt.Errorf("unexpected run log inventory cutoff")
	}
	rows, err := validateInventoryCounts(p.Counts, pageSize)
	if err != nil {
		return "", err
	}
	if rows > pageSize || (next != "" && rows != pageSize) {
		return "", fmt.Errorf("invalid run log inventory page size")
	}
	addInventoryCounts(totals, p.Counts)
	return next, nil
}

func addInventoryCounts(totals map[string]map[string]int64, counts map[string]map[string]*int64) {
	for _, group := range inventoryGroups {
		if totals[group] == nil {
			totals[group] = make(map[string]int64, len(inventoryDispositions))
		}
		for _, disposition := range inventoryDispositions {
			totals[group][disposition] += *counts[group][disposition]
		}
	}
}

func validateInventoryCounts(counts map[string]map[string]*int64, limit int64) (int64, error) {
	if len(counts) != len(inventoryGroups) {
		return 0, fmt.Errorf("unexpected run log inventory page")
	}
	var rows int64
	for _, group := range inventoryGroups {
		counts := counts[group]
		if len(counts) != len(inventoryDispositions) {
			return 0, fmt.Errorf("incomplete run log inventory group %s", group)
		}
		for _, disposition := range inventoryDispositions {
			count := counts[disposition]
			if count == nil || *count < 0 || *count > limit {
				return 0, fmt.Errorf("invalid run log disposition count")
			}
			rows += *count
		}
	}
	return rows, nil
}

func (c *adminRunLogInventoryKongCmd) Run(ctx context.Context, app App) error {
	fs := newFlagSet("admin run-log-inventory", app.Stderr)
	before := fs.String("before", "", "strict UTC completion cutoff")
	jsonOut := fs.Bool("json", false, "print aggregate counts as JSON")
	if err := parseFlags(fs, c.Args); err != nil {
		return err
	}
	if _, err := time.Parse(time.RFC3339Nano, *before); err != nil || !inventoryCutoffPattern.MatchString(*before) || fs.NArg() != 0 {
		return Exit(2, "usage: crabbox admin run-log-inventory --before <UTC-instant-ending-in-Z> [--json]")
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	query := url.Values{"cutoff": {*before}}
	counts := make(map[string]map[string]int64, len(inventoryGroups))
	for {
		var page runLogInventoryPage
		if err := coord.doRead(ctx, "/v1/admin/run-log-inventory?"+query.Encode(), &page); err != nil {
			return err
		}
		next, err := page.accumulate(*before, counts)
		if err != nil {
			return err
		}
		if next == "" {
			break
		}
		if next == query.Get("cursor") {
			return fmt.Errorf("run log inventory cursor did not advance")
		}
		query.Set("cursor", next)
	}
	if *jsonOut {
		return json.NewEncoder(app.Stdout).Encode(struct {
			Cutoff string                      `json:"cutoff"`
			Counts map[string]map[string]int64 `json:"counts"`
		}{*before, counts})
	}
	fmt.Fprintf(app.Stdout, "run log inventory, cutoff %s\n", *before)
	for _, group := range inventoryGroups {
		total := counts[group]
		fmt.Fprintf(app.Stdout, "%s retained=%d evicted=%d empty=%d unknown=%d\n", group, total["retained"], total["evicted"], total["empty"], total["unknown"])
	}
	return nil
}
