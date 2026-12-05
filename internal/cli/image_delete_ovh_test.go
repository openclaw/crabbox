package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func ovhImageDeleteRecord(id, imageID, region string) checkpointRecord {
	record := checkpointRecord{
		ID:        id,
		Kind:      checkpointKindOVH,
		Provider:  "ovh",
		LeaseID:   "cbx_abcdef123456",
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	record.Native.Provider = "ovh"
	record.Native.ImageID = imageID
	record.Native.Resource = imageID
	record.Native.Region = region
	record.Native.Direct = true
	record.Native.Metadata = map[string]string{
		"checkpoint":      id,
		"lease":           record.LeaseID,
		"source_instance": "inst-1",
		"source_project":  "project-test",
		"source_region":   region,
		"source_type":     "instance",
	}
	return record
}

func TestDeleteOVHCheckpointImageUsesOVHRecordsOnly(t *testing.T) {
	store := checkpointStore{root: t.TempDir()}
	// A Hetzner record with the same image id must never authorize an OVH delete.
	if _, _, err := store.Reserve(hetznerImageDeleteRecord("chk_hetzner", "snap-1", "BHS5")); err != nil {
		t.Fatal(err)
	}
	lifecycle := &fakeImageDeleteLifecycle{}
	spec := nativeImageDeleteSpecs["ovh"]
	_, err := deleteNativeCheckpointImage(context.Background(), store, lifecycle, spec, "snap-1", "")
	if err == nil || !strings.Contains(err.Error(), "without an exact local ovh-snapshot checkpoint record") {
		t.Fatalf("err=%v", err)
	}
	record := ovhImageDeleteRecord("chk_owned", "snap-1", "BHS5")
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}
	if _, err := deleteNativeCheckpointImage(context.Background(), store, lifecycle, spec, "snap-1", "GRA11"); err == nil || !strings.Contains(err.Error(), "region mismatch") {
		t.Fatalf("err=%v", err)
	}
	if len(lifecycle.requests) != 0 {
		t.Fatal("provider deletion called on region mismatch")
	}
	deleted, err := deleteNativeCheckpointImage(context.Background(), store, lifecycle, spec, "snap-1", "BHS5")
	if err != nil {
		t.Fatal(err)
	}
	if deleted.ID != record.ID || len(lifecycle.requests) != 1 || lifecycle.requests[0].Image.Kind != checkpointKindOVH {
		t.Fatalf("deleted=%+v requests=%+v", deleted, lifecycle.requests)
	}
	if _, _, err := store.Read(record.ID); err == nil {
		t.Fatal("local record retained after remote success")
	}
}

func TestImageDeleteOVHRejectsProjectBeforeProviderAccess(t *testing.T) {
	err := (App{Stdout: io.Discard, Stderr: io.Discard}).imageDelete(context.Background(), []string{"snap-1", "--provider", "ovh", "--project", "example-project"})
	if err == nil || !strings.Contains(err.Error(), "--project is not supported for OVH image deletion") {
		t.Fatalf("err=%v", err)
	}
}

func TestCheckpointListOVHSnapshotAndLocalDelete(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record := ovhImageDeleteRecord("chk_list_ovh", "snap-1", "BHS5")
	record.Native.State = "active"
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointList(context.Background(), []string{"--local-only"}); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); !strings.Contains(got, "kind=ovh-snapshot") || !strings.Contains(got, "resource=snap-1 state=active region=BHS5") {
		t.Fatalf("snapshot inventory lost native resource metadata: %s", got)
	}
	if err := app.checkpointDelete(context.Background(), []string{record.ID, "--local-only"}); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := app.checkpointList(context.Background(), []string{"--local-only"}); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); got != "no checkpoints\n" {
		t.Fatalf("local deletion retained the checkpoint: %s", got)
	}
}
