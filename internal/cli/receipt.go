package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func (a App) receipt(ctx context.Context, args []string) error {
	fs := newFlagSet("receipt", a.Stderr)
	runIDValue, args := popLeadingRunID(args)
	runID := fs.String("id", runIDValue, "run id")
	recoverPath := fs.String("recover", "", "submit an original pending signed finish file without rerunning work")
	signatureOnly := fs.Bool("signature-only", false, "verify the signed run binding without reading retained workload output")
	expectedFinish := fs.String("expected-finish-sha256", "", "required sha256 of the original finish request for recovery")
	expectedSigner := fs.String("expected-signer", "", "required sha256 signer fingerprint")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *runID == "" && fs.NArg() > 0 {
		*runID = fs.Arg(0)
	}
	if *runID == "" {
		return Exit(2, "usage: crabbox receipt <run-id>")
	}
	if signer := strings.TrimSpace(*expectedSigner); signer != "" && !validSHA256Digest(signer) {
		return Exit(2, "--expected-signer must be a sha256 fingerprint")
	}
	coord, err := configuredCoordinator()
	if err != nil {
		return err
	}
	var receipt terminalRunReceipt
	if *recoverPath != "" {
		if *signatureOnly {
			return Exit(2, "--signature-only cannot be combined with --recover")
		}
		receipt, err = recoverPendingRunFinish(ctx, coord, *runID, *recoverPath, *expectedSigner, *expectedFinish)
	} else {
		if *expectedFinish != "" {
			return Exit(2, "--expected-finish-sha256 requires --recover")
		}
		receipt, err = readRunReceipt(ctx, coord, *runID, *expectedSigner, !*signatureOnly)
	}
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(a.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(receipt); err != nil {
		return fmt.Errorf("encode receipt: %w", err)
	}
	return nil
}

func readRunReceipt(ctx context.Context, coord *CoordinatorClient, runID, expectedSigner string, verifyLog bool) (terminalRunReceipt, error) {
	return readTerminalReceipt(ctx, coord, runID, expectedSigner, verifyLog, nil, pendingFinishBody{})
}

func readTerminalReceipt(ctx context.Context, coord *CoordinatorClient, runID, expectedSigner string, verifyLog bool, original *terminalRunReceipt, originalBody pendingFinishBody) (terminalRunReceipt, error) {
	var empty terminalRunReceipt
	run, err := coord.runForReceipt(ctx, runID, original)
	if err != nil {
		return empty, err
	}
	if run.ExitCode == nil || strings.TrimSpace(run.EndedAt) == "" {
		return empty, Exit(4, "run %s has no committed terminal evidence", runID)
	}
	receipt, heldOriginal, err := coord.readRunReceipt(ctx, runID, original)
	if err != nil {
		if coordinatorResponseErrorCode(err, http.StatusGone) == "legacy_receipt_withheld" {
			return empty, Exit(4, "run %s has a verified v2 receipt whose original command text is withheld; verify the caller-held receipt or recover the original pending finish", runID)
		}
		if isCoordinatorNotFoundError(err) {
			return empty, Exit(4, "run %s has no committed terminal receipt; execution remains ambiguous", runID)
		}
		return empty, err
	}
	if run.ID != runID {
		return empty, Exit(1, "run identity mismatch")
	}
	truncated := run.LogTruncated
	var fullDigest, retainedDigest string
	if verifyLog {
		var logText string
		if heldOriginal {
			logText = strings.Join(originalBody.LogChunks, "")
			truncated = originalBody.LogTruncated
		} else {
			if run.LogEvicted != "" {
				return empty, Exit(4, "retained log unavailable; use --signature-only to verify the signed record")
			}
			logText, err = coord.RunLogs(ctx, runID)
			if err != nil {
				return empty, err
			}
		}
		retainedDigest = sha256Digest([]byte(logText))
		if !truncated {
			fullDigest = retainedDigest
		}
	}
	startedAt, err := time.Parse(time.RFC3339Nano, run.StartedAt)
	if err != nil {
		return empty, Exit(2, "run %s has invalid startedAt", runID)
	}
	endedAt, err := time.Parse(time.RFC3339Nano, run.EndedAt)
	if err != nil {
		return empty, Exit(2, "run %s has invalid endedAt", runID)
	}
	if err := verifyTerminalRunReceipt(receipt, terminalRunReceiptInput{
		Provider: run.Provider,
		LeaseID:  run.LeaseID,
		Slug:     run.Slug,
		RunID:    run.ID,
		Command:  run.Command, CommandSHA256: run.CommandSHA256,
		ExitCode:          *run.ExitCode,
		SyncMs:            run.SyncMs,
		CommandMs:         run.CommandMs,
		StartedAt:         startedAt,
		EndedAt:           endedAt,
		LogSHA256:         fullDigest,
		RetainedLogSHA256: retainedDigest,
		LogTruncated:      truncated,
	}); err != nil {
		return empty, Exit(1, "receipt verification failed for %s: %v", runID, err)
	}
	if signer := strings.TrimSpace(expectedSigner); signer != "" && receipt.Signer != signer {
		return empty, Exit(1, "receipt signer mismatch for %s: got %s want %s", runID, receipt.Signer, signer)
	}
	return receipt, nil
}
