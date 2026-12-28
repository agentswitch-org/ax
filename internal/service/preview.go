package service

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

type PreviewKind uint8

const (
	PreviewTurns PreviewKind = iota
	PreviewText
	PreviewScreen
)

// Preview keeps terminal output separate from saved history, including when
// the screen is blank. Text is the bounded search or OpenCode sidecar.
type Preview struct {
	Kind      PreviewKind
	Turns     []session.Turn
	Text      string
	Truncated bool
}

// PreviewModTime is only a cache hint, not evidence of a live Session.
func PreviewModTime(row session.Session) (time.Time, bool) {
	if row.Host == "" && row.File != "" && row.LivePane == "" && !row.NonAgent {
		if st, err := os.Stat(row.File); err == nil {
			return st.ModTime(), true
		}
	}
	return time.Time{}, false
}

// ReadLocalPreview projects one already indexed row. Never resolve a prefix,
// rescan the catalog, or substitute a live viewer for a saved transcript.
// inv, when supplied, must be the fresh observation that produced the row.
func ReadLocalPreview(cfg config.Config, m mux.Multiplexer, inv *mux.Inventory, row session.Session, locationKey string, content bool) (Preview, error) {
	if row.Host != "" || !validPeerSessionID(row.ID) {
		return Preview{}, ErrInvalidInput
	}
	if row.LivePane != "" || row.NonAgent || adopt.IsNativeID(row.ID) || adopt.IsNonAgentID(row.ID) {
		if row.LivePane == "" || row.Managed || row.ManagedRun != nil || row.NonAgent != adopt.IsNonAgentID(row.ID) || !row.NonAgent && !adopt.IsNativeID(row.ID) {
			return Preview{}, ErrNotFound
		}
		_, text, err := readPreviewScreen(m, inv, row, locationKey, cfg.HarnessNames())
		return Preview{Kind: PreviewScreen, Text: text}, err
	}
	if content {
		return readPreviewText(transcriptTextFile(cfg, row), 8<<20)
	}
	if row.Format == "" {
		if h, ok := lookupHarness(cfg.Harnesses, row.Harness); ok {
			row.Format = h.Format
		}
	}
	if cmp.Or(row.Format, row.Harness) == "opencode" && row.File != "" {
		return readPreviewText(row.File, 2<<20)
	}
	return Preview{Turns: recentSessionTurns(cfg, row, TurnOptions{Limit: 12, toolText: true})}, nil
}

func readPreviewText(path string, limit int) (Preview, error) {
	f, err := os.Open(path)
	if err != nil {
		return Preview{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return Preview{}, err
	}
	return Preview{Kind: PreviewText, Text: string(data[:min(limit, len(data))]), Truncated: len(data) > limit}, nil
}

// ObservedOMP is read-only. Never copy this ID onto a pane or an input route.
func ObservedOMP(inv *mux.Inventory, err error, views OMPViews, native string) string {
	if err != nil || inv == nil || !adopt.IsNativeID(native) {
		return ""
	}
	p, ok := inv.LiveSessions[native]
	if !ok || p.Dead || p.Shell() || p.SessionID != "" || p.SessionVerified || !mux.IsOMPPane(p) {
		return ""
	}
	var match string
	for id, obs := range views {
		if obs.NativeID != native {
			continue
		}
		if _, routed := inv.LiveSessions[id]; routed || match != "" {
			return ""
		}
		match = id
	}
	if match != "" && p.PID > 1 && live.OMPRouteRegistered(p.PID) {
		return ""
	}
	return match
}

// ReadNativePreview resolves a standalone pane handle. Unlike an indexed
// picker row it may need view discovery to identify a restored OMP writer.
// A native handle survives /new: require the same observation around capture.
func ReadNativePreview(ctx context.Context, cfg config.Config, m mux.Multiplexer, key string) (mux.Location, string, string, error) {
	if !adopt.IsNativeID(key) {
		return mux.Location{}, "", "", ErrInvalidInput
	}
	m = mux.ProbeForInventory(m, cfg)
	inspector, ok := m.(mux.Inspector)
	if !ok || !m.Active() {
		return mux.Location{}, "", "", fmt.Errorf("Session requires its original Location")
	}
	inv, err := inspector.Inventory()
	if err != nil {
		return mux.Location{}, "", "", err
	}
	names := cfg.HarnessNames()
	p, err := adopt.NativePane(&inv, key, names)
	var indexed []session.Session
	observe := func() string {
		return ObservedOMP(&inv, nil, ObserveOMPViews(ctx, m, &inv, indexed), key)
	}
	var saved string
	if err != nil || mux.IsOMPPane(p) && !p.SessionVerified {
		// Herdr can report only a versioned binary until view discovery.
		indexed = session.Index(cfg)
		if _, _, _, err := DiscoverForView(ctx, m, mux.BackendName(m, cfg), indexed, names, &inv, nil); err != nil {
			return mux.Location{}, "", "", err
		}
		saved = observe()
	}
	p, screen, err := readPreviewScreen(m, &inv, session.Session{Details: session.Details{ID: key}}, "", names)
	if err != nil {
		return mux.Location{}, "", "", err
	}
	id := p.SessionID
	if mux.IsOMPPane(p) && !mux.VerifiedOMP(p, id) {
		id = ""
		if saved != "" && observe() == saved {
			id = saved
		}
	}
	return p.Location, id, screen, nil
}

func readPreviewScreen(m mux.Multiplexer, inv *mux.Inventory, row session.Session, locationKey string, names map[string]bool) (mux.Pane, string, error) {
	var inspector mux.Inspector
	if inv == nil {
		inspector, _ = m.(mux.Inspector)
		if inspector == nil || !m.Active() {
			return mux.Pane{}, "", ErrNoMux
		}
		fresh, err := inspector.Inventory()
		if err != nil {
			return mux.Pane{}, "", err
		}
		inv = &fresh
	}
	resolve := adopt.NativePane
	if row.NonAgent {
		resolve = adopt.NonAgentPane
	}
	p, err := resolve(inv, row.ID, names)
	if err != nil {
		return mux.Pane{}, "", err
	}
	_, present := inv.Windows[p.Location.Key()]
	if p.Dead || p.Managed || !p.Location.IsTarget() || inv.Complete && !present ||
		row.LivePane != "" && row.LivePane != p.Target() || locationKey != "" && p.Location.Key() != locationKey ||
		row.ArchiveOwner != "" && !adopt.SameNativeObservation(row, p) {
		return mux.Pane{}, "", fmt.Errorf("%w: Session changed at this Location", ErrNotFound)
	}
	text, _, err := readPaneOutput(context.Background(), m, p, !row.NonAgent)
	if err != nil {
		return mux.Pane{}, "", err
	}
	// Standalone reads are not paired with a picker refresh. Recheck the
	// handle and Target after capture; never return a replacement's screen.
	if inspector != nil {
		after, err := inspector.Inventory()
		if err != nil {
			return mux.Pane{}, "", err
		}
		now, err := resolve(&after, row.ID, names)
		_, present := after.Windows[p.Location.Key()]
		if err != nil || now.Dead || now.Managed || after.Complete && !present || now.Location.Key() != p.Location.Key() ||
			now.Target() != p.Target() || now.SessionID != p.SessionID || now.SessionVerified != p.SessionVerified || now.Tag != p.Tag {
			return mux.Pane{}, "", fmt.Errorf("%w: Session changed during capture", ErrNotFound)
		}
	}
	return p, text, nil
}

// A Tern surface document is a screen, never a live status footer.
func readPaneOutput(ctx context.Context, m mux.Multiplexer, p mux.Pane, native bool) (text string, surface bool, err error) {
	reader, ok := m.(mux.ScreenReader)
	if !ok {
		return "", false, fmt.Errorf("this adapter cannot read a Session screen")
	}
	if native {
		if text, handled, err := mux.ReadTernSurface(ctx, m, p); handled {
			return text, true, err
		}
	}
	text, err = reader.ReadScreen(p.Target())
	return text, false, err
}
