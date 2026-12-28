package service

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentswitch-org/ax/internal/agentfeed"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// These timing fixtures exercise native feed cadence, not first-save
// attestation. Give them a readable, empty journal; the real pre-save
// transition is covered with a supervised Pi in TestSessionHistoryFreshManagedPi.
func emptyStreamJournal(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSessionStreamsPromptWake(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := emptyStreamJournal(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var reads, scans atomic.Int32
		svc := New(Options{
			Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			IndexSessions: func(config.Config) []session.Session {
				scans.Add(1)
				return []session.Session{{Details: session.Details{ID: "fresh", Harness: "pi"}, File: path, Managed: true, ManagedRunID: "run"}}
			},
		})
		streams := NewSessionStreams(svc)
		streams.feed = func(context.Context, string) (agentfeed.Snapshot, bool, error) {
			n := reads.Add(1)
			v := agentfeed.Snapshot{SessionID: "fresh", RunID: "run", Time: time.Now(), Phase: "idle", Revision: "before"}
			switch {
			case n == 3 || n == 4:
				v.Phase, v.Revision, v.Text = "working", strconv.Itoa(int(n)), "partial"
			case n > 4:
				v.Revision = "after"
			}
			return v, true, nil
		}
		streams.NotifyPrompt("fresh")
		synctest.Wait()
		if scans.Load() != 0 || reads.Load() != 0 {
			t.Fatal("send started an unobserved stream")
		}
		a, _ := streams.Subscribe(ctx, "fresh")
		b, _ := streams.Subscribe(ctx, "fresh")
		synctest.Wait()
		<-a
		<-b
		streams.NotifyPrompt("peer/fresh")
		streams.NotifyPrompt("other")
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if reads.Load() != 1 {
			t.Fatal("another host or Session woke the local feed")
		}
		start := time.Now()
		for range 20 {
			streams.NotifyPrompt("fresh")
		}
		time.Sleep(75 * time.Millisecond)
		synctest.Wait()
		if reads.Load() != 2 || len(a) != 0 || len(b) != 0 {
			t.Fatalf("old idle revision was replayed or hints multiplied: %d reads", reads.Load())
		}
		time.Sleep(25 * time.Millisecond)
		synctest.Wait()
		for _, viewer := range []<-chan SessionUpdate{a, b} {
			select {
			case u := <-viewer:
				if u.Live == nil || u.Live.Text != "partial" || len(u.History.Turns) != 0 {
					t.Fatalf("no saved turns yet: %+v", u)
				}
			default:
				t.Fatal("idle reply consumed the wake window")
			}
		}
		t.Logf("two viewers, prompt to first partial after stale idle (simulated clock): %v", time.Since(start))
		time.Sleep(350 * time.Millisecond)
		streams.NotifyPrompt("fresh")
		time.Sleep(650 * time.Millisecond)
		synctest.Wait()
		if reads.Load() != 8 || scans.Load() != 1 {
			t.Fatalf("prompt window did not stop or triggered inventory: %d reads, %d scans", reads.Load(), scans.Load())
		}
		cancel()
		synctest.Wait()
		streams.NotifyPrompt("fresh")
		time.Sleep(2 * time.Second)
		if reads.Load() != 8 || scans.Load() != 1 {
			t.Fatal("post-disconnect prompt restarted the reader")
		}
	})
}

func TestSessionStreamsJournalWake(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		name, record string
	}{
		{"prompt", `{"type":"message","message":{"role":"user","content":"new turn"}}`},
		{"tool", `{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"read","arguments":{}}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "journal.jsonl")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			appendLine := func(line string) {
				if _, err := f.WriteString(line + "\n"); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				svc := New(Options{
					Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
					IndexSessions: func(config.Config) []session.Session {
						return []session.Session{{Details: session.Details{ID: "pi-journal", Harness: "pi"}, File: path, Managed: true, ManagedRunID: "run"}}
					},
				})
				streams := NewSessionStreams(svc)
				var reads atomic.Int32
				release := make(chan struct{})
				streams.feed = func(context.Context, string) (agentfeed.Snapshot, bool, error) {
					n := reads.Add(1)
					if n == 2 && tc.name == "tool" {
						<-release // the previous idle read overlaps the journal event
					}
					if n < 3 {
						return agentfeed.Snapshot{}, false, nil
					}
					return agentfeed.Snapshot{SessionID: "pi-journal", RunID: "run", Revision: strconv.Itoa(int(n)), Time: time.Now(), Phase: "working", Text: "partial"}, true, nil
				}
				ch, stop := streams.Subscribe(ctx, "pi-journal")
				defer stop()
				synctest.Wait()
				appendLine(`{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}`)
				time.Sleep(650 * time.Millisecond)
				synctest.Wait()
				if reads.Load() != 1 {
					t.Fatal("a completed answer woke the idle feed")
				}
				time.Sleep(60 * time.Millisecond)
				synctest.Wait()
				appendLine(tc.record)
				time.Sleep(90 * time.Millisecond)
				synctest.Wait()
				close(release)
				synctest.Wait()
				if next := <-ch; reads.Load() != 3 || next.Live == nil || next.Live.Text != "partial" {
					t.Fatalf("journal start missed the first native revision: %d reads, %+v", reads.Load(), next)
				}
				appendLine(tc.record)
				time.Sleep(400 * time.Millisecond)
				synctest.Wait()
				if reads.Load() != 7 {
					t.Fatalf("steady streaming cadence changed: %d reads", reads.Load())
				}
			})
		})
	}
}

// Exercise the real timers and fanout with a changing in-memory native source.
// The idle viewer never reads. This measures scheduling, not owner transport.
func TestSessionStreamsActiveLatency(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := emptyStreamJournal(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var scans atomic.Int32
	svc := New(Options{
		Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			scans.Add(1)
			return []session.Session{{Details: session.Details{ID: "latency", Harness: "omp"}, File: path, Managed: true, ManagedRunID: "run"}}
		},
	})
	streams := NewSessionStreams(svc)
	var reads atomic.Int32
	streams.feed = func(context.Context, string) (agentfeed.Snapshot, bool, error) {
		seq := strconv.Itoa(int(reads.Add(1)))
		return agentfeed.Snapshot{SessionID: "latency", RunID: "run", Revision: seq, Text: seq, Phase: "working", Time: time.Now()}, true, nil
	}
	_, stopIdle := streams.Subscribe(ctx, "latency")
	defer stopIdle()
	active, stopActive := streams.Subscribe(ctx, "latency")
	defer stopActive()
	var first time.Time
	for {
		select {
		case <-ctx.Done():
			t.Fatal("live reader stalled behind idle subscriber")
		case next := <-active:
			if next.Err != nil {
				t.Fatal(next.Err)
			}
			if next.Live == nil {
				continue
			}
			if first.IsZero() {
				first = time.Now()
			}
			if next.Live.Revision == "5" {
				t.Logf("active 2-viewer mean interval: %s, source reads: %d, indexes: %d", time.Since(first)/4, reads.Load(), scans.Load())
				if scans.Load() != 1 {
					t.Fatal("live revisions rescanned inventory")
				}
				return
			}
		}
	}
}
