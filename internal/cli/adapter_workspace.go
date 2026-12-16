package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

type coordinatorAdapterReleaseBinding struct {
	AdapterID      string `json:"adapterID"`
	WorkspaceID    string `json:"workspaceID"`
	RegistrationID string `json:"registrationID"`
}

type adapterWorkspaceReleaseResult struct {
	AdapterID   string `json:"adapterID"`
	WorkspaceID string `json:"workspaceID"`
	LeaseID     string `json:"leaseID"`
	Status      string `json:"status"`
}

func (a App) adapterWorkspace(ctx context.Context, verb string, args []string) error {
	fs := newFlagSet("adapter workspace "+verb, a.Stderr)
	adapterID := fs.String("adapter", "", "coordinator adapter ID")
	workspaceID := fs.String("id", "", "stable workspace ID")
	var input controllerWorkspaceRequest
	if verb == "create" {
		fs.StringVar(&input.Runtime, "runtime", "", "runtime requested from the adapter")
		fs.IntVar(&input.TTLSeconds, "ttl-seconds", 0, "workspace lifetime in seconds")
		fs.IntVar(&input.IdleTimeoutSeconds, "idle-timeout-seconds", 0, "workspace idle timeout in seconds")
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 || !validControllerWorkspaceID(*adapterID) || !validControllerWorkspaceID(*workspaceID) {
		return Exit(2, "supply --adapter and --id as lowercase DNS-style names of at most 63 characters")
	}
	if input.TTLSeconds < 0 || input.IdleTimeoutSeconds < 0 {
		return Exit(2, "workspace timeouts must be nonnegative")
	}
	coord, err := configuredCoordinatorForAdapterCommand("adapter workspace")
	if err != nil {
		return err
	}
	identity, err := coord.Whoami(ctx)
	if err != nil {
		return err
	}
	if identity.Auth != "github" {
		return Exit(2, "adapter workspace requires a signed GitHub session; run crabbox login first")
	}
	input.ID = *workspaceID
	output := json.NewEncoder(a.Stdout)
	switch verb {
	case "create":
		workspace, err := coord.createAdapterWorkspace(ctx, *adapterID, input)
		if err != nil {
			return fmt.Errorf("workspace creation was not confirmed; inspect %q with adapter workspace status before retrying: %w", input.ID, err)
		}
		return output.Encode(workspace)
	case "status":
		workspace, err := coord.adapterWorkspaceStatus(ctx, *adapterID, input.ID)
		if err != nil {
			return err
		}
		return output.Encode(workspace)
	case "release":
		result, err := coord.releaseAdapterWorkspace(ctx, *adapterID, input.ID)
		if err != nil {
			return err
		}
		return output.Encode(result)
	default:
		return Exit(2, "unknown adapter workspace operation")
	}
}

func adapterWorkspacePath(adapterID, workspaceID string) (string, error) {
	if !validControllerWorkspaceID(adapterID) || !validControllerWorkspaceID(workspaceID) {
		return "", Exit(2, "invalid adapter or workspace ID")
	}
	return "/v1/adapters/" + url.PathEscape(adapterID) + "/proxy/v1/workspaces", nil
}

func (c *CoordinatorClient) createAdapterWorkspace(ctx context.Context, adapterID string, input controllerWorkspaceRequest) (controllerWorkspaceResponse, error) {
	var result controllerWorkspaceResponse
	path, err := adapterWorkspacePath(adapterID, input.ID)
	if err != nil {
		return result, err
	}
	err = c.doWithHeaders(ctx, http.MethodPost, path, input, &result, http.Header{"Idempotency-Key": []string{input.ID}})
	return exactAdapterWorkspace(result, input.ID, err)
}

func (c *CoordinatorClient) adapterWorkspaceStatus(ctx context.Context, adapterID, workspaceID string) (controllerWorkspaceResponse, error) {
	var result controllerWorkspaceResponse
	path, err := adapterWorkspacePath(adapterID, workspaceID)
	if err != nil {
		return result, err
	}
	err = c.doRead(ctx, path+"/"+url.PathEscape(workspaceID), &result)
	return exactAdapterWorkspace(result, workspaceID, err)
}

func exactAdapterWorkspace(result controllerWorkspaceResponse, id string, err error) (controllerWorkspaceResponse, error) {
	if err != nil {
		return controllerWorkspaceResponse{}, err
	}
	if result.ID != id || result.Status == "" {
		return controllerWorkspaceResponse{}, fmt.Errorf("coordinator returned a mismatched workspace identity or missing state")
	}
	return result, nil
}

func (c *CoordinatorClient) releaseAdapterWorkspace(ctx context.Context, adapterID, workspaceID string) (adapterWorkspaceReleaseResult, error) {
	result := adapterWorkspaceReleaseResult{AdapterID: adapterID, WorkspaceID: workspaceID}
	workspace, err := c.adapterWorkspaceStatus(ctx, adapterID, workspaceID)
	if err != nil {
		return result, err
	}
	provider, err := canonicalCoordinatorMutationProvider(workspace.Provider)
	if err != nil || provider == "" || provider != workspace.Provider ||
		!IsCanonicalLeaseID(workspace.LeaseID) || workspace.ProviderResourceID == "" {
		return result, fmt.Errorf("workspace %q has no confirmed registered lease to release; inspect its status", workspaceID)
	}
	result.LeaseID = workspace.LeaseID
	lease, err := c.GetLease(ctx, workspace.LeaseID)
	if err != nil {
		return result, err
	}
	binding := coordinatorAdapterReleaseBinding{AdapterID: adapterID, WorkspaceID: workspaceID, RegistrationID: lease.RuntimeRegistrationID}
	if !validControllerWorkspaceID(binding.RegistrationID) || !adapterWorkspaceLeaseMatches(lease, workspace, binding) {
		return result, fmt.Errorf("registered lease no longer matches workspace %q", workspaceID)
	}
	if lease.RuntimeAdapterDeleteRequestedAt != "" {
		result.Status = "release-pending"
		return result, nil
	}
	if adapterWorkspaceLeaseEnded(lease) {
		// The adapter publishes expired only after cleanup settles.
		if workspace.Status != "stopped" && workspace.Status != "expired" {
			return result, fmt.Errorf("lease %q has ended, but the adapter has not confirmed workspace cleanup", lease.ID)
		}
		result.Status = lease.State
		return result, nil
	}
	receipt, err := c.releaseLeaseForProvider(ctx, lease.ID, true, provider, &binding)
	if err != nil {
		return result, err
	}
	if !adapterWorkspaceLeaseMatches(receipt.Lease, workspace, binding) {
		return result, fmt.Errorf("release response did not confirm the exact workspace registration; inspect its status")
	}
	switch {
	case receipt.Status == "deleted" && adapterWorkspaceLeaseEnded(receipt.Lease) &&
		receipt.Lease.RuntimeAdapterDeleteRequestedAt == "":
		result.Status = receipt.Lease.State
	case receipt.Status == "deleting":
		result.Status = "release-pending"
	default:
		return result, fmt.Errorf("coordinator did not confirm release or pending deletion; inspect workspace status")
	}
	return result, nil
}

func adapterWorkspaceLeaseMatches(lease CoordinatorLease, workspace controllerWorkspaceResponse, binding coordinatorAdapterReleaseBinding) bool {
	return lease.ID == workspace.LeaseID &&
		lease.Provider == workspace.Provider &&
		lease.CloudID == workspace.ProviderResourceID &&
		lease.Lifecycle == "registered" &&
		lease.RuntimeAdapterID == binding.AdapterID &&
		lease.RuntimeWorkspaceID == binding.WorkspaceID &&
		lease.RuntimeRegistrationID == binding.RegistrationID
}

func adapterWorkspaceLeaseEnded(lease CoordinatorLease) bool {
	return lease.State == "released" || lease.State == "expired"
}
