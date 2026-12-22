package mux

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
)

// A viewer is not a local Session or a placement. Keep its identity out of
// the pane tags and restore history, and never persist SSH command arguments.
type ternSSHViewer struct {
	Key, Endpoint string
	Block         string // includes daemon generation and window
	PID           int
	Started       time.Time
}

// VisitTernSSH handles an explicit remote visit only in the calling Tern
// window. A probed daemon or a Tern terminal outside the configured mux set
// is not a destination. The bool reports whether this is a Tern visit.
func VisitTernSSH(m Multiplexer, key, title, dir, command, endpoint string) (bool, error) {
	if DetectedName() != "tern" {
		return false, nil
	}
	if c, ok := m.(*compositeMux); ok {
		member, _ := c.memberByName("tern")
		m = member.backend
	}
	t, ok := m.(ternMux)
	if !ok || t != currentTern() {
		return false, nil
	}
	host, id, ok := strings.Cut(key, "/")
	if !ok || hostreg.ValidateName(host) != nil || axdir.ValidateSessionID(id) != nil || endpoint == "" {
		return true, errors.New("select a host-qualified Session with a verified SSH endpoint")
	}
	return true, axdir.WithLock(filepath.Join(axdir.State("locations"), "tern.lock"), func() error {
		s, err := t.snapshot()
		if err != nil {
			return err
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		for _, h := range hostreg.Merge(cfg.Hosts) {
			if h.Name != host {
				continue
			}
			fields, ep, valid := ResolveHostTransport(h, dir)
			if !valid || ep != endpoint {
				return fmt.Errorf("SSH endpoint for %q changed; refresh Sessions", key)
			}
			if filepath.Base(fields[0]) != "ssh" || h.RawArgv {
				return errors.New("Tern remote visits require an SSH transport")
			}
			matches := func(argv []string) bool {
				return len(argv) > len(fields) && slices.Equal(argv[:len(fields)], fields) && remoteAttachTailMatchesSlice(argv[len(fields):], h, id)
			}
			argv, literal := shell.DirectLiteralCommand(command)
			if !literal || !matches(argv) {
				return fmt.Errorf("cannot verify SSH attach command for %q", key)
			}
			return t.viewSSH(s, key, title, dir, ep, argv, matches)
		}
		return fmt.Errorf("host %q was removed; refresh Sessions", host)
	})
}

func (t ternMux) viewSSH(s *ternSnapshot, key, title, dir, endpoint string, argv []string, matches func([]string) bool) error {
	// Two aliases can have identical SSH argv. Only a record from a confirmed
	// launch in this window can authorize reuse, never the title or argv alone.
	digest := sha256.Sum256([]byte(t.scope() + "\x00" + key + "\x00" + endpoint))
	path := axdir.StatePath("tern-ssh", fmt.Sprintf("%x.json", digest))
	var v ternSSHViewer
	if err := axdir.ReadJSON(path, &v); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read Tern SSH viewer: %w", err)
	}
	// Check the foreground after the last inventory read, immediately before
	// focus. An unreadable process is not evidence that a viewer has exited.
	owns := func(block string) (bool, error) {
		pid := t.foregroundGroup(context.Background(), block)
		if pid > 1 && pid != v.PID {
			return false, nil
		}
		if pid > 1 {
			started, args := live.ProcessStartedAt(pid), processArgvFn(pid)
			if !started.IsZero() && len(args) != 0 {
				return started.Equal(v.Started) && matches(args), nil
			}
		}
		// Tern can retain an exited block without a foreground group. Only
		// definitive process loss permits replacement when inspection failed.
		if p, err := os.FindProcess(v.PID); err == nil {
			defer p.Release()
			if errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone) {
				return false, nil
			}
		}
		return false, errors.New("cannot verify the Tern SSH foreground process; refresh Sessions")
	}
	if v.Key == key && v.Endpoint == endpoint && v.PID > 1 && !v.Started.IsZero() {
		if _, b, err := s.find(v.Block); err == nil {
			raw := ternID(b.ID)
			if ok, err := owns(raw); err != nil {
				return err
			} else if ok {
				return t.blockAction("focus", raw)
			}
		}
	}

	if err := ternName(title); err != nil {
		return err
	}
	origin, _, err := s.find(s.instance + "-" + cmp.Or(os.Getenv("AX_ORIGIN_TERN_PANE"), os.Getenv("TERN_PANE")))
	if err != nil {
		return err
	}
	args := []string{"tab", origin.SessionID}
	if dir != "" {
		args = append(args, "--cwd", dir)
	}
	// Tern sets xterm-kitty in new blocks. Override it inside this block
	// only, before SSH negotiates its PTY with the remote server.
	args = append(args, "--")
	start := len(args)
	args = append(args, "/usr/bin/env", "TERM=xterm-256color")
	args = append(args, argv...)
	r, err := t.action("new", args...)
	if err != nil {
		return err
	}
	block := s.paneID(r.Block)
	if _, _, err := s.find(block); err == nil || r.Block == 0 || r.Tab == 0 || ternID(r.Session) != origin.SessionID {
		return errors.New("Tern did not confirm a new SSH viewer; inspect the tab before retrying")
	}
	if _, _, err := s.lookup(Location{Instance: s.instance, SessionID: origin.SessionID, WindowID: ternID(r.Tab)}); err == nil {
		return errors.New("Tern reported an existing tab instead of a new SSH viewer")
	}
	after, err := t.snapshot()
	if err != nil {
		return err
	}
	loc, _, err := after.find(block)
	if err != nil || loc.SessionID != origin.SessionID || loc.WindowID != ternID(r.Tab) {
		return errors.New("Tern SSH viewer changed during launch; inspect the tab before retrying")
	}
	raw := ternID(r.Block)
	pid, err := t.waitSSHProcess(raw, args[start:], argv)
	if err != nil {
		return err
	}
	v = ternSSHViewer{Key: key, Endpoint: endpoint, Block: block, PID: pid, Started: live.ProcessStartedAt(pid)}
	if v.Started.IsZero() {
		return errors.New("cannot verify Tern SSH process start time; inspect the tab before retrying")
	}
	if err := axdir.WriteJSON(path, v); err != nil {
		return fmt.Errorf("Tern opened the SSH viewer but could not record it: %w", err)
	}
	// Name only the newly confirmed tab. A user rename must survive reopen.
	if err := t.blockAction("rename", raw, title); err != nil {
		return fmt.Errorf("Tern opened the SSH viewer but could not name its tab: %w", err)
	}
	named, err := t.snapshot()
	if err != nil {
		return err
	}
	current, _, err := named.find(block)
	if err != nil || current.Key() != loc.Key() || current.Window != title {
		return errors.New("Tern SSH tab changed before focus; inspect the tab before retrying")
	}
	if ok, err := owns(raw); err != nil {
		return err
	} else if !ok {
		return errors.New("Tern SSH viewer changed before focus; inspect the tab before retrying")
	}
	return t.blockAction("focus", raw)
}

// env execs SSH in place. A not-yet-published group or the exact env
// command can be transient, but neither authorizes recording the viewer.
func (t ternMux) waitSSHProcess(block string, launch, ssh []string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	var pid int
	for ctx.Err() == nil {
		if group := t.foregroundGroup(ctx, block); group > 1 {
			if pid != 0 && group != pid {
				break
			}
			pid = group
			argv := processArgvFn(pid)
			if slices.Equal(argv, ssh) {
				return pid, nil
			}
			if len(argv) != 0 && !slices.Equal(argv, launch) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0, errors.New("cannot verify the new Tern SSH process; inspect the tab before retrying")
}
