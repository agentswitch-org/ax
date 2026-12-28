package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

// MoveLive is the CLI's live-only form of MoveSelected. Never start a
// stopped Session to satisfy a batch move.
func (s *Service) MoveLive(ctx context.Context, cfg config.Config, rows []session.Session, id, to string, dst mux.Location) error {
	if (to == "") == (dst.SessionID == "") {
		return fmt.Errorf("%w: select one move destination", ErrInvalidInput)
	}
	row, err := localEditRow(rows, id)
	if err != nil && (!errors.Is(err, ErrNotFound) || row.ID == "") {
		return err
	}
	if to == "" {
		if !row.Managed || !dst.IsTarget() {
			return fmt.Errorf("%w: --location-json requires a live managed Session and its attached session_id and window_id", ErrInvalidInput)
		}
		dst, err = validateLocalDestination(cfg, s.fixedMux, dst)
		if err != nil {
			return err
		}
	}
	_, err = s.moveResolved(ctx, cfg, s.fixedMux, row, rows, dst, to)
	return err
}

// MoveSelected reuses the selection's index, but rediscovers occupancy for
// every placement: the previous move may have created or emptied a Target.
func (s *Service) MoveSelected(ctx context.Context, cfg config.Config, picked, all []session.Session, dst mux.Location) (mux.Location, map[string]error) {
	failed := map[string]error{}
	var placed mux.Location
	parent := dst.WindowID == ""
	m := s.fixedMux
	dst, err := validateLocalDestination(cfg, m, dst)
	if err == nil && dst.SessionID == "" && dst.Session == "" {
		err = fmt.Errorf("%w: destination location is required", ErrInvalidInput)
	}
	if err != nil {
		for _, row := range picked {
			failed[session.Key(row)] = err
		}
		return placed, failed
	}
	var fresh config.Config
	var loadErr error
	if slices.ContainsFunc(picked, func(row session.Session) bool { return row.Host != "" }) {
		fresh, loadErr = s.LocalConfig()
		fresh.Hosts = hostreg.Merge(fresh.Hosts)
	}
	for _, row := range picked {
		key := session.Key(row)
		if row.Host != "" {
			if row.Managed || row.ManagedRunID != "" || row.ManagedRun != nil {
				failed[key] = fmt.Errorf("%w: managed peer Sessions cannot move to local Locations", ErrInvalidInput)
				continue
			}
			h, ok := findConfiguredHost(cfg, row.Host)
			if !ok {
				failed[key] = fmt.Errorf("unknown host %q", row.Host)
				continue
			}
			if loadErr != nil {
				failed[key] = loadErr
				continue
			}
			if err := selectedHost(fresh, h); err != nil {
				failed[key] = err
				continue
			}
		}
		loc, err := s.moveResolved(ctx, cfg, m, row, all, dst, "")
		if loc.WindowID != "" {
			placed = loc
			if dst.SessionID == "" {
				dst = loc
				dst.WindowID, dst.Window = "", ""
			}
		}
		if err != nil {
			failed[key] = err
		}
	}
	if len(picked) > 1 && parent {
		placed.WindowID, placed.Window = "", ""
	}
	return placed, failed
}

func (s *Service) moveResolved(ctx context.Context, cfg config.Config, m mux.Multiplexer, row session.Session, rows []session.Session, dst mux.Location, liveTo string) (mux.Location, error) {
	if row.ObservedOnly {
		return mux.Location{}, ErrObservedOnly
	}
	if err := agentRow(row); err != nil {
		return mux.Location{}, err
	}
	key := session.Key(row)
	unlock := s.lockSession(key)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return mux.Location{}, err
	}
	if row.Host == "" && row.Managed {
		info, _, err := selectedOwner(row)
		if err != nil || row.LivePane != "" || adopt.IsNativeID(key) {
			return mux.Location{}, ErrManagedChanged
		}
		preferred, err := mux.MoveManaged(ctx, m, cfg, info, liveTo, dst)
		if err == nil {
			// Inspect and subscribers must not reuse a pre-Move projection.
			s.invalidateSnapshots(false)
		}
		return preferred, err
	}
	names := cfg.HarnessNames()
	_, locators, inv, err := adopt.Discover(m, rows, names)
	if err != nil {
		return mux.Location{}, err
	}
	if inv == nil {
		return mux.Location{}, errors.New("Client inventory unavailable")
	}
	if row.Host == "" {
		if _, _, err := selectedOwner(row); err != nil {
			return mux.Location{}, err
		}
	}
	if liveTo != "" {
		if err := uniqueEditPane(inv, key); err != nil {
			return mux.Location{}, err
		}
	}
	pane, err := movablePane(cfg, row, names, inv, locators[key])
	if err != nil {
		return mux.Location{}, err
	}
	if pane.Managed {
		return mux.Location{}, ErrManagedChanged
	}
	if liveTo != "" {
		if adopt.IsNativeID(key) {
			row.LivePane, row.Harness = pane.ID, pane.HarnessForConfig(names, cfg.Harnesses)
		}
		if !confirmedEditPane(cfg, row, pane, names) {
			return mux.Location{}, fmt.Errorf("%w: no verified movable pane for %q", ErrNotFound, key)
		}
		dst, err = mux.MoveDestination(m, cfg, inv, pane, liveTo)
		if err != nil {
			return mux.Location{}, err
		}
	}
	placer, ok := m.(mux.AgentPlacer)
	if !ok {
		if liveTo != "" || pane.ID == "" || row.Host != "" || row.LivePane != "" {
			return mux.Location{}, errors.New("active Client does not support placing sessions")
		}
		if err := m.MoveWindow(row.ID, cmp.Or(dst.Session, dst.SessionID)); err != nil {
			return mux.Location{}, err
		}
		return dst, nil
	}
	backend := mux.BackendName(m, cfg)
	req := mux.AgentPlacement{Agent: key, Pane: pane.ID, NativePID: pane.PID, Endpoint: pane.Endpoint,
		RequireEndpoint: pane.Endpoint != "", Harness: row.Harness, Title: placementWindowTitle(row, backend, dst.WindowID != ""), Dir: row.Dir}
	if row.LivePane != "" {
		req.Agent = pane.SessionID
	}
	if pane.ID == "" && (locators[key] != "" || s.wasRecentlyOpened(key)) {
		return mux.Location{}, fmt.Errorf("%w: session %q already has an owner but no movable pane", ErrInvalidInput, key)
	}
	if row.Host != "" {
		host, ok := findConfiguredHost(cfg, row.Host)
		if !ok {
			return mux.Location{}, fmt.Errorf("unknown host %q", row.Host)
		}
		if pane.ID != "" {
			if pane.Endpoint != "" && !mux.RemoteEndpointTagMatches(host, pane.Endpoint, pane.Cwd) {
				return mux.Location{}, fmt.Errorf("remote host endpoint for %q changed before move", key)
			}
			req.Endpoint = cmp.Or(pane.Endpoint, mux.RemoteEndpointTagInDir(host, pane.Cwd))
		} else {
			req.Command, req.Dir, req.Endpoint, err = peerMoveCommand(host, row)
		}
	} else if pane.ID == "" {
		if err := checkResumeObservation(ctx, m, inv, rows, row, s.ompViewFn); err != nil {
			return mux.Location{}, err
		}
		h, ok := lookupHarness(cfg.Harnesses, row.Harness)
		if !ok {
			return mux.Location{}, fmt.Errorf("unknown harness %q", row.Harness)
		}
		if row.Dir != "" && !config.DirExists(row.Dir) {
			return mux.Location{}, fmt.Errorf("directory does not exist: %s", row.Dir)
		}
		req.Command, req.Dir, err = buildResumeCommand(ctx, cfg, h, row, "", false, "")
	}
	if err != nil {
		return mux.Location{}, err
	}
	req.VerifyScreen = codexPlacementVerifier(cfg, row, pane, key)
	placed, err := placer.PlaceAgent(dst, req)
	if err == nil && req.Command != "" {
		s.markRecentlyOpened(key)
	}
	return placed, err
}

func placementWindowTitle(row session.Session, backend string, hasChild bool) string {
	title := view.WindowTitle(row, backend)
	if backend != "tmux" || hasChild {
		title = strings.TrimSpace(view.Clip(strings.Join(strings.Fields(cmp.Or(row.Name, row.Title, title)), " "), 48))
		if title == "" {
			title = cmp.Or(row.Harness, row.ID)
		}
	}
	return title
}

func codexPlacementVerifier(cfg config.Config, row session.Session, pane mux.Pane, key string) func(string, string) bool {
	if pane.ID != "" && pane.ScreenObserved && pane.ScreenThreadID == key ||
		pane.ID == "" && row.Host == "" && (cmp.Or(row.Format, row.Harness) == "codex" || mux.IsCodexHarnessName(row.Harness, cfg.Harnesses)) {
		fallback := cmp.Or(pane.Cwd, row.Dir)
		return func(text, cwd string) bool {
			return adopt.VerifyCodexScreenText(text, cmp.Or(cwd, fallback), key)
		}
	}
	return nil
}

func confirmedEditPane(cfg config.Config, row session.Session, p mux.Pane, names map[string]bool) bool {
	if p.ID == "" || p.Dead || p.Shell() || p.CodexOpenElsewhere {
		return false
	}
	if row.LivePane != "" {
		return row.LivePane == p.ID
	}
	if p.SessionID != "" && p.SessionID != row.ID || p.ScreenObserved && p.ScreenThreadID != "" && p.ScreenThreadID != row.ID {
		return false
	}
	return p.SessionVerified && p.SessionID == row.ID || p.ScreenObserved && p.ScreenThreadID == row.ID ||
		mux.PaneMatchesRegisteredEntry(p, live.Snapshot()[row.ID], row.Harness, names, cfg.Harnesses)
}

func movablePane(cfg config.Config, row session.Session, names map[string]bool, inv *mux.Inventory, locator string) (mux.Pane, error) {
	key := session.Key(row)
	if row.LivePane != "" || adopt.IsNativeID(key) {
		return adopt.NativePane(inv, key, names)
	}
	omp := row.Host == "" && cmp.Or(row.Format, row.Harness) == "omp"
	if omp {
		if p, ok := mux.OMPPane(inv.Panes, row.ID); ok {
			return p, nil
		}
	} else if p, ok := mux.SessionPane(inv.Panes, key); ok {
		if row.Host != "" || p.SessionVerified || ((!p.ScreenObserved || p.ScreenThreadID == "" || p.ScreenThreadID == key) &&
			(row.Harness == "" || mux.PaneCmdMayOwnHarnessForConfig(p, row.Harness, names, cfg.Harnesses))) {
			return p, nil
		}
	}
	if err := inv.UnverifiedSessionError(key, row.Harness, cfg.Harnesses); err != nil {
		return mux.Pane{}, err
	}
	if locator != "" && !omp && row.Host == "" {
		entry := live.Snapshot()[key]
		for _, candidate := range inv.Panes {
			if candidate.Locator == locator && mux.PaneMatchesRegisteredEntry(candidate, entry, row.Harness, names, cfg.Harnesses) {
				return candidate, nil
			}
		}
	}
	return mux.Pane{}, nil
}

func peerMoveCommand(host config.Host, row session.Session) (string, string, string, error) {
	return peerAttachExecCommand(host, "attach", row.ID, "--args", "")
}
