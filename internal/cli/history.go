package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

func (a App) history(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "run-log-inventory" {
		return a.ownRunLogInventory(ctx, args[1:])
	}
	if len(args) > 0 && (args[0] == "prune" || args[0] == "delete") {
		return a.localHistoryMaintenance(args)
	}
	fs := newFlagSet("history", a.Stderr)
	source := fs.String("source", "", "record source: local, coordinator, or all")
	leaseID := fs.String("lease", "", "filter by lease id")
	owner := fs.String("owner", "", "filter by owner")
	org := fs.String("org", "", "filter by org")
	state := fs.String("state", "", "filter by state")
	limit := fs.Int("limit", 50, "maximum runs")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	sourceName, coord, err := resolveHistorySource(*source)
	if err != nil && sourceName != "all" {
		return err
	}
	if sourceName != "" {
		return a.historyFromSources(ctx, sourceName, coord, localHistoryFilter{LeaseID: *leaseID, State: *state, Limit: *limit}, *owner, *org, *jsonOut, err)
	}
	runs, err := coord.Runs(ctx, *leaseID, *owner, *org, *state, *limit)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(runs))
	}
	for _, run := range runs {
		telemetry := runTelemetryStatusSummary(run.Telemetry)
		if telemetry != "" {
			telemetry = " resources=" + telemetry
		}
		fmt.Fprintf(a.Stdout, "%-16s %-16s %-16s %-9s phase=%s exit=%s duration=%s started=%s%s command=%s\n",
			run.ID, blank(run.LeaseID, "-"), blank(run.Slug, "-"), run.State, blank(run.Phase, "-"), formatRunExit(run.ExitCode), formatMs(run.DurationMs), run.StartedAt, telemetry, strings.Join(run.Command, " "))
	}
	return nil
}

func (a App) logs(ctx context.Context, args []string) error {
	args, jsonAnywhere := extractBoolFlag(args, "json")
	fs := newFlagSet("logs", a.Stderr)
	source := fs.String("source", "", "record source: local, coordinator, or all")
	runIDValue, args := popLeadingRunID(args)
	runID := fs.String("id", runIDValue, "run id")
	tail := fs.Int("tail", 0, "print only the last N log lines")
	jsonOut := fs.Bool("json", false, "print JSON metadata and log")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *runID == "" && fs.NArg() > 0 {
		*runID = fs.Arg(0)
	}
	if *runID == "" {
		return Exit(2, "usage: crabbox logs <run-id>")
	}
	if jsonAnywhere {
		*jsonOut = true
	}
	if *tail < 0 {
		return Exit(2, "tail must be >= 0")
	}
	sourceName, coord, err := resolveHistorySource(*source)
	if err != nil && sourceName != "all" {
		return err
	}
	if sourceName != "" {
		return a.localHistoryRead(ctx, sourceName, coord, *runID, "logs", *tail, false, *jsonOut, err)
	}
	logText, err := coord.RunLogs(ctx, *runID)
	if err != nil {
		return err
	}
	if *tail > 0 {
		logText = tailLogLines(logText, *tail)
	}
	if *jsonOut {
		run, err := coord.Run(ctx, *runID)
		if err != nil {
			return err
		}
		return json.NewEncoder(a.Stdout).Encode(map[string]any{"run": run, "log": logText})
	}
	fmt.Fprint(a.Stdout, logText)
	return nil
}

func (a App) events(ctx context.Context, args []string) error {
	args, jsonAnywhere := extractBoolFlag(args, "json")
	fs := newFlagSet("events", a.Stderr)
	runIDValue, args := popLeadingRunID(args)
	runID := fs.String("id", runIDValue, "run id")
	after := fs.Int("after", 0, "only show events after this sequence")
	limit := fs.Int("limit", 500, "maximum events")
	eventType := fs.String("type", "", "only show events with this type")
	phase := fs.String("phase", "", "only show events with this phase")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *runID == "" && fs.NArg() > 0 {
		*runID = fs.Arg(0)
	}
	if *runID == "" {
		return Exit(2, "usage: crabbox events <run-id>")
	}
	if jsonAnywhere {
		*jsonOut = true
	}
	if *after < 0 {
		return Exit(2, "after must be >= 0")
	}
	if *limit <= 0 {
		return Exit(2, "limit must be positive")
	}
	coord, err := configuredCoordinator()
	if err != nil {
		return err
	}
	if strings.HasPrefix(*runID, "cbx_") {
		if *after != 0 || *limit != 500 || *eventType != "" || *phase != "" {
			return Exit(2, "lease creation events do not support run filters or pagination")
		}
		var response struct {
			Events []CreationEvent `json:"events"`
		}
		if err := coord.do(ctx, "GET", "/v1/leases/"+*runID+"/events", nil, &response); err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(response.Events))
		}
		for _, event := range response.Events {
			fmt.Fprintf(a.Stdout, "%s %s source=%s", event.At, event.Phase, event.Source)
			if event.Step != "" && event.DurationMs != nil {
				var errors int64
				if event.Errors != nil {
					errors = *event.Errors
				}
				fmt.Fprintf(a.Stdout, " step=%s durationMs=%g count=%d errors=%d", event.Step, *event.DurationMs, event.Count, errors)
			}
			fmt.Fprintln(a.Stdout)
		}
		return nil
	}
	eventTypeFilter := strings.TrimSpace(*eventType)
	phaseFilter := strings.TrimSpace(*phase)
	events, err := fetchFilteredRunEvents(ctx, coord, *runID, *after, *limit, eventTypeFilter, phaseFilter)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(a.Stdout).Encode(nonNullJSONCollection(events))
	}
	for _, event := range events {
		text := event.Message
		if text == "" {
			text = strings.TrimSpace(event.Data)
		}
		fmt.Fprintf(a.Stdout, "%04d %-18s phase=%s stream=%s at=%s %s\n",
			event.Seq, event.Type, blank(event.Phase, "-"), blank(event.Stream, "-"), event.CreatedAt, text)
	}
	return nil
}

func (a App) attach(ctx context.Context, args []string) error {
	fs := newFlagSet("attach", a.Stderr)
	runIDValue, args := popLeadingRunID(args)
	runID := fs.String("id", runIDValue, "run id")
	after := fs.Int("after", 0, "resume after this event sequence")
	poll := fs.Duration("poll", time.Second, "poll interval")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *runID == "" && fs.NArg() > 0 {
		*runID = fs.Arg(0)
	}
	if *runID == "" {
		return Exit(2, "usage: crabbox attach <run-id>")
	}
	if *after < 0 {
		return Exit(2, "after must be >= 0")
	}
	if *poll <= 0 {
		return Exit(2, "poll must be positive")
	}
	coord, err := configuredCoordinator()
	if err != nil {
		return err
	}
	replay := attachReplay{after: *after, stdout: a.Stdout, stderr: a.Stderr}
	if err := replay.followRunControlWebSocket(ctx, coord, *runID, *poll); err != nil {
		return err
	}
	for {
		// Sample the run before reading events. The coordinator commits the
		// terminal state and its final event together.
		run, err := coord.Run(ctx, *runID)
		if err != nil {
			return err
		}
		if err := replay.drain(ctx, coord, *runID, run.EventCount); err != nil {
			return err
		}
		if run.State != "running" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(*poll):
		}
	}
}

type attachReplay struct {
	after          int
	stdout, stderr io.Writer
}

func (r *attachReplay) drain(ctx context.Context, coord *CoordinatorClient, runID string, eventCount int) error {
	// Older coordinators can omit the count. Read through the first short page.
	for eventCount == 0 || r.after < eventCount {
		events, err := coord.RunEvents(ctx, runID, r.after, coordinatorControlRunEventLimit)
		if err != nil {
			return err
		}
		before := r.after
		if err := r.writeEvents(events); err != nil {
			return err
		}
		if eventCount == 0 && len(events) < coordinatorControlRunEventLimit {
			return nil
		}
		if r.after == before {
			return fmt.Errorf("attach: replay stalled after event %d", before)
		}
	}
	return nil
}

var errAttachGap = errors.New("attach: missing run event")

func (r *attachReplay) writeEvents(events []CoordinatorRunEvent) error {
	for _, event := range events {
		if event.Seq <= r.after {
			continue
		}
		if event.Seq != r.after+1 {
			return fmt.Errorf("%w: expected %d, got %d", errAttachGap, r.after+1, event.Seq)
		}
		if err := printAttachEvent(r.stdout, r.stderr, event); err != nil {
			return err
		}
		r.after = event.Seq
	}
	return nil
}

func printAttachEvent(stdout, stderr io.Writer, event CoordinatorRunEvent) error {
	stream := event.Stream
	if stream == "" && (event.Type == "stdout" || event.Type == "stderr") {
		stream = event.Type
	}
	out := stderr
	text := outputEventText(event)
	switch stream {
	case "stdout":
		out = stdout
	case "stderr":
	default:
		text = event.Message
		if text == "" {
			text = strings.TrimSpace(event.Data)
		}
		text = fmt.Sprintf("%04d %-18s phase=%s at=%s %s\n",
			event.Seq, event.Type, blank(event.Phase, "-"), event.CreatedAt, text)
	}
	n, err := io.WriteString(out, text)
	if err == nil && n != len(text) {
		return io.ErrShortWrite
	}
	return err
}

func outputEventText(event CoordinatorRunEvent) string {
	if event.Data != "" {
		return event.Data
	}
	return event.Message
}

func popLeadingRunID(args []string) (string, []string) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", args
	}
	return args[0], args[1:]
}

func formatRunExit(code *int) string {
	if code == nil {
		return "-"
	}
	return fmt.Sprint(*code)
}

func formatMs(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return (time.Duration(ms) * time.Millisecond).Round(time.Millisecond).String()
}

func tailLogLines(text string, n int) string {
	if n <= 0 || text == "" {
		return text
	}
	lines := strings.SplitAfter(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) <= n {
		return text
	}
	return strings.Join(lines[len(lines)-n:], "")
}

func fetchFilteredRunEvents(ctx context.Context, coord *CoordinatorClient, runID string, after, limit int, eventType, phase string) ([]CoordinatorRunEvent, error) {
	if eventType == "" && phase == "" {
		return coord.RunEvents(ctx, runID, after, limit)
	}
	const pageSize = 500
	var filtered []CoordinatorRunEvent
	nextAfter := after
	for len(filtered) < limit {
		page, err := coord.RunEvents(ctx, runID, nextAfter, pageSize)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		for _, event := range page {
			if event.Seq > nextAfter {
				nextAfter = event.Seq
			}
			if eventType != "" && event.Type != eventType {
				continue
			}
			if phase != "" && event.Phase != phase {
				continue
			}
			filtered = append(filtered, event)
			if len(filtered) >= limit {
				break
			}
		}
		if len(page) < pageSize {
			break
		}
	}
	if filtered == nil {
		return []CoordinatorRunEvent{}, nil
	}
	return filtered, nil
}
