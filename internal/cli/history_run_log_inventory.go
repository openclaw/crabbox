package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"time"
)

const maxOwnInventoryIDs = 16

var coordinatorInventoryID = regexp.MustCompile(`^run_([a-f0-9]{12}|[a-f0-9]{32})$`)

func (a App) ownRunLogInventory(ctx context.Context, args []string) error {
	fs := newFlagSet("history run-log-inventory", a.Stderr)
	before := fs.String("before", "", "UTC completion cutoff")
	local := fs.Bool("local", false, "select all confirmed locally recorded IDs for the configured coordinator")
	asJSON := fs.Bool("json", false, "print aggregate counts as JSON")
	if err := parseFlags(fs, reorderInterspersedFlags(fs, args)); err != nil {
		return err
	}
	ids := fs.Args()
	if _, err := time.Parse(time.RFC3339Nano, *before); err != nil || !inventoryCutoffPattern.MatchString(*before) || (*local == (len(ids) > 0)) || len(ids) > maxOwnInventoryIDs {
		return Exit(2, "usage: crabbox history run-log-inventory --before <UTC-instant> [--json] (--local | <run-id>... up to 16)")
	}
	for _, id := range ids {
		if !coordinatorInventoryID.MatchString(id) {
			return Exit(2, "expected an exact coordinator run ID")
		}
	}
	coord, err := configuredCoordinator()
	if err != nil {
		return err
	}
	scope := "supplied IDs only"
	if *local {
		ids, err = localInventoryRunIDs(coord.BaseURL)
		if err != nil {
			return err
		}
		scope = "locally recorded IDs only"
	}
	// Pin the normal requester headers across every page and retry, including token-command credentials.
	headers := make(http.Header)
	if err := coord.resolveRequestHeaders(ctx, headers); err != nil {
		if ctx.Err() != nil {
			return inventoryReadError(ctx.Err())
		}
		return &httpDiagnosticError{message: "could not resolve the inventory credential; check the configured sign-in or token command", cause: err}
	}
	coord.admissionAuth = &coordinatorAdmissionAuth{captured: true, headers: headers}
	coord.readRetryWriter = a.Stderr
	slices.Sort(ids)
	ids = slices.Compact(ids)
	sources := []string{"githubVerifiedAtAdmission", "attributionOnly"}
	report := struct {
		SchemaVersion int                                    `json:"schemaVersion"`
		Scope         string                                 `json:"scope"`
		Cutoff        string                                 `json:"cutoff"`
		Counts        map[string]map[string]map[string]int64 `json:"counts"`
	}{1, scope, *before, make(map[string]map[string]map[string]int64)}
	for _, source := range sources {
		report.Counts[source] = make(map[string]map[string]int64)
	}
	// Authenticate even an empty local selection, then print only after every batch validates.
	for start := 0; ; start += maxOwnInventoryIDs {
		end := min(start+maxOwnInventoryIDs, len(ids))
		batch := ids[start:end]
		query := url.Values{"cutoff": {*before}, "id": batch}
		var page struct {
			SchemaVersion int                                     `json:"schemaVersion"`
			Scope         string                                  `json:"scope"`
			Cutoff        string                                  `json:"cutoff"`
			Counts        map[string]map[string]map[string]*int64 `json:"counts"`
		}
		if err := coord.doRead(ctx, "/v1/history/run-log-inventory?"+query.Encode(), &page); err != nil {
			return inventoryReadError(err)
		}
		if page.SchemaVersion != 1 || page.Cutoff != *before || page.Scope != "supplied IDs only" || len(page.Counts) != len(sources) {
			return fmt.Errorf("unexpected requester run log inventory")
		}
		remaining := int64(len(batch))
		for _, source := range sources {
			counts := page.Counts[source]
			n, err := validateInventoryCounts(counts, remaining)
			if err != nil || n > remaining {
				return fmt.Errorf("invalid requester run log inventory counts")
			}
			remaining -= n
			addInventoryCounts(report.Counts[source], counts)
		}
		if end == len(ids) {
			break
		}
	}
	if *asJSON {
		return json.NewEncoder(a.Stdout).Encode(report)
	}
	fmt.Fprintf(a.Stdout, "run log inventory (%s), cutoff %s\n", scope, *before)
	for _, source := range sources {
		fmt.Fprintln(a.Stdout, source)
		for _, group := range inventoryGroups {
			c := report.Counts[source][group]
			fmt.Fprintf(a.Stdout, "  %s retained=%d evicted=%d empty=%d unknown=%d\n", group, c["retained"], c["evicted"], c["empty"], c["unknown"])
		}
	}
	return nil
}

func inventoryReadError(err error) error {
	message := "invalid or unreadable inventory response; check the coordinator version and retry"
	var response CoordinatorHTTPError
	var transport *httpDiagnosticError
	switch {
	case errors.Is(err, context.Canceled):
		message = "requester run log inventory canceled"
	case errors.Is(err, context.DeadlineExceeded):
		message = "requester run log inventory timed out; check the coordinator connection and retry"
	case errors.As(err, &response):
		if response.StatusCode == 401 || response.StatusCode == 403 {
			message = fmt.Sprintf("requester run log inventory requires a signed-in GitHub account; run crabbox login (HTTP %d)", response.StatusCode)
		} else {
			message = fmt.Sprintf("requester run log inventory failed (HTTP %d)", response.StatusCode)
		}
	case errors.As(err, &transport):
		message = transport.DiagnosticMessage() + "; check the configured coordinator address, network and TLS settings"
	}
	return &httpDiagnosticError{message: message, cause: err}
}

func localInventoryRunIDs(baseURL string) ([]string, error) {
	reference := coordinatorHistoryReference(baseURL)
	if reference == "" {
		return nil, fmt.Errorf("invalid coordinator reference")
	}
	root, err := localHistoryRoot(false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	held, err := localHistoryLock(root, false, true)
	if err != nil {
		return nil, fmt.Errorf("private local history namespace unavailable")
	}
	defer localHistoryUnlock(held)
	runs, err := localHistoryChild(root, "runs")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer runs.Close()
	listing, err := runs.Open(".")
	if err != nil {
		return nil, err
	}
	defer listing.Close()
	const maxManifests = 128
	entries, err := listing.ReadDir(maxManifests + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > maxManifests {
		return nil, fmt.Errorf("local history exceeds inventory scan limit; supply exact run IDs")
	}
	selected := map[string]struct{}{}
	for _, entry := range entries {
		if !localHistoryID(entry.Name()) {
			continue
		}
		dir, err := localHistoryChild(runs, entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot open private local history record")
		}
		data, err := localHistoryReadBytes(dir, "record.json", localHistoryMetadataLimit)
		dir.Close()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot read private local history metadata")
		}
		var record struct {
			SchemaVersion                                                int
			ID, CoordinatorState, CoordinatorReference, CoordinatorRunID string
		}
		if json.Unmarshal(data, &record) != nil || (record.SchemaVersion != 1 && record.SchemaVersion != 2) || record.ID != entry.Name() {
			return nil, fmt.Errorf("invalid private local history metadata")
		}
		if record.CoordinatorReference != reference || record.CoordinatorState != "recorded" || !coordinatorInventoryID.MatchString(record.CoordinatorRunID) {
			continue
		}
		selected[record.CoordinatorRunID] = struct{}{}
	}
	return slices.Sorted(maps.Keys(selected)), nil
}
