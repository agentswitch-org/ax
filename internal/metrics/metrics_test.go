package metrics

import (
	"strings"
	"testing"
	"time"
)

func sample() Snapshot {
	return Snapshot{
		Sessions: []SessionMetric{
			{ID: "s1", Harness: "claude", Model: "sonnet", Cost: 1.5, HasCost: true, InTok: 1000, OutTok: 200, CacheRead: 50, CacheWrite: 10, Duration: 90 * time.Second},
		},
	}
}

func TestRenderPromHasBoundedCardinality(t *testing.T) {
	out := RenderProm(sample())
	if strings.Contains(out, `id="s1"`) {
		t.Fatalf("session id leaked into a prom label:\n%s", out)
	}
	if !strings.Contains(out, `ax_session_cost_dollars 1.5`) {
		t.Fatalf("wrong session cost sum:\n%s", out)
	}
}

func TestNoPriceDataSessionExcludedFromCost(t *testing.T) {
	snap := Snapshot{Sessions: []SessionMetric{
		{ID: "priced", Cost: 2, HasCost: true},
		{ID: "unpriced", Cost: 0, HasCost: false},
	}}
	table := RenderTable(snap)
	if !strings.Contains(table, "unpriced") {
		t.Fatalf("missing unpriced session row:\n%s", table)
	}
	for _, line := range strings.Split(table, "\n") {
		if strings.HasPrefix(line, "unpriced") && !strings.Contains(line, "-") {
			t.Fatalf("unpriced session should render cost as '-':\n%s", line)
		}
	}
	prom := RenderProm(snap)
	if !strings.Contains(prom, "ax_session_cost_dollars 2\n") {
		t.Fatalf("cost sum should exclude the unpriced session:\n%s", prom)
	}
}

func TestDurationGuardsBadInputs(t *testing.T) {
	if d := duration(time.Time{}, time.Now()); d != 0 {
		t.Fatalf("zero start should give 0 duration, got %v", d)
	}
	now := time.Now()
	if d := duration(now, now.Add(-time.Minute)); d != 0 {
		t.Fatalf("end before start should give 0 duration, got %v", d)
	}
}
