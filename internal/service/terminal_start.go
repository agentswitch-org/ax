package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
)

// TerminalStart is deliberately not ResumeOptions: older peers must reject
// this operation rather than silently joining or changing an existing owner.
type TerminalStart struct {
	SessionID string `json:"session_id"`
	Args      string `json:"args,omitempty"`
	Yolo      bool   `json:"yolo,omitempty"`
}

type TerminalStarted struct {
	SessionID string `json:"session_id"`
	RunID     string `json:"run_id"`
}

// StartTerminal runs at the owner. Re-index exact history after both locks;
// neither a pre-upgrade plan nor a peer report establishes that it is idle.
func (s *Service) StartTerminal(ctx context.Context, req TerminalStart) (TerminalStarted, error) {
	id := req.SessionID
	if !broker.Available() || localKey(id) != nil || !noControlChars(req.Args) {
		return TerminalStarted{}, ErrInvalidInput
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return TerminalStarted{}, err
	}
	unlock := s.lockSession(id)
	defer unlock()
	var started broker.Info
	err = WithResumeLock(id, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows := s.indexFn(cfg)
		row, err := localEditRow(rows, id)
		if err != nil {
			return err
		}
		if s.CanonicalSessionKey(id) != id {
			return ErrRunChanged
		}
		opts := ResumeOptions{ID: id, Args: req.Args, Yolo: req.Yolo, NoFocus: true}
		return s.resumeUnlocked(ctx, cfg, m, row, rows, opts, &started)
	})
	if err != nil {
		return TerminalStarted{}, err
	}
	if started.ID != id || started.LaunchID != id || started.RunID == "" {
		return TerminalStarted{}, ErrRunChanged
	}
	return TerminalStarted{SessionID: id, RunID: started.RunID}, nil
}

func awaitTerminalStart(ctx context.Context, id, key string) (broker.Info, error) {
	var info broker.Info
	timedOut, err := pollUntil(ctx, 4*time.Second, 100*time.Millisecond, func(context.Context) (bool, error) {
		cur, ok := broker.Lookup(id)
		if !ok {
			return false, nil
		}
		if cur.LaunchKey != key || !cur.InitialLaunch {
			return false, ErrRunChanged
		}
		info = cur
		return true, nil
	})
	if timedOut {
		return broker.Info{}, fmt.Errorf("managed terminal start not confirmed: %w", err)
	}
	return info, err
}

func sshStartTerminal(ctx context.Context, h config.Host, req TerminalStart) (TerminalStarted, error) {
	ack, err := runSSHPeerJSON(ctx, h, peerActionTimeout, "start managed terminal", req, 1024, "serve", "--start-terminal")
	if err != nil {
		return TerminalStarted{}, err
	}
	var started TerminalStarted
	if json.Unmarshal(ack, &started) != nil {
		return TerminalStarted{}, ErrDeliveryUnknown
	}
	return started, nil
}

func (s *Service) ServeTerminalStart(ctx context.Context, in io.Reader, out io.Writer) error {
	if err := s.requirePeerPolicy(ScopeSessionLifecycle); err != nil {
		return err
	}
	var req TerminalStart
	if err := decodeStrictJSON(in, 64<<10, &req); err != nil {
		return err
	}
	started, err := s.StartTerminal(ctx, req)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(started)
}
