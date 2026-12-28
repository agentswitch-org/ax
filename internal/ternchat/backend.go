package ternchat

import (
	"cmp"
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

// FeedEvent is a portable projection of a live native agent feed event.
type FeedEvent struct {
	Source string
	Seq    int64
	At     int64
	Phase  string
	Text   string
	Tool   string
	Error  string
}

// Snapshot is one consistent observation of a pinned local managed Session.
type Snapshot struct {
	Info         broker.Info
	Turns        []session.Turn
	LiveStatus   session.LiveStatus
	FeedEvent    *FeedEvent
	Readiness    service.ACPReadiness
	HasReadiness bool
	Prompt       *service.SessionPrompt
	Alive        bool
	RunChanged   bool
}

// Backend connects the Tern native chat client to AX's local managed Session
// state and guarded input endpoints without joining display.viewers.
type Backend interface {
	Lookup(ctx context.Context, id, runID string) (broker.Info, error)
	Snapshot(ctx context.Context, id, runID string, limit int) (Snapshot, error)
	Readiness(ctx context.Context, id, runID string) (service.ACPReadiness, *service.SessionPrompt, error)
	SendReady(ctx context.Context, id, runID, text string, expectInputSeq uint64) (uint64, error)
	InterruptReady(ctx context.Context, id, runID string, expectInputSeq uint64) (uint64, error)
}

type serviceBackend struct {
	svc *service.Service

	mu               sync.Mutex
	cachedID         string
	cachedLimit      int
	cachedFile       os.FileInfo
	cachedTurns      []session.Turn
	cachedLiveStatus session.LiveStatus
}

func newServiceBackend() *serviceBackend {
	return &serviceBackend{
		svc: service.New(service.Options{LocalOnly: true, AllowHeadless: true, Mux: mux.New("none")}),
	}
}

func (b *serviceBackend) cachedTurnsIfUnchanged(id string, limit int, f os.FileInfo) ([]session.Turn, session.LiveStatus, bool) {
	if f == nil {
		return nil, session.LiveStatus{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cachedID != id || b.cachedLimit != limit || b.cachedFile == nil {
		return nil, session.LiveStatus{}, false
	}
	if !os.SameFile(b.cachedFile, f) || b.cachedFile.Size() != f.Size() || !b.cachedFile.ModTime().Equal(f.ModTime()) {
		return nil, session.LiveStatus{}, false
	}
	return slices.Clone(b.cachedTurns), b.cachedLiveStatus, true
}

func (b *serviceBackend) storeCachedTurns(id string, limit int, f os.FileInfo, turns []session.Turn, ls session.LiveStatus) {
	if f == nil {
		return
	}
	b.mu.Lock()
	b.cachedID = id
	b.cachedLimit = limit
	b.cachedFile = f
	b.cachedTurns = slices.Clone(turns)
	b.cachedLiveStatus = ls
	b.mu.Unlock()
}

func (b *serviceBackend) Lookup(ctx context.Context, id, runID string) (broker.Info, error) {
	pty, err := broker.Readiness(ctx, id, runID)
	if err == nil && pty.Info.ID == id && pty.Info.RunID == runID {
		return pty.Info, nil
	}
	for _, entry := range broker.List() {
		if entry.RunID == runID && entry.ID != "" && entry.ID != id {
			if entry.LaunchID == id && !entry.Switched {
				if rebound, rErr := broker.Readiness(ctx, entry.ID, runID); rErr == nil && rebound.Info.ID == entry.ID && rebound.Info.RunID == runID {
					return rebound.Info, nil
				}
			}
			return broker.Info{}, service.ErrManagedChanged
		}
	}
	if info, ok := broker.Lookup(id); ok {
		if info.RunID != runID {
			return broker.Info{}, service.ErrManagedChanged
		}
		return info, nil
	}
	if err != nil {
		return broker.Info{}, err
	}
	return broker.Info{}, service.ErrNotFound
}

func (b *serviceBackend) Readiness(ctx context.Context, id, runID string) (service.ACPReadiness, *service.SessionPrompt, error) {
	ready, err := b.svc.ACPReadiness(ctx, id, runID)
	if err == nil {
		if ready.RunID != runID {
			return service.ACPReadiness{}, nil, service.ErrManagedChanged
		}
		var prompt *service.SessionPrompt
		if ready.NativePrompt || ready.Runtime.Waiting != "" || ready.Runtime.PendingPermission {
			if insp, iErr := b.svc.Inspect(ctx, id, service.InspectOptions{RunInput: true}); iErr == nil && insp.RunID == runID {
				prompt = insp.Prompt
			}
		}
		return ready, prompt, nil
	}
	// Fresh managed runs or unreadable stores can still be alive on the broker
	// PTY. Never synthesize PTYReady=true or infer idle when verified service
	// ACPReadiness evidence is missing: keep PTYReady=false (fail-closed) while
	// keeping the view alive for the pinned run.
	if errors.Is(err, service.ErrNotFound) || errors.Is(err, service.ErrManagedChanged) {
		pty, pErr := broker.Readiness(ctx, id, runID)
		if pErr == nil && pty.Info.ID == id && pty.Info.RunID == runID {
			r := readinessFromBroker(pty)
			r.PTYReady = false
			return r, nil, nil
		}
	}
	return service.ACPReadiness{}, nil, err
}

func (b *serviceBackend) Snapshot(ctx context.Context, id, runID string, limit int) (Snapshot, error) {
	pty, pErr := broker.Readiness(ctx, id, runID)
	// Check if the same pinned run transitioned from provisional LaunchID to
	// its first verified native ID (e.g., Codex, agy, or OpenCode first-turn
	// bind). Never follow a post-launch /new switch (Switched == true).
	if pErr != nil || pty.Info.ID != id || pty.Info.RunID != runID {
		for _, entry := range broker.List() {
			if entry.RunID == runID && entry.ID != "" && entry.ID != id && entry.LaunchID == id && !entry.Switched {
				if rebound, rErr := broker.Readiness(ctx, entry.ID, runID); rErr == nil && rebound.Info.ID == entry.ID && rebound.Info.RunID == runID {
					pty, pErr, id = rebound, nil, entry.ID
					break
				}
			}
		}
	}
	if pErr != nil || pty.Info.ID != id || pty.Info.RunID != runID {
		if info, ok := broker.Lookup(id); ok && info.RunID != "" && info.RunID != runID {
			return Snapshot{Alive: false, RunChanged: true}, nil
		}
		for _, entry := range broker.List() {
			if entry.RunID == runID && entry.ID != id {
				return Snapshot{Alive: false, RunChanged: true}, nil
			}
		}
		if errors.Is(pErr, os.ErrNotExist) || errors.Is(pErr, syscall.ECONNREFUSED) {
			return Snapshot{Alive: false}, nil
		}
		if pErr != nil && ctx.Err() == nil {
			// Recheck broker registry to distinguish dead run vs transient timeout.
			if info, ok := broker.Lookup(id); !ok {
				return Snapshot{Alive: false}, nil
			} else if info.RunID != runID {
				return Snapshot{Alive: false, RunChanged: true}, nil
			}
			return Snapshot{Alive: true}, pErr
		}
		return Snapshot{Alive: false}, pErr
	}

	snap := Snapshot{
		Info:  pty.Info,
		Alive: true,
	}

	if ev := readLiveAgentFeed(id, runID); ev != nil {
		snap.FeedEvent = ev
	}

	ready, prompt, rErr := b.Readiness(ctx, id, runID)
	if rErr == nil {
		snap.Readiness = ready
		snap.HasReadiness = true
		snap.Prompt = prompt
	} else if errors.Is(rErr, service.ErrManagedChanged) {
		snap.Alive = false
		snap.RunChanged = true
		return snap, nil
	} else {
		// Fail closed on readiness when service inspection errors transiently:
		// never synthesize PTYReady=true from missing service evidence.
		r := readinessFromBroker(pty)
		r.PTYReady = false
		snap.Readiness = r
		snap.HasReadiness = true
	}

	if cachedTurns, cachedLS, ok := b.cachedTurnsIfUnchanged(id, limit, snap.Readiness.File); ok {
		snap.Turns = cachedTurns
		snap.LiveStatus = cachedLS
		return snap, nil
	}

	turns, ls, tErr := b.svc.ReadTurnsWithOptions(ctx, id, service.TurnOptions{
		Limit:         limit,
		IncludeTools:  true,
		IncludeStatus: true,
		Watch:         true,
	})
	if tErr == nil {
		snap.Turns = turns
		snap.LiveStatus = ls
		if snap.HasReadiness && snap.Readiness.File != nil {
			b.storeCachedTurns(id, limit, snap.Readiness.File, turns, ls)
		}
	} else if !errors.Is(tErr, service.ErrNotFound) {
		return snap, tErr
	}

	return snap, nil
}

func (b *serviceBackend) SendReady(ctx context.Context, id, runID, text string, expectInputSeq uint64) (uint64, error) {
	return b.svc.SendInteractiveReady(originContext(ctx), id, runID, text, expectInputSeq)
}

func (b *serviceBackend) InterruptReady(ctx context.Context, id, runID string, expectInputSeq uint64) (uint64, error) {
	return b.svc.InterruptACPReady(originContext(ctx), id, runID, expectInputSeq)
}

func originContext(ctx context.Context) context.Context {
	tctx := broker.WithTerminalOrigin(ctx)
	if broker.ClientOriginFrom(tctx).ID != "" {
		return tctx
	}
	return caller.CLI(ctx)
}

func readinessFromBroker(pty broker.ReadyStatus) service.ACPReadiness {
	activity := state.Idle
	waiting := ""
	switch pty.FeedPhase {
	case "working", "tool":
		activity = state.Working
	case "waiting":
		waiting = "input"
	}
	return service.ACPReadiness{
		RunID: pty.Info.RunID,
		Dir:   pty.Info.Dir,
		Runtime: state.Runtime{
			State:        state.Live,
			ManagedRunID: pty.Info.RunID,
			Activity:     activity,
			Waiting:      waiting,
			SignalAt:     time.Now(),
		},
		PTYReady:         false,
		RawMode:          pty.RawMode,
		ForegroundOK:     pty.ForegroundOK,
		BracketedPaste:   pty.BracketedPaste,
		HasOutput:        pty.HasOutput,
		UnsubmittedDraft: pty.UnsubmittedDraft,
		LastInputAt:      pty.LastInputAt,
		InputSeq:         pty.InputSeq,
		FeedPhase:        pty.FeedPhase,
		HistoryReady:     false,
	}
}

func harnessLabel(info broker.Info, fallbackHarness, fallbackFormat string) (string, string) {
	return cmp.Or(info.Harness, fallbackHarness, info.Format, fallbackFormat), cmp.Or(info.Format, fallbackFormat, info.Harness)
}
