package axql_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func benchmarkSnapshot(b *testing.B, count int) *axql.Snapshot {
	b.Helper()
	now := fixedNow()
	harnesses := []string{"claude", "codex", "pi", "omp", "opencode", "grok", "agy"}
	rows := make([]axql.Row, count)
	for i := range count {
		rows[i] = axql.Row{

			axql.SessionFieldID:               fmt.Sprintf("sess-%06d", i),
			axql.SessionFieldDescription:      fmt.Sprintf("Session task %d", i),
			axql.SessionFieldLocation:         fmt.Sprintf("space-%d / tab-%d", i%8, i%4),
			axql.SessionFieldStatus:           "dormant",
			axql.SessionFieldHarness:          harnesses[i%len(harnesses)],
			axql.SessionFieldLive:             i%10 == 0,
			axql.SessionFieldArchived:         i%5 == 0,
			axql.SessionFieldUpdatedTimestamp: now.Add(-time.Duration(i%240) * time.Hour),
		}
	}
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: rows})
	if err != nil {
		b.Fatal(err)
	}
	return snap
}

func BenchmarkParse(b *testing.B) {
	const q = `SELECT id, description, location, updated_timestamp FROM sessions WHERE updated_timestamp < CURRENT_DATETIME()-3 ORDER BY updated_timestamp DESC LIMIT 50`
	b.ReportAllocs()
	for b.Loop() {
		if _, err := axql.Parse(q); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRunIndexHit10k(b *testing.B) {
	snap := benchmarkSnapshot(b, 10000)
	q, err := axql.Parse(`SELECT id, description, location, updated_timestamp FROM sessions WHERE id = 'sess-007777'`)
	if err != nil {
		b.Fatal(err)
	}
	// Warm the lazy equality index once before measuring steady-state reusable catalog hits.
	if _, err := snap.Run(context.Background(), q, axql.RunOptions{}); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		res, err := snap.Run(context.Background(), q, axql.RunOptions{})
		if err != nil || len(res.Rows) != 1 {
			b.Fatalf("unexpected result: len=%d err=%v", len(res.Rows), err)
		}
	}
}

func BenchmarkRunIndexWithResidual10k(b *testing.B) {
	snap := benchmarkSnapshot(b, 10000)
	q, err := axql.Parse(`SELECT id, description, location, updated_timestamp FROM sessions WHERE harness = 'codex' AND updated_timestamp < CURRENT_DATETIME()-3 LIMIT 50`)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := snap.Run(context.Background(), q, axql.RunOptions{}); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		res, err := snap.Run(context.Background(), q, axql.RunOptions{})
		if err != nil || len(res.Rows) != 50 {
			b.Fatalf("unexpected result: len=%d err=%v", len(res.Rows), err)
		}
	}
}

func BenchmarkRunScan10k(b *testing.B) {
	snap := benchmarkSnapshot(b, 10000)
	q, err := axql.Parse(`SELECT id, description, location, updated_timestamp FROM sessions WHERE updated_timestamp < CURRENT_DATETIME()-3`)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		res, err := snap.Run(context.Background(), q, axql.RunOptions{})
		if err != nil || len(res.Rows) == 0 {
			b.Fatalf("unexpected result: err=%v", err)
		}
	}
}

func BenchmarkComplete(b *testing.B) {
	const input = `SELECT id, description FROM sessions WHERE updated_timestamp < CUR`
	b.ReportAllocs()
	for b.Loop() {
		res := axql.Complete(input, len(input))
		if len(res.Candidates) == 0 {
			b.Fatal("expected completion candidates")
		}
	}
}

func BenchmarkRunBareLike10k(b *testing.B) {
	snap := benchmarkSnapshot(b, 10000)
	q, err := axql.Parse(`SELECT id FROM sessions WHERE lower(description) LIKE %task\ 777%`)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		res, err := snap.Run(context.Background(), q, axql.RunOptions{})
		if err != nil || len(res.Rows) == 0 {
			b.Fatalf("unexpected result: len=%d err=%v", len(res.Rows), err)
		}
	}
}

func BenchmarkRunLiteralLike10k(b *testing.B) {
	snap := benchmarkSnapshot(b, 10000)
	q, err := axql.Parse(`SELECT id FROM sessions WHERE description LIKE 'Session task 7777'`)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		res, err := snap.Run(context.Background(), q, axql.RunOptions{})
		if err != nil || len(res.Rows) != 1 {
			b.Fatalf("unexpected result: len=%d err=%v", len(res.Rows), err)
		}
	}
}
