package service

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentswitch-org/ax/internal/agentfeed"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestEventReconnectDuringRefresh(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		var scans atomic.Int32
		blocked, release := make(chan struct{}), make(chan struct{})
		svc := New(Options{
			Mux: mux.New("none"), PollInterval: time.Hour,
			LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			IndexSessions: func(config.Config) []session.Session {
				if scans.Add(1) == 2 {
					close(blocked)
					<-release
				}
				return nil
			},
		})
		ctx, cancel := context.WithCancel(t.Context())
		first, stop := svc.Subscribe(ctx)
		<-first
		svc.NotifyRefresh()
		<-blocked
		for range 10 {
			svc.NotifyRefresh()
		}
		cancel()
		synctest.Wait()
		// The context callback already owns shutdown. Explicit unsubscribe
		// must still wait, but the next subscriber needs a fresh snapshot now.
		done := make(chan struct{})
		go func() { stop(); close(done) }()
		next, stopNext := svc.Subscribe(t.Context())
		defer stopNext()
		synctest.Wait()
		select {
		case <-done:
			t.Error("unsubscribe missed the in-flight refresh")
		default:
		}
		select {
		case ev := <-next:
			if ev.Type != EventSnapshot || ev.Snapshot == nil {
				t.Errorf("reconnected without a snapshot: %+v", ev)
			}
		default:
			t.Error("old refresh stalled the new subscriber")
		}
		close(release)
		<-done
		synctest.Wait()
		if scans.Load() != 3 || len(next) != 0 {
			t.Fatalf("old refresh crossed subscriptions: %d scans, %d extra events", scans.Load(), len(next))
		}
	})
}

func TestSessionStreamsJoinLastFeed(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := emptyStreamJournal(t)
	synctest.Test(t, func(t *testing.T) {
		streams := NewSessionStreams(New(Options{
			Mux:        mux.New("none"),
			LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: "saved", Harness: "pi"}, File: path, Managed: true, ManagedRunID: "run"}}
			},
		}))
		started, release := make(chan struct{}), make(chan struct{})
		streams.feed = func(ctx context.Context, _ string) (agentfeed.Snapshot, bool, error) {
			close(started)
			<-ctx.Done()
			<-release
			return agentfeed.Snapshot{}, false, ctx.Err()
		}
		_, stop := streams.Subscribe(t.Context(), "saved")
		<-started
		done := make(chan struct{})
		go func() { stop(); close(done) }()
		synctest.Wait()
		select {
		case <-done:
			t.Error("last viewer left a feed read running")
		default:
		}
		close(release)
		<-done
	})
}
