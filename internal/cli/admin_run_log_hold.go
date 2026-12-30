package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
)

type adminRunLogHoldCmd struct {
	RunID string `arg:"" name:"run-id" help:"Exact coordinator run ID."`
	Apply bool   `help:"Place the hold."`
	JSON  bool   `name:"json" help:"Print JSON."`
}

func (cmd *adminRunLogHoldCmd) Run(ctx context.Context, app App) error {
	if !regexp.MustCompile(`^run_([a-f0-9]{12}|[a-f0-9]{32})$`).MatchString(cmd.RunID) {
		return Exit(2, "expected an exact coordinator run ID")
	}
	coord, err := configuredAdminCoordinator()
	if err != nil {
		return err
	}
	path := "/v1/admin/runs/" + cmd.RunID + "/log-hold"
	var result struct {
		RunID  string `json:"runID"`
		Held   *bool  `json:"held"`
		Status string `json:"status"`
	}
	if cmd.Apply {
		err = coord.doControl(ctx, http.MethodPut, path, nil, &result)
	} else {
		err = coord.doRead(ctx, path, &result)
	}
	if err != nil {
		return err
	}
	if result.RunID != cmd.RunID || result.Held == nil {
		return Exit(1, "coordinator returned an invalid log hold response")
	}
	switch result.Status {
	case "retained":
	case "running", "empty", "retention", "storage_pressure":
		if *result.Held {
			return Exit(1, "coordinator returned a held log with unavailable status")
		}
	default:
		return Exit(1, "coordinator returned an unknown log hold status")
	}
	if cmd.Apply && !*result.Held {
		return Exit(1, "coordinator did not confirm the log hold")
	}
	if cmd.JSON {
		return json.NewEncoder(app.Stdout).Encode(result)
	}
	_, err = fmt.Fprintf(app.Stdout, "%s status=%s held=%t\n", result.RunID, result.Status, *result.Held)
	return err
}
