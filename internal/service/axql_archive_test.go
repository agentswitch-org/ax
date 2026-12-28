package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func archiveFixture(t testing.TB, n int) (*Service, AXQLRequest) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	rows := make([]session.Session, n)
	for i := range rows {
		rows[i].ID = fmt.Sprintf("saved-%03d", n-i)
		rows[i].Harness = "fixture"
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			indexed := slices.Clone(rows)
			session.ApplyMetadata(indexed)
			return indexed
		},
	})
	return svc, AXQLRequest{LocalOnly: true, Query: "UPDATE sessions SET status = 'closed' WHERE harness = 'fixture'"}
}

// Install the clock barrier during the final catalog scan. The clock must be
// checked again after validation, with every target's write lock held.
func atArchiveBoundary(t *testing.T, svc *Service, boundary func() time.Time) {
	t.Helper()
	clock, index := axqlNowFunc, svc.indexFn
	t.Cleanup(func() { axqlNowFunc, svc.indexFn = clock, index })
	svc.indexFn = func(cfg config.Config) []session.Session {
		rows := index(cfg)
		svc.indexFn = index
		axqlNowFunc = func() time.Time {
			axqlNowFunc = clock
			return boundary()
		}
		return rows
	}
}

func TestAXQLUpdateCrossProcessPublication(t *testing.T) {
	const first = "saved-001"
	if os.Getenv("AX_TEST_ARCHIVE_CONTENDER") == "1" {
		// Check every exclusion independently before waiting on the real
		// resume path. Neither a Service mutex nor a prior probe suffices.
		for _, id := range []string{first, "saved-002"} {
			for _, path := range []string{resumeLockPath(id), axdir.StatePath("meta", id+".json.lock")} {
				if f, err := axdir.AcquireLock(path, false); !errors.Is(err, axdir.ErrLocked) {
					if f != nil {
						f.Close()
					}
					t.Fatalf("not locked: %s: %v", path, err)
				}
			}
			for _, claim := range []func(string) (func(), error){live.Claim, live.ClaimPermissionRestart} {
				if release, err := claim(id); !errors.Is(err, axdir.ErrLocked) {
					if release != nil {
						release()
					}
					t.Fatalf("claim not excluded for %s: %v", id, err)
				}
			}
		}
		if err := meta.Update("unrelated", func(m *meta.Meta) { m.Name = "independent" }); err != nil {
			t.Fatal(err)
		}
		fmt.Println("contending")
		if err := WithResumeLock(first, func() error {
			if !meta.Load(first).Archived || !meta.Load("saved-002").Archived {
				return errors.New("resume admitted before the last publication")
			}
			return meta.Update(first, func(m *meta.Meta) { m.Name = "later edit" })
		}); err != nil {
			t.Fatal(err)
		}
		return
	}

	svc, req := archiveFixture(t, 2)
	prev, err := svc.AXQL(t.Context(), req, true)
	if err != nil || prev.Confirm == "" {
		t.Fatalf("preview: %v", err)
	}
	req.Confirm = prev.Confirm
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAXQLUpdateCrossProcessPublication$")
	cmd.Env = append(os.Environ(), "AX_TEST_ARCHIVE_CONTENDER=1")
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	atArchiveBoundary(t, svc, func() time.Time {
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(out).ReadString('\n')
		if err != nil || line != "contending\n" {
			t.Fatalf("child barrier: %q %v", line, err)
		}
		return time.Now()
	})
	result, err := svc.AXQL(ctx, req, true)
	if err != nil || result.Applied != 2 {
		t.Fatalf("publish: %+v %v", result, err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := meta.Load(first); !got.Archived || got.Name != "later edit" || meta.Load("unrelated").Name != "independent" {
		t.Fatalf("concurrent edit lost: %+v", got)
	}
}

func TestAXQLUpdateCommitBoundary(t *testing.T) {
	for _, mode := range []string{"cancel", "expire", "past expiry"} {
		t.Run(mode, func(t *testing.T) {
			svc, req := archiveFixture(t, 2)
			prev, err := svc.AXQL(t.Context(), req, true)
			if err != nil || prev.Confirm == "" {
				t.Fatalf("preview: %v", err)
			}
			req.Confirm = prev.Confirm
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := ErrAXQLStaleConfirm
			if mode == "cancel" {
				want = context.Canceled
			}
			atArchiveBoundary(t, svc, func() time.Time {
				switch mode {
				case "cancel":
					cancel()
					return time.Now()
				case "expire":
					return prev.ExpiresAt
				default:
					return prev.ExpiresAt.Add(time.Second)
				}
			})
			if _, err := svc.AXQL(ctx, req, true); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
			if meta.Load("saved-001").Archived || meta.Load("saved-002").Archived {
				t.Fatal("wrote an uncommitted archive")
			}
			tok, err := decodeAXQLConfirm(req.Confirm)
			if err != nil {
				t.Fatal(err)
			}
			var rec axqlConfirmRecord
			if err := axdir.ReadJSON(axqlConfirmRecordPath(tok.Nonce), &rec); err != nil || rec.Consumed {
				t.Fatalf("uncommitted token consumed or missing: %v", err)
			}
			if mode == "cancel" {
				if res, err := svc.AXQL(t.Context(), req, true); err != nil || res.Applied != 2 {
					t.Fatalf("canceled request retained locks or burned token: %+v %v", res, err)
				}
			}
		})
	}
}

func TestAXQLUpdateClaimErrors(t *testing.T) {
	for _, dir := range []string{"claims", "permission-restarts"} {
		t.Run(dir, func(t *testing.T) {
			svc, req := archiveFixture(t, 2)
			prev, err := svc.AXQL(t.Context(), req, true)
			if err != nil || prev.Confirm == "" {
				t.Fatalf("preview: %v", err)
			}
			blocked := axdir.StatePath(dir, "saved-002")
			if err := os.MkdirAll(blocked, 0700); err != nil {
				t.Fatal(err)
			}
			for _, token := range []string{"", prev.Confirm} {
				req.Confirm = token
				_, err := svc.AXQL(t.Context(), req, true)
				ae, ok := AsAXQLError(err)
				if !ok || ae.Category != AXQLErrMutationRejected || !slices.Equal(ae.Rejected, []string{"saved-002"}) {
					t.Fatalf("uncertain ownership: %v", err)
				}
			}
			if meta.Load("saved-001").Archived || meta.Load("saved-002").Archived {
				t.Fatal("uncertain claim allowed publication")
			}
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			if res, err := svc.AXQL(t.Context(), req, true); err != nil || res.Applied != 2 {
				t.Fatalf("claim failure leaked locks: %+v %v", res, err)
			}
		})
	}
}

func TestAXQLUpdateWarmBeforeLocks(t *testing.T) {
	var confirming, checked atomic.Bool
	svc := scopeService(t, func(_ context.Context, h config.Host) (wire.Report, error) {
		if confirming.Load() && h.Name == "east" {
			for _, path := range []string{axqlConfirmLockPath(), resumeLockPath("two")} {
				f, err := axdir.AcquireLock(path, false)
				if err != nil {
					t.Errorf("peer fetch under lock: %v", err)
					return wire.Report{}, err
				}
				f.Close()
			}
			checked.Store(true)
		}
		return scopeReport(h.Name), nil
	})
	req := AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = 'two'"}
	prev, err := svc.AXQL(t.Context(), req, true)
	if err != nil || prev.Confirm == "" {
		t.Fatalf("preview: %v", err)
	}
	confirming.Store(true)
	svc.peers.mu.Lock()
	svc.peers.entries["east"].nextRefresh = time.Time{}
	svc.peers.mu.Unlock()
	req.Confirm = prev.Confirm
	if res, err := svc.AXQL(t.Context(), req, true); err != nil || !checked.Load() || res.Applied != 1 {
		t.Fatalf("confirmation: %+v %v checked=%v", res, err, checked.Load())
	}
}
