package cli

import (
	"encoding/json"
	"time"
)

// Rebuild the wire message from counts only. Never transmit provider JSON verbatim.
func adapterMetricsFrame(raw []byte, seq uint64, now time.Time) []byte {
	var input map[string]json.RawMessage
	var observed int64
	var counts map[string]*uint64
	if json.Unmarshal(raw, &input) != nil || len(input) != 2 ||
		json.Unmarshal(input["observedAt"], &observed) != nil || observed < now.Unix()-90 || observed > now.Unix()+5 ||
		json.Unmarshal(input["capacity"], &counts) != nil || len(counts) != 7 {
		return nil
	}
	for _, key := range []string{"workers", "fresh", "paused", "slots", "assigned", "cores", "memoryBytes"} {
		if counts[key] == nil || *counts[key] > 1<<53-1 {
			return nil
		}
	}
	if *counts["fresh"] > *counts["workers"] || *counts["paused"] > *counts["workers"] {
		return nil
	}
	data, _ := json.Marshal(map[string]any{"type": "telemetry.snapshot", "version": 1, "sequence": seq, "observedAt": observed, "capacity": counts})
	return data
}
