package cli

import (
	"testing"
	"time"
)

func TestRunTimelineAccountsForEveryMillisecond(t *testing.T) {
	start := time.Unix(100, 0)
	timeline := newRunTimeline(start)
	timeline.advanceAt("history.admit", start.Add(400*time.Microsecond))
	timeline.advanceAt("command", start.Add(1400*time.Microsecond))
	timeline.advanceAt("history.finish", start.Add(3*time.Millisecond))
	total, phases := timeline.snapshot(start.Add(4700 * time.Microsecond))
	if total != 5 {
		t.Fatalf("total=%d, want 5", total)
	}
	wantPhases := []RunnerPhase{
		{Name: "local.prepare", Ms: 1},
		{Name: "history.admit", Ms: 1},
		{Name: "command", Ms: 1},
		{Name: "history.finish", Ms: 2},
	}
	if len(phases) != len(wantPhases) {
		t.Fatalf("got %d phases, want %d: %+v", len(phases), len(wantPhases), phases)
	}
	var sum int64
	for i, phase := range phases {
		want := wantPhases[i]
		if phase.Name != want.Name || phase.Ms != want.Ms {
			t.Fatalf("phase %d: got %s=%dms, want %s=%dms", i, phase.Name, phase.Ms, want.Name, want.Ms)
		}
		sum += phase.Ms
	}
	if sum != total {
		t.Fatalf("total=%d sum=%d phases=%+v", total, sum, phases)
	}
	if len(timeline.phases) != len(phases)-1 {
		t.Fatal("snapshot modified live timeline")
	}
}
