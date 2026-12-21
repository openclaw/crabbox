package cli

import (
	"bytes"
	"context"

	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Body is base64-encoded by encoding/json so the original HTTP bytes survive
// envelope encoding, storage and import unchanged. Authentication headers and
// signing keys are never included; retained task output may still be sensitive.
type pendingRunFinish struct {
	SchemaVersion int    `json:"schema_version"`
	Coordinator   string `json:"coordinator"`
	RunID         string `json:"run_id"`
	Owner         string `json:"owner"`
	Org           string `json:"org"`
	Body          []byte `json:"body"`
	BodySHA256    string `json:"body_sha256"`
}

// JSON escaping and the outer base64 can expand the retained log. Keep imports
// bounded without truncating, normalizing or rebuilding signed evidence.
const maxPendingRunFinishBytes = 16*maxRunLogBytes + 1<<20

type pendingFinishBody struct {
	ExitCode       int             `json:"exitCode"`
	SyncMs         int64           `json:"syncMs"`
	CommandMs      int64           `json:"commandMs"`
	Log            string          `json:"log"`
	LogChunks      []string        `json:"logChunks"`
	LogTruncated   bool            `json:"logTruncated"`
	Results        json.RawMessage `json:"results"`
	Telemetry      json.RawMessage `json:"telemetry,omitempty"`
	CommandStatus  *int            `json:"commandStatus,omitempty"`
	CleanupFailure string          `json:"cleanupFailure,omitempty"`
	BlockedStage   string          `json:"blockedStage,omitempty"`
	RetryLikely    string          `json:"retryLikely,omitempty"`
	Receipt        json.RawMessage `json:"receipt"`
}

func decodePendingFinishJSON(data []byte, out any) error {
	if len(data) == 0 || len(data) > maxPendingRunFinishBytes || !utf8.Valid(data) {
		return fmt.Errorf("invalid pending finish size or encoding")
	}
	duplicate, err := JSONHasDuplicateKeys(json.NewDecoder(bytes.NewReader(data)))
	if err != nil {
		return err
	}
	if duplicate {
		return errDuplicateReceiptKey
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	return requireJSONEOF(dec)
}

func validatePendingRunFinish(p pendingRunFinish) (pendingFinishBody, terminalRunReceipt, error) {
	var body pendingFinishBody
	var receipt terminalRunReceipt
	u, err := url.Parse(p.Coordinator)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimRight(p.Coordinator, "/") != p.Coordinator {
		return body, receipt, fmt.Errorf("invalid original coordinator route")
	}
	if p.SchemaVersion != 1 || p.RunID == "" || p.BodySHA256 != sha256Digest(p.Body) {
		return body, receipt, fmt.Errorf("invalid pending finish identity or request digest")
	}
	if err := decodePendingFinishJSON(p.Body, &body); err != nil {
		return body, receipt, err
	}
	receipt, err = decodeTerminalRunReceipt(body.Receipt)
	if err != nil {
		return body, receipt, err
	}
	log := strings.Join(body.LogChunks, "")
	if len(log) > maxRunLogBytes || !utf8.ValidString(log) || body.Log != runLogFallbackPreview(log) {
		return body, receipt, fmt.Errorf("pending finish retained log is inconsistent")
	}
	if receipt.RunID != p.RunID || receipt.ExitCode != body.ExitCode || receipt.SyncMs != body.SyncMs || receipt.CommandMs != body.CommandMs || receipt.LogTruncated != body.LogTruncated || receipt.RetainedLogSHA256 != sha256Digest([]byte(log)) || (!body.LogTruncated && receipt.LogSHA256 != receipt.RetainedLogSHA256) {
		return body, receipt, fmt.Errorf("pending finish signed payload binding mismatch")
	}
	return body, receipt, nil
}

func pendingRunFinishPath(p pendingRunFinish) (string, error) {
	state, err := CrabboxStateDir()
	if err != nil {
		return "", err
	}
	// Neither the run identifier nor the coordinator can introduce a filesystem path.
	name := strings.TrimPrefix(sha256Digest([]byte(p.Coordinator+"\x00"+p.RunID)), "sha256:") + ".json"
	return filepath.Join(state, "pending-finishes", name), nil
}

// Each outbox item is one immutable request. Expire the complete request
// at the earliest deadline of any included evidence; never edit signed bytes.
func pendingFinishDeadline(body pendingFinishBody, receipt terminalRunReceipt) time.Time {
	ended, _ := time.Parse(time.RFC3339Nano, receipt.EndedAt)
	age := localHistoryMaxAge
	if len(body.Telemetry) > 0 && string(body.Telemetry) != "null" {
		age = 24 * time.Hour
		if receipt.ExitCode != 0 {
			age = 7 * 24 * time.Hour
		}
	}
	return ended.Add(age)
}

func reusablePendingRunFinish(p pendingRunFinish, now time.Time) (pendingFinishBody, terminalRunReceipt, error) {
	body, r, err := validatePendingRunFinish(p)
	if err != nil {
		return body, r, err
	}
	if r.SchemaVersion == 2 {
		return body, r, nil
	}
	if !now.Before(pendingFinishDeadline(body, r)) {
		return body, r, fmt.Errorf("pending finish has expired")
	}
	return body, r, nil
}

// Bound memory, expensive payload reads and mutations separately. The cursor
// is a filename, so an interrupted pass can revisit entries without skipping a
// replacement. Never inspect arbitrary paths or publish capsule contents.
func prunePendingFinishes() (int, error) {
	state, err := CrabboxStateDir()
	if err != nil {
		return 0, err
	}
	path := filepath.Join(state, "pending-finishes")
	if _, err = os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	boundary, err := crabboxStateRootDir()
	if err != nil {
		return 0, err
	}
	if err = ensurePrivateDirectoryDurableWithSync(path, boundary, syncControllerDirectory); err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	lock, err := localHistoryLock(root, true, true)
	if err != nil {
		return 0, err
	}
	defer localHistoryUnlock(lock)
	return prunePendingFinishPage(root)
}

// Only these two file shapes are created by the immutable finish publisher.
var pendingFinishName = regexp.MustCompile(`^[0-9a-f]{64}\.json$`)
var pendingFinishTempName = regexp.MustCompile(`^\.[0-9a-f]{64}\.json\.crabbox-[a-zA-Z0-9]{1,32}$`)

func prunePendingFinishPage(root *os.Root) (int, error) {
	const pageSize = 8
	cursor, err := localHistoryReadBytes(root, "expiry-cursor", 128)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	dir, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	var names []string
	for {
		entries, readErr := dir.ReadDir(32)
		for _, entry := range entries {
			name := entry.Name()
			if name <= string(cursor) || (!pendingFinishName.MatchString(name) && !pendingFinishTempName.MatchString(name)) {
				continue
			}
			i, _ := slices.BinarySearch(names, name)
			if i >= pageSize {
				continue
			}
			names = slices.Insert(names, i, name)
			if len(names) > pageSize {
				names = names[:pageSize]
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return 0, readErr
		}
	}
	removed := 0
	now := time.Now()
	for _, name := range names {
		if pendingFinishTempName.MatchString(name) {
			// A terminated publisher can leave an incomplete envelope. These
			// private staging files have no recovery contract. Use the shortest
			// payload lifetime, including for old writers without the lock.
			info, err := root.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return removed, err
			}
			if info.Mode().IsRegular() && !now.Before(info.ModTime().Add(24*time.Hour)) {
				if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
					return removed, err
				}
				removed++
			}
			continue
		}
		data, err := localHistoryReadBytes(root, name, maxPendingRunFinishBytes)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, err
		}
		var p pendingRunFinish
		if decodePendingFinishJSON(data, &p) != nil {
			continue
		}
		body, r, err := validatePendingRunFinish(p)
		if err != nil || r.SchemaVersion == 2 {
			continue
		}
		expected, err := pendingRunFinishPath(p)
		if err != nil {
			return removed, err
		}
		if filepath.Base(expected) != name || now.Before(pendingFinishDeadline(body, r)) {
			continue
		}
		if err = root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed++
	}
	next := ""
	if len(names) == pageSize {
		next = names[len(names)-1]
	}
	if string(cursor) == next && removed == 0 {
		return 0, nil
	}
	// Only the current lock holder writes the cursor.
	if err := root.Remove(".expiry-cursor.tmp"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, err
	}
	return removed, localHistoryWrite(root, "expiry-cursor", []byte(next))
}

func retainPendingRunFinish(p pendingRunFinish) (string, error) {
	if _, receipt, err := reusablePendingRunFinish(p, time.Now()); err != nil {
		return "", err
	} else if receipt.SchemaVersion != terminalReceiptSchemaVersion {
		return "", fmt.Errorf("cannot retain a new legacy finish")
	}
	data, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	if len(data) > maxPendingRunFinishBytes {
		return "", fmt.Errorf("pending finish exceeds retention bound")
	}
	path, err := pendingRunFinishPath(p)
	if err != nil {
		return "", err
	}
	root, err := crabboxStateRootDir()
	if err != nil {
		return "", err
	}
	if err := ensurePrivateDirectoryDurableWithSync(filepath.Dir(path), root, syncControllerDirectory); err != nil {
		return "", err
	}
	outbox, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer outbox.Close()
	lock, err := localHistoryLock(outbox, true, true)
	if err != nil {
		return "", err
	}
	defer localHistoryUnlock(lock)
	if _, err = prunePendingFinishPage(outbox); err != nil {
		return "", err
	}
	file, temp, err := createPrivateRunOutputTemp(path)
	if err != nil {
		return "", err
	}
	defer os.Remove(temp)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return "", err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	if err := publishPendingFinish(temp, path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		retained, err := readPendingFinishFile(path)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(retained, data) {
			return "", fmt.Errorf("conflicting pending finish for %s; preserve the original", p.RunID)
		}
	}
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := syncControllerDirectory(filepath.Dir(path)); err != nil {
		return "", err
	}
	return path, nil
}

var syncPendingFinishRemoval = localHistorySync

func removePendingRunFinish(path, digest string) error {
	if path == "" {
		return nil
	}
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	lock, err := localHistoryLock(dir, true, true)
	if err != nil {
		return err
	}
	defer localHistoryUnlock(lock)
	data, err := localHistoryReadBytes(dir, filepath.Base(path), maxPendingRunFinishBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var p pendingRunFinish
	if err = decodePendingFinishJSON(data, &p); err != nil {
		return err
	}
	if p.BodySHA256 != digest || sha256Digest(p.Body) != digest {
		return fmt.Errorf("pending finish changed before confirmation")
	}
	if err = dir.Remove(filepath.Base(path)); err != nil {
		return err
	}
	return syncPendingFinishRemoval(dir)
}

func recoverPendingRunFinish(ctx context.Context, coord *CoordinatorClient, runID, path, signer, digest string) (terminalRunReceipt, error) {
	var empty terminalRunReceipt
	if !validSHA256Digest(signer) || !validSHA256Digest(digest) {
		return empty, Exit(2, "recovery requires --expected-signer and --expected-finish-sha256 from the original trusted finish")
	}
	data, err := readPendingFinishFile(path)
	if err != nil {
		return empty, err
	}
	var pending pendingRunFinish
	if err := decodePendingFinishJSON(data, &pending); err != nil {
		return empty, Exit(2, "decode pending finish: %v", err)
	}
	body, receipt, err := reusablePendingRunFinish(pending, time.Now())
	if err != nil {
		return empty, Exit(2, "invalid original finish: %v", err)
	}
	if pending.Owner == "" || pending.Org == "" || pending.RunID != runID || receipt.Signer != signer || pending.BodySHA256 != digest || pending.Coordinator != strings.TrimRight(coord.BaseURL, "/") {
		return empty, Exit(2, "original finish run, signer, digest or coordinator mismatch")
	}
	ctx, cancel := context.WithTimeout(ctx, runRecorderFinishTimeout)
	defer cancel()
	// Capture once, in memory only: token-command identity must not change between
	// Whoami, ownership verification, POST and readback. Never persist credentials.
	headers := make(http.Header)
	if err := coord.addRequestHeaders(ctx, headers); err != nil {
		return empty, err
	}
	bound := CoordinatorClient{
		BaseURL: strings.TrimRight(coord.BaseURL, "/"), Client: coord.Client,
		readRetryWriter: coord.readRetryWriter,
		admissionAuth:   &coordinatorAdmissionAuth{captured: true, headers: headers},
	}
	who, err := bound.Whoami(ctx)
	if err != nil {
		return empty, err
	}
	if who.Owner != pending.Owner || who.Org != pending.Org {
		return empty, Exit(2, "original finish owner or organization mismatch")
	}
	run, err := bound.runForReceipt(ctx, runID, &receipt)
	if err != nil {
		return empty, err
	}
	if run.Owner != pending.Owner || run.Org != pending.Org {
		return empty, Exit(2, "run owner or organization mismatch")
	}
	started, err := time.Parse(time.RFC3339Nano, run.StartedAt)
	if err != nil {
		return empty, err
	}
	if err := verifyTerminalRunReceipt(receipt, terminalRunReceiptInput{
		Provider: run.Provider, LeaseID: run.LeaseID, Slug: run.Slug, RunID: run.ID, Command: run.Command, CommandSHA256: run.CommandSHA256,
		ExitCode: body.ExitCode, SyncMs: body.SyncMs, CommandMs: body.CommandMs,
		StartedAt: started, EndedAt: time.Now(), LogTruncated: body.LogTruncated,
		RetainedLogSHA256: sha256Digest([]byte(strings.Join(body.LogChunks, ""))),
	}); err != nil {
		return empty, Exit(2, "original finish does not bind the recorded run: %v", err)
	}
	// One explicit idempotent submission. A conflict is never converted to success
	// merely because another finish happens to contain the same receipt.
	if _, err := bound.finishRunBytes(ctx, runID, pending.Body); err != nil {
		return empty, Exit(7, "original finish submission not confirmed; retained %s: %v", path, err)
	}
	committed, err := readTerminalReceipt(ctx, &bound, runID, signer, true, &receipt, body)
	if err != nil {
		return empty, err
	}
	if committed != receipt {
		return empty, Exit(7, "stored terminal receipt differs from the original finish")
	}
	// Import is non-destructive: keep the caller's original file as evidence.
	return committed, nil
}

// Read through an owner/private/no-follow handle, never chmod an imported file.
func readPendingFinishFile(path string) ([]byte, error) {
	file, err := openPendingFinishFile(path)
	if err != nil {
		return nil, fmt.Errorf("open private pending finish: %w", err)
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() > maxPendingRunFinishBytes {
		return nil, fmt.Errorf("pending finish must be a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxPendingRunFinishBytes+1))
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if len(data) > maxPendingRunFinishBytes || !adapterIngressPrivateFileStable(before, after, int64(len(data))) {
		return nil, fmt.Errorf("pending finish changed while reading or exceeded size bound")
	}
	return data, nil
}
