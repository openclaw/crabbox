package applecontainer

import (
	"maps"
	"testing"
)

func TestDecodeInspectAcceptsSingleContainer(t *testing.T) {
	data := []byte(`{
		"configuration": {"id": "example", "labels": {"lease": "configured"}},
		"labels": {"lease": "top-level", "slug": "workload"}
	}`)
	containers, err := decodeInspect(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(containers) != 1 {
		t.Fatalf("decoded %d containers, want 1", len(containers))
	}
	container := containers[0]
	if got := container.id(); got != "example" {
		t.Errorf("container ID = %q, want %q", got, "example")
	}
	want := map[string]string{"lease": "configured", "slug": "workload"}
	if got := container.labels(); !maps.Equal(got, want) {
		t.Errorf("container labels = %v, want %v", got, want)
	}
}
