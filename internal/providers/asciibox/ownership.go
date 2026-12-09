package asciibox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const boxCreationLabel = "ascii_box_created_at"
const boxNoEnvLabel = "ascii_box_no_env"
const boxNoSnapshotsRequestLabel = "ascii_box_requested_no_snapshots"
const boxVisibilityRequestLabel = "ascii_box_requested_visibility"
const boxFromRequestLabel = "ascii_box_requested_from"
const boxEnvironmentRequestLabel = "ascii_box_requested_environment"
const boxDeletionLabel = "ascii_box_deletion_completed"
const boxDeletionBindingDomain = "completed-native-operation/v1\x00"
const boxDeletionOperationLabel = "ascii_box_deletion_operation"
const boxDeletionOperationBindingLabel = "ascii_box_deletion_operation_binding"
const boxDeletionOperationBindingDomain = "accepted-native-operation/v1\x00"
const boxReleaseTimeout = 3 * time.Minute

func asciiBoxOrg() string { return core.Blank(strings.TrimSpace(os.Getenv("BOX_ORG")), "personal") }

func (Provider) ClaimScope(cfg core.Config) string {
	endpoint, err := validateAsciiBoxBaseURL(core.Blank(strings.TrimSpace(cfg.AsciiBox.BaseURL), "https://ascii.dev"))
	if err != nil {
		return ""
	}
	encoded, _ := json.Marshal([]string{endpoint, asciiBoxOrg()})
	return string(encoded)
}

// This is a creation receipt, not a claim that the current disk has no secrets.
func validateBoxNoEnv(cfg core.Config, claim core.LeaseClaim) error {
	switch claim.Labels[boxNoEnvLabel] {
	case "", "false":
		if !cfg.AsciiBox.NoEnv {
			return nil
		}
	case "true":
		if cfg.AsciiBox.NoEnv {
			return nil
		}
	}
	return core.Exit(2, "ascii-box lease %s has incompatible or unknown no-env creation policy; create a new lease (status and stop remain available)", claim.LeaseID)
}

// Requested policy receipts bind reuse. Fresh provider metadata, not these
// labels, confirms explicitly selected privacy settings before SSH access.
func recordBoxPrivacyRequest(labels map[string]string, cfg core.Config) {
	if cfg.AsciiBox.NoSnapshots {
		labels[boxNoSnapshotsRequestLabel] = "true"
	}
	if cfg.AsciiBox.Visibility != "" {
		labels[boxVisibilityRequestLabel] = cfg.AsciiBox.Visibility
	}
	if cfg.AsciiBox.From != "" {
		labels[boxFromRequestLabel] = cfg.AsciiBox.From
	}
	if cfg.AsciiBox.Environment != "" {
		labels[boxEnvironmentRequestLabel] = cfg.AsciiBox.Environment
	}
}

func validateBoxCreationPolicy(cfg core.Config, claim core.LeaseClaim) error {
	if err := validateBoxNoEnv(cfg, claim); err != nil {
		return err
	}
	noSnapshots := ""
	if cfg.AsciiBox.NoSnapshots {
		noSnapshots = "true"
	}
	if claim.Labels[boxNoSnapshotsRequestLabel] != noSnapshots || claim.Labels[boxVisibilityRequestLabel] != cfg.AsciiBox.Visibility {
		return core.Exit(2, "ascii-box lease %s has incompatible or unknown privacy creation policy; create a new lease (status and stop remain available)", claim.LeaseID)
	}
	if claim.Labels[boxFromRequestLabel] != cfg.AsciiBox.From || claim.Labels[boxEnvironmentRequestLabel] != cfg.AsciiBox.Environment {
		return core.Exit(2, "ascii-box lease %s was created from a different snapshot or environment; create a new lease (status and stop remain available)", claim.LeaseID)
	}
	return nil
}

func validateBoxSource(cfg core.Config) error {
	for _, field := range []struct{ name, value string }{{"from", cfg.AsciiBox.From}, {"environment", cfg.AsciiBox.Environment}} {
		if field.value != "" && (strings.TrimSpace(field.value) != field.value || strings.HasPrefix(field.value, "-")) {
			return core.Exit(2, "ascii-box %s must be a snapshot or environment name without surrounding spaces or a leading dash", field.name)
		}
	}
	if cfg.AsciiBox.Environment != "" && cfg.AsciiBox.NoEnv {
		return core.Exit(2, "ascii-box environment and noEnv cannot be combined")
	}
	return nil
}

func validateBoxVisibility(visibility string) error {
	switch visibility {
	case "", "private", "shared":
		return nil
	default:
		return core.Exit(2, "ascii-box visibility must be private or shared, or empty for the organization default")
	}
}

func validateBoxPrivacy(cfg core.Config, box boxData) error {
	if cfg.AsciiBox.NoSnapshots && (box.Snapshots == nil || *box.Snapshots) {
		return core.Exit(2, "ascii-box %s did not confirm snapshots disabled; refusing SSH access", box.ID)
	}
	if cfg.AsciiBox.Visibility != "" && box.Visibility != cfg.AsciiBox.Visibility {
		return core.Exit(2, "ascii-box %s did not confirm requested visibility %s; refusing SSH access", box.ID, cfg.AsciiBox.Visibility)
	}
	if cfg.AsciiBox.Environment != "" && box.Environment != "" && box.Environment != cfg.AsciiBox.Environment {
		return core.Exit(2, "ascii-box %s reports environment %s, not the requested %s; refusing SSH access", box.ID, box.Environment, cfg.AsciiBox.Environment)
	}
	return nil
}

func boxCreationTime(box boxData) string {
	value, ok := box.CreatedAt.(string)
	if !ok {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return ""
	}
	return parsed.UTC().Format(time.RFC3339Nano)
}

func concreteBoxID(id string) bool {
	if !strings.HasPrefix(id, "bx_") || len(id) <= 3 {
		return false
	}
	for _, r := range id[3:] {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func boxCreationTimeMatches(box boxData, expected string) bool {
	created, err := time.Parse(time.RFC3339Nano, boxCreationTime(box))
	if err != nil {
		return false
	}
	witness, err := time.Parse(time.RFC3339Nano, expected)
	// Boat's create/read clocks differ. A random Box ID reused within five
	// seconds is not a realistic reuse scenario; larger age changes still conflict.
	return err == nil && created.Sub(witness).Abs() <= 5*time.Second
}

func validateBoxIdentity(actual, expected boxData) error {
	if !concreteBoxID(expected.ID) || actual.ID != expected.ID || !expected.allowIDOnlyRelease && !boxCreationTimeMatches(actual, core.Blank(expected.claimCreatedAt, boxCreationTime(expected))) {
		return core.Exit(2, "ascii-box %q identity is missing or changed; retaining resource and claim", expected.ID)
	}
	return nil
}

func boxClaimBinding(cfg core.Config, claim core.LeaseClaim) (shared.ClaimBinding, error) {
	scope := (Provider{}).ClaimScope(cfg)
	if !core.IsCanonicalLeaseID(claim.LeaseID) || claim.Slug == "" || !concreteBoxID(claim.CloudID) || claim.Revision == "" || claim.Labels[boxCreationLabel] == "" || scope == "" {
		return shared.ClaimBinding{}, core.Exit(2, "ascii-box lease %q requires an exact local ownership claim; legacy and unclaimed resources are retained", claim.LeaseID)
	}
	want := shared.ClaimBinding{Provider: providerName, ProviderScope: scope, ExactProviderScope: true,
		LeaseID: claim.LeaseID, Slug: claim.Slug, CloudID: claim.CloudID,
		RequiredLabels: map[string]string{"box_id": claim.CloudID, "ascii_box_scope": scope, boxCreationLabel: claim.Labels[boxCreationLabel]},
	}
	if err := shared.ValidateClaimBinding(claim, want); err != nil {
		return want, core.Exit(2, "ascii-box ownership mismatch: %v", err)
	}
	if boxCreationTime(boxFromClaim(claim)) == "" {
		return want, core.Exit(2, "ascii-box claim creation identity is invalid")
	}
	if recorded, ok := claim.Labels[boxDeletionLabel]; ok && recorded != boxDeletionBinding(claim) {
		return want, core.Exit(2, "ascii-box completed deletion witness does not match its claim; retaining claim")
	}
	if _, err := boxDeletionOperationFromClaim(claim); err != nil {
		return want, err
	}
	return want, nil
}

func boxFromClaim(claim core.LeaseClaim) boxData {
	operationID, _ := boxDeletionOperationFromClaim(claim)
	return boxData{
		ID: claim.CloudID, CreatedAt: claim.Labels[boxCreationLabel],
		deletionCompleted:   claim.Labels[boxDeletionLabel] == boxDeletionBinding(claim),
		deletionOperationID: operationID,
	}
}

func boxDeletionBinding(claim core.LeaseClaim) string {
	// Earlier unreleased witnesses proved only native request acceptance.
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte(boxDeletionBindingDomain), boxDeletionClaimBytes(claim)...)))
}

func boxDeletionOperationBinding(claim core.LeaseClaim, operationID string) string {
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte(boxDeletionOperationBindingDomain+operationID+"\x00"), boxDeletionClaimBytes(claim)...)))
}

func boxDeletionClaimBytes(claim core.LeaseClaim) []byte {
	// The durable claim transaction refreshes these two fields when recording
	// deletion evidence. All ownership, scope, and other claim content stays bound.
	claim.Revision = ""
	claim.LastUsedAt = ""
	claim.Labels = shared.CloneLabels(claim.Labels)
	delete(claim.Labels, boxDeletionLabel)
	delete(claim.Labels, boxDeletionOperationLabel)
	delete(claim.Labels, boxDeletionOperationBindingLabel)
	encoded, _ := json.Marshal(claim)
	return encoded
}

func boxDeletionOperationFromClaim(claim core.LeaseClaim) (string, error) {
	operationID, hasID := claim.Labels[boxDeletionOperationLabel]
	binding, hasBinding := claim.Labels[boxDeletionOperationBindingLabel]
	if !hasID && !hasBinding {
		return "", nil
	}
	if !hasID || !hasBinding || !boxDeletionIDRE.MatchString(operationID) || binding != boxDeletionOperationBinding(claim, operationID) {
		return "", core.Exit(2, "ascii-box deletion operation reference does not match its claim; retaining claim")
	}
	return operationID, nil
}

func resolveOwnedBox(cfg core.Config, identifier string) (core.LeaseClaim, error) {
	id := strings.TrimSpace(identifier)
	if id == "" {
		return core.LeaseClaim{}, core.Exit(2, "ascii-box requires a lease ID, slug, or concrete Box ID")
	}
	if core.IsCanonicalLeaseID(id) {
		claim, exists, err := core.ReadLeaseClaimWithPresence(id)
		if err != nil {
			return core.LeaseClaim{}, err
		}
		if !exists {
			return core.LeaseClaim{}, core.Exit(2, "ascii-box %q has no exact local ownership claim", id)
		}
		_, err = boxClaimBinding(cfg, claim)
		return claim, err
	}
	claims, err := core.ListLeaseClaims()
	if err != nil {
		return core.LeaseClaim{}, err
	}
	var matches []core.LeaseClaim
	for _, claim := range claims {
		if claim.Provider == providerName && (id == claim.Slug || id == claim.CloudID) {
			matches = append(matches, claim)
		}
	}
	if len(matches) != 1 {
		return core.LeaseClaim{}, core.Exit(2, "ascii-box %q requires one unambiguous exact local ownership claim (found %d)", id, len(matches))
	}
	_, err = boxClaimBinding(cfg, matches[0])
	return matches[0], err
}

func publishBoxClaim(cfg core.Config, leaseID, slug, repoRoot string, box boxData, keep bool) (core.LeaseClaim, error) {
	var published core.LeaseClaim
	err := core.WithDurableLeaseClaimLock(leaseID, func(claim *core.LeaseClaim, exists bool, persist func() error) error {
		if exists {
			return core.Exit(2, "ascii-box lease %s acquired a claim during creation; retaining resource", leaseID)
		}
		at := time.Now().UTC()
		now := at.Format(time.RFC3339)
		server := seedBoxLeaseServer(cfg, box, leaseID, slug, keep, at)
		*claim = core.LeaseClaim{LeaseID: leaseID, Slug: slug, Provider: providerName, ProviderScope: (Provider{}).ClaimScope(cfg),
			CloudID: box.ID, RepoRoot: repoRoot, ClaimedAt: now, LastUsedAt: now,
			IdleTimeoutSeconds: int(cfg.IdleTimeout.Seconds()), Labels: server.Labels}
		if err := persist(); err != nil {
			return err
		}
		published = *claim
		return nil
	})
	return published, err
}

// Generic SSH refreshes may update connection details, never ownership identity.
func (Provider) PrepareLeaseClaimEndpoint(existing core.LeaseClaim, provider, slug string, server core.Server, _ bool) (core.Server, error) {
	if provider != providerName || existing.Provider != providerName || slug != existing.Slug || server.CloudID != existing.CloudID ||
		server.Labels["lease"] != existing.LeaseID || server.Labels["slug"] != existing.Slug {
		return core.Server{}, core.Exit(2, "refusing to retarget ascii-box lease %s", existing.LeaseID)
	}
	labels := shared.CloneLabels(server.Labels)
	for _, key := range []string{"provider", "box_id", "ascii_box_scope", boxCreationLabel, boxNoEnvLabel, boxNoSnapshotsRequestLabel, boxVisibilityRequestLabel, boxFromRequestLabel, boxEnvironmentRequestLabel, boxDeletionLabel, boxDeletionOperationLabel, boxDeletionOperationBindingLabel} {
		original := existing.Labels[key]
		if original != "" && labels[key] != "" && labels[key] != original {
			return core.Server{}, core.Exit(2, "ascii-box lease %s changed %s", existing.LeaseID, key)
		}
		if original == "" {
			delete(labels, key)
		} else {
			labels[key] = original
		}
	}
	server.Labels = labels
	return server, nil
}

func (b *backend) ReleaseLeaseConnectionCleanupSafe() bool { return false }

func releaseClaimedBox(ctx context.Context, client api, claim core.LeaseClaim, beforeRelease func(boxData)) error {
	_, err := releaseClaimedBoxWithOutcome(ctx, client, claim, beforeRelease)
	return err
}

func releaseClaimedBoxWithOutcome(ctx context.Context, client api, claim core.LeaseClaim, beforeRelease func(boxData)) (core.ReleaseLeaseOutcome, error) {
	forgotten, err := core.ForgetAbsentLeaseClaim(ctx, boxAbsenceVerifier(client), claim)
	if err != nil || forgotten {
		return core.ReleaseLeaseOutcome{Terminal: forgotten, ForgottenLocally: forgotten}, err
	}
	if err := ctx.Err(); err != nil {
		return core.ReleaseLeaseOutcome{}, err
	}
	nativeCompleted := false
	_, _, _, err = core.ResolveLeaseClaimAfterActionIfUnchanged(claim.LeaseID, claim, func() error {
		return releaseExactBox(ctx, client, boxFromClaim(claim), beforeRelease, func(operation boxDeletionOperation) {
			nativeCompleted = operation.Status == "completed"
		})
	}, func(releaseErr error) (map[string]string, bool) {
		if nativeCompleted || releaseErr == nil {
			labels := shared.CloneLabels(claim.Labels)
			labels[boxDeletionLabel] = boxDeletionBinding(claim)
			return labels, releaseErr == nil
		}
		var incomplete *boxDeletionIncompleteError
		if !errors.As(releaseErr, &incomplete) || incomplete == nil || validateBoxDeletionOperation(incomplete.operation, claim.CloudID, "") != nil {
			return nil, false
		}
		existingOperation, err := boxDeletionOperationFromClaim(claim)
		if err != nil || existingOperation != "" && existingOperation != incomplete.operation.ID {
			return nil, false
		}
		labels := shared.CloneLabels(claim.Labels)
		delete(labels, boxDeletionLabel)
		labels[boxDeletionOperationLabel] = incomplete.operation.ID
		labels[boxDeletionOperationBindingLabel] = boxDeletionOperationBinding(claim, incomplete.operation.ID)
		return labels, false
	})
	return core.ReleaseLeaseOutcome{Terminal: err == nil}, err
}

func releaseExactBox(ctx context.Context, client api, expected boxData, beforeRelease func(boxData), onDeletionObserved func(boxDeletionOperation)) error {
	fresh, err := exactBoxForRelease(ctx, client, expected)
	if err != nil {
		return err
	}
	if err := validateBoxIdentity(fresh, expected); err != nil {
		return err
	}
	validate := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fresh, err := client.GetBox(ctx, expected.ID)
		if err != nil {
			return fmt.Errorf("ascii-box ownership lookup; retaining claim: %w", err)
		}
		return validateBoxIdentity(fresh, expected)
	}
	if err := validate(ctx); err != nil {
		return err
	}
	if beforeRelease != nil {
		fresh, err := client.GetBox(ctx, expected.ID)
		if err != nil {
			return err
		}
		if err := validateBoxIdentity(fresh, expected); err != nil {
			return err
		}
		beforeRelease(fresh)
	}
	operation, err := client.ReleaseBox(ctx, expected.ID, validate)
	if err == nil && onDeletionObserved != nil {
		onDeletionObserved(operation)
	}
	if err != nil {
		var missing *boxNotFoundError
		if errors.As(err, &missing) && missing.id == expected.ID {
			// A snapshot-disabled sandbox can disappear during native stop.
			absent, absenceErr := boxAbsentAfterDeletion(ctx, client, expected)
			if absenceErr != nil {
				return errors.Join(err, fmt.Errorf("ascii-box cleanup confirmation: %w", absenceErr))
			}
			if absent {
				return nil
			}
		}
		return err
	}
	// Re-attest both absence witnesses inside the release fence.
	err = waitForBoxAbsence(ctx, client, expected)
	if err != nil && operation.Status != "completed" {
		return &boxDeletionIncompleteError{operation: operation, err: err}
	}
	return err
}

func waitForBoxAbsence(ctx context.Context, client api, expected boxData) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("ascii-box cleanup phase=inventory-confirmation; retaining claim: %w", err)
		}
		absent, err := boxAbsentAfterDeletion(ctx, client, expected)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("ascii-box cleanup phase=inventory-confirmation; retaining claim: %w", ctxErr)
		}
		if err != nil {
			return fmt.Errorf("ascii-box cleanup phase=inventory-confirmation; retaining claim: %w", err)
		}
		if absent {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("ascii-box cleanup phase=inventory-confirmation; retaining claim: %w", ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func exactBoxForRelease(ctx context.Context, client api, expected boxData) (boxData, error) {
	if err := ctx.Err(); err != nil {
		return boxData{}, err
	}
	fresh, err := client.GetBox(ctx, expected.ID)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return boxData{}, fmt.Errorf("ascii-box cleanup phase=ownership-check; retaining claim: %w", ctxErr)
	}
	if err == nil {
		if err := validateBoxIdentity(fresh, expected); err != nil {
			return boxData{}, err
		}
		if expected.deletionOperationID != "" {
			operation, operationErr := client.GetDeletionOperation(ctx, expected.ID, expected.deletionOperationID)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return boxData{}, fmt.Errorf("ascii-box cleanup phase=deletion-operation; retaining claim: %w", ctxErr)
			}
			if operationErr != nil {
				return boxData{}, fmt.Errorf("ascii-box cleanup phase=deletion-operation lookup; retaining claim: %w", operationErr)
			}
			if err := validateBoxDeletionOperation(operation, expected.ID, expected.deletionOperationID); err != nil {
				return boxData{}, err
			}
			if operation.Status != "completed" {
				return boxData{}, core.Exit(2, "ascii-box cleanup phase=deletion-operation operation=%s last_observed_status=%s; retaining claim", operation.ID, operation.Status)
			}
			// Recheck the recorded operation inside the release fence; a reference
			// or an earlier resolution read is not completion authority.
			expected.deletionCompleted = true
		}
		if expected.deletionCompleted {
			return boxData{}, core.Exit(2, "ascii-box %s is still observable after recorded deletion completion; retaining claim", expected.ID)
		}
		fresh.allowIDOnlyRelease = expected.allowIDOnlyRelease
		fresh.claimCreatedAt = expected.claimCreatedAt
		return fresh, nil
	}
	return boxData{}, fmt.Errorf("ascii-box ownership lookup; retaining claim: %w", err)
}
