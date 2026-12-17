package cli

import (
	"strings"
	"testing"
	"time"
)

func TestAdapterMetricsFrame(t *testing.T) {
	const snapshot = `{"observedAt":1000,"capacity":{"workers":8,"fresh":7,"paused":1,"slots":16,"assigned":3,"cores":256,"memoryBytes":1234567890123}}`
	frame := func(s string) string { return string(adapterMetricsFrame([]byte(s), 1, time.Unix(1000, 0))) }
	if !strings.Contains(frame(snapshot), `"type":"telemetry.snapshot"`) {
		t.Fatal("missing frame")
	}
	for _, change := range [][2]string{{"1000", "909"}, {"1000", "1006"}, {":7", ":9"}, {":7", ":null"}, {":7", ":-1"}, {"workers", "name"}, {"{", `{"extra":1,`}, {"1234567890123", "9007199254740992"}} {
		if frame(strings.Replace(snapshot, change[0], change[1], 1)) != "" {
			t.Errorf("accepted %v", change)
		}
	}
}
