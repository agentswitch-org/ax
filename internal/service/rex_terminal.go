package service

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/mux"
)

const RexTerminalMode = "rex-vt"

func rexTerminalLocation(loc mux.Location) bool {
	return strings.HasPrefix(loc.Instance, "rex:") || strings.HasPrefix(stripCompositePrefix(loc.Instance), "rex:")
}

func (o TerminalOptions) rexPins() bool {
	return rexTerminalLocation(o.Location) || strings.HasPrefix(stripCompositePrefix(o.PaneID), "block:") ||
		strings.HasPrefix(o.Location.SessionID, "session:") || strings.HasPrefix(o.Location.WindowID, "window:")
}

func planRexTerminal(p mux.Pane, id, label, harness string, opts TerminalOptions) (TerminalPlan, error) {
	if isManagedClient(p) {
		return TerminalPlan{}, fmt.Errorf("%w: managed client is not a Rex terminal", ErrNotFound)
	}
	if opts.Yolo || strings.TrimSpace(opts.Args) != "" {
		return TerminalPlan{}, fmt.Errorf("%w: a live Rex terminal cannot apply resume options", ErrInvalidInput)
	}
	owner, loc, _ := mux.UnwrapLocation(p.Location)
	blockOwner, block, _ := mux.UnwrapValue(p.ID)
	if owner != blockOwner || owner != "" && owner != "rex" || !strings.HasPrefix(loc.Instance, "rex:") ||
		!strings.HasPrefix(block, "block:") || !loc.IsTarget() || p.Dead || p.PID <= 1 || p.Cmd == "" || p.CodexOpenElsewhere {
		return TerminalPlan{}, fmt.Errorf("%w: no live local Rex terminal at this Location", ErrNotFound)
	}
	if opts.PaneID != "" || opts.Location != (mux.Location{}) {
		if !sameTargetLocation(opts.Location, p.Location) || opts.PaneID != block && opts.PaneID != p.ID {
			return TerminalPlan{}, fmt.Errorf("%w: Rex terminal no longer belongs to this Location", ErrNotFound)
		}
	}
	opts.Location, opts.PaneID, opts.AttachOnly = p.Location, block, true
	return TerminalPlan{
		Mode: RexTerminalMode, SessionID: id, Options: opts, rexPane: &p, location: p.Location, paneID: block,
		Label: cmp.Or(label, p.Location.DisplayPath()), Harness: harness, Target: p.Location.DisplayPath(),
	}, nil
}

func (s *Service) planRexLocation(ctx context.Context, loc mux.Location, paneID string, opts TerminalOptions) (TerminalPlan, error) {
	if err := ctx.Err(); err != nil {
		return TerminalPlan{}, err
	}
	if !loc.IsTarget() || !rexTerminalLocation(loc) || paneID == "" {
		return TerminalPlan{}, fmt.Errorf("%w: Rex requires an exact live Location and block ID", ErrInvalidInput)
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return TerminalPlan{}, err
	}
	inspector, ok := m.(mux.Inspector)
	if !ok || !m.Active() {
		return TerminalPlan{}, ErrNoMux
	}
	inv, err := inspector.Inventory()
	if err != nil {
		return TerminalPlan{}, err
	}
	// The Location route is for shells and other non-agent processes. An
	// agent must use the Session route with its conversation identity.
	_, panes := adopt.NonAgentPanes(&inv, nil, cfg.HarnessNames())
	for _, p := range panes {
		if sameTargetLocation(loc, p.Location) && (p.ID == paneID || stripCompositePrefix(p.ID) == paneID) {
			opts.Location, opts.PaneID = loc, paneID
			return planRexTerminal(p, "", p.Location.DisplayPath(), "", opts)
		}
	}
	return TerminalPlan{}, fmt.Errorf("%w: no live non-agent Rex block at this Location; attach agents by Session", ErrNotFound)
}

func (s *Service) finalizeRexTerminal(ctx context.Context, plan TerminalPlan) (TerminalPlan, error) {
	var ready TerminalPlan
	var err error
	if plan.SessionID != "" {
		ready, err = s.PlanSessionTerminal(ctx, plan.SessionID, plan.Options)
	} else {
		ready, err = s.planRexLocation(ctx, plan.location, plan.paneID, plan.Options)
	}
	if err != nil {
		return TerminalPlan{}, err
	}
	p, prev := ready.rexPane, plan.rexPane
	if p == nil || ready.SessionID != plan.SessionID || p.PID != prev.PID || p.Cmd != prev.Cmd || p.Tag != prev.Tag || p.SessionID != prev.SessionID || p.ScreenThreadID != prev.ScreenThreadID {
		return TerminalPlan{}, fmt.Errorf("%w: Rex terminal changed before attach", ErrNotFound)
	}
	return ready, nil
}

// TerminalInput is one ordered input event, either bytes or a resize.
type TerminalInput struct {
	Data       []byte
	Cols, Rows uint16
}

// RunRexTerminal shares the same owner checks and native VT renderer between
// direct browser and relay clients. No command owns the lifetime of the block.
func (s *Service) RunRexTerminal(ctx context.Context, plan TerminalPlan, cols, rows uint16, input *TerminalInputQueue, consumed func(int), output func(mux.RexScreen) error) error {
	if plan.rexPane == nil || plan.Mode != RexTerminalMode {
		return fmt.Errorf("%w: missing Rex terminal", ErrInvalidInput)
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	orig := *plan.rexPane
	agent := plan.SessionID != "" && !adopt.IsNonAgentID(plan.SessionID)
	term, err := mux.NewRexTerminal(m, orig, plan.SessionID == "", agent)
	if err != nil {
		return err
	}
	names := cfg.HarnessNames()
	verify := func(p mux.Pane) error {
		if isManagedClient(p) {
			return fmt.Errorf("%w: Rex block is now a managed client", ErrNotFound)
		}
		if !agent {
			if p.Agent != "" || p.SessionID != "" || p.HarnessForConfig(names, cfg.Harnesses) != "" || p.Tag != orig.Tag {
				return fmt.Errorf("%w: Rex block changed owner", ErrNotFound)
			}
			return nil
		}
		if adopt.IsNativeID(plan.SessionID) {
			if mux.IsOMPPane(p) || mux.IsCodexPaneForConfig(p, names, cfg.Harnesses) && !orig.ScreenObserved && !orig.SessionVerified {
				return mux.ErrThreadUnverified
			}
			return adopt.VerifyNativePane(m, orig, orig.ScreenThreadID, p, names, cfg.Harnesses)
		}
		return adopt.VerifyPaneSession(m, p, plan.SessionID, names, cfg.Harnesses)
	}
	var previous mux.RexScreen
	var partial []byte
	event := TerminalInput{Cols: cols, Rows: rows}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for ctx.Err() == nil {
		data := event.Data
		if len(data) > 0 {
			if consumed != nil {
				consumed(len(data))
			}
			// Relay chunks can split a UTF-8 rune. Rex write accepts JSON
			// strings, so never substitute replacement bytes for input.
			if len(partial) != 0 {
				data = append(partial, data...)
				partial = nil
			}
			if !utf8.Valid(data) {
				start := len(data) - 1
				for start > 0 && !utf8.RuneStart(data[start]) {
					start--
				}
				if utf8.FullRune(data[start:]) || !utf8.Valid(data[:start]) {
					return fmt.Errorf("%w: Rex requires UTF-8 terminal input", ErrInvalidInput)
				}
				partial = append(partial, data[start:]...)
				data = data[:start]
			}
		}
		frame, err := term.Exchange(ctx, string(data), event.Cols, event.Rows, verify)
		if err != nil {
			return err
		}
		delay := 350 * time.Millisecond
		if frame != previous {
			if plan.SessionID == "" || len(data) == 0 && event.Cols == 0 {
				if err := term.Verify(verify); err != nil {
					return err
				}
			}
			if err := output(frame); err != nil {
				return err
			}
			previous = frame
			delay = 100 * time.Millisecond
		} else if len(data) != 0 {
			delay = 50 * time.Millisecond
		}
		if ev, ok, closed := input.TryPop(); ok {
			event = ev
			continue
		} else if closed {
			return nil
		}
		timer.Reset(delay)
	waitEvent:
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				event = TerminalInput{}
				break waitEvent
			case <-input.Ready():
				ev, ok, closed := input.TryPop()
				if closed {
					return nil
				}
				if ok {
					event = ev
					break waitEvent
				}
			}
		}
	}
	return ctx.Err()
}
