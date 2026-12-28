package mux

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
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
type sshViewer struct {
	Key, Endpoint string
	Block         string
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
	m, _ = unwrapCompositeMember(m, "tern")
	t, ok := m.(ternMux)
	if !ok || t != currentTern() {
		return false, nil
	}
	return true, axdir.WithLock(filepath.Join(axdir.State("locations"), "tern.lock"), func() error {
		s, err := t.snapshot()
		if err != nil {
			return err
		}
		attach, err := verifiedSSHAttach("Tern", key, dir, command, endpoint)
		if err != nil {
			return err
		}
		return t.viewSSH(s, key, title, dir, endpoint, attach)
	})
}

type sshAttach struct {
	host         config.Host
	id           string
	fields, argv []string
}

func (a sshAttach) matches(argv []string) bool {
	if len(argv) <= len(a.fields) {
		return false
	}
	if !slices.Equal(argv[:len(a.fields)], a.fields) {
		if len(a.fields) == 0 || filepath.Base(a.fields[0]) != a.fields[0] {
			return false
		}
		bin, err := exec.LookPath(a.fields[0])
		if err != nil {
			return false
		}
		abs, err := filepath.Abs(bin)
		if err != nil || argv[0] != abs || !slices.Equal(argv[1:len(a.fields)], a.fields[1:]) {
			return false
		}
	}
	run, ok := remoteAttachIdentity(argv[len(a.fields):], a.host, a.id)
	// A generation-pinned AX client is never a native focus destination.
	return ok && run == ""
}

// Validate against the current host config under the launch lock. Neither
// an endpoint fingerprint alone nor a matching prefix proves the Session.
func verifiedSSHAttach(mux, key, dir, command, endpoint string) (sshAttach, error) {
	host, id, ok := strings.Cut(key, "/")
	if !ok || hostreg.ValidateName(host) != nil || axdir.ValidateSessionID(id) != nil || endpoint == "" {
		return sshAttach{}, errors.New("select a host-qualified Session with a verified SSH endpoint")
	}
	cfg, err := config.Load()
	if err != nil {
		return sshAttach{}, err
	}
	h, found := findHost(hostreg.Merge(cfg.Hosts), host)
	if !found {
		return sshAttach{}, fmt.Errorf("host %q was removed; refresh Sessions", host)
	}
	fields, ep, valid := ResolveHostTransport(h, dir)
	if !valid || ep != endpoint {
		return sshAttach{}, fmt.Errorf("SSH endpoint for %q changed; refresh Sessions", key)
	}
	if filepath.Base(fields[0]) != "ssh" || h.RawArgv {
		return sshAttach{}, fmt.Errorf("%s remote visits require an SSH transport", mux)
	}
	argv, literal := shell.DirectLiteralCommand(command)
	a := sshAttach{host: h, id: id, fields: fields, argv: argv}
	if !literal || !a.matches(argv) {
		return sshAttach{}, fmt.Errorf("cannot verify SSH attach command for %q", key)
	}
	return a, nil
}

func sshViewerPath(mux, scope, key, endpoint string) string {
	digest := sha256.Sum256([]byte(scope + "\x00" + key + "\x00" + endpoint))
	return axdir.StatePath(mux+"-ssh", fmt.Sprintf("%x.json", digest))
}

func (t ternMux) reuseSSHViewer(s *ternSnapshot, key, endpoint string, a sshAttach) (bool, error) {
	path := sshViewerPath("tern", t.scope(), key, endpoint)
	var v sshViewer
	if err := axdir.ReadJSON(path, &v); err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read Tern SSH viewer: %w", err)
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
				return started.Equal(v.Started) && a.matches(args), nil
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
				return true, err
			} else if ok {
				return true, t.blockAction("focus", raw)
			}
		}
	}
	return false, nil
}

func reuseTernDirectSSH(m Multiplexer, key, dir, command, endpoint string) (bool, error) {
	if TernPicker() || DetectedName() != "tern" {
		return false, nil
	}
	m, _ = unwrapCompositeMember(m, "tern")
	t, ok := m.(ternMux)
	if !ok || t != currentTern() {
		return false, nil
	}
	var reused bool
	lockErr := axdir.WithLock(filepath.Join(axdir.State("locations"), "tern.lock"), func() error {
		s, err := t.snapshot()
		if err != nil {
			return err
		}
		a, err := verifiedSSHAttach("Tern", key, dir, command, endpoint)
		if err != nil {
			if strings.Contains(err.Error(), "require an SSH transport") {
				return nil
			}
			reused = true
			return err
		}
		reused, err = t.reuseSSHViewer(s, key, endpoint, a)
		return err
	})
	return reused, lockErr
}

func recordTernDirectSSH(m Multiplexer, key, dir, command, endpoint string) {
	if TernPicker() || DetectedName() != "tern" || endpoint == "" {
		return
	}
	m, _ = unwrapCompositeMember(m, "tern")
	t, ok := m.(ternMux)
	if !ok || t != currentTern() {
		return
	}
	if _, err := verifiedSSHAttach("Tern", key, dir, command, endpoint); err != nil {
		return
	}
	pid := os.Getpid()
	started := live.ProcessStartedAt(pid)
	if pid <= 1 || started.IsZero() {
		return
	}
	_ = axdir.WithLock(filepath.Join(axdir.State("locations"), "tern.lock"), func() error {
		s, src, err := t.directSnapshot()
		if err != nil {
			return err
		}
		return axdir.WriteJSON(sshViewerPath("tern", t.scope(), key, endpoint), sshViewer{
			Key: key, Endpoint: endpoint, Block: s.paneID(src.Block), PID: pid, Started: started,
		})
	})
}

func (t ternMux) viewSSH(s *ternSnapshot, key, title, dir, endpoint string, a sshAttach) error {
	argv := a.argv
	// Two aliases can have identical SSH argv. Only a record from a confirmed
	// launch in this window can authorize reuse, never the title or argv alone.
	// Always reuse an existing verified viewer across this Tern window before
	// attempting split handoff or creating a new tab.
	path := sshViewerPath("tern", t.scope(), key, endpoint)
	if reused, err := t.reuseSSHViewer(s, key, endpoint, a); reused || err != nil {
		return err
	}
	if TernPicker() {
		if req, ok := prepareSplitPeerAttach(a); ok {
			before, src, err := t.pickerSnapshot()
			if err != nil {
				return err
			}
			_, picker := before.shownBlock()
			origin := picker.PIP.Owner
			tiled := before.tiledBlocks(src)
			if len(tiled) >= 2 && slices.Contains(tiled, origin) {
				p := t.managedProcess(origin)
				if p.Child.PID > 1 && p.Foreground.PID > 1 && p.Group == p.Foreground.PID {
					handled, fgPID, err := trySplitPeerAttach(splitOrigin{
						Mux:     "tern",
						Server:  t.socket,
						Window:  t.window,
						Origin:  ternID(origin),
						RootPID: p.Child.PID,
						FgPID:   p.Foreground.PID,
					}, req, splitHandoffHooks{
						Revalidate: func() error {
							cur, current, err := t.pickerSnapshot()
							if err != nil || current != src || cur.instance != before.instance {
								return errViewerChanged
							}
							_, b := cur.shownBlock()
							if b.PIP.Owner != origin || !slices.Equal(tiled, cur.tiledBlocks(src)) {
								return errViewerChanged
							}
							now := t.managedProcess(origin)
							if now.Child.PID != p.Child.PID || now.Foreground.PID != p.Foreground.PID || now.Group != p.Group {
								return errViewerChanged
							}
							return nil
						},
						Confirm: func(viewerPID int) error {
							after, current, err := t.pickerSnapshot()
							if err != nil || current != src || after.instance != before.instance {
								return errors.New("Tern split handoff not confirmed; inspect split before retrying")
							}
							_, b := after.shownBlock()
							if b.PIP.Owner != origin {
								return errors.New("Tern split handoff not confirmed; inspect split before retrying")
							}
							now := t.managedProcess(origin)
							if now.Child.PID != p.Child.PID || now.Foreground.PID != viewerPID || now.Group != viewerPID {
								return errors.New("Tern split viewer not confirmed; inspect split before retrying")
							}
							return nil
						},
					})
					if handled {
						if err != nil {
							return err
						}
						if started := live.ProcessStartedAt(fgPID); !started.IsZero() {
							_ = axdir.WriteJSON(path, sshViewer{Key: key, Endpoint: endpoint, Block: before.paneID(origin), PID: fgPID, Started: started})
						}
						return nil
					}
				}
			}
		}
	}

	if err := ternName(title); err != nil {
		return err
	}
	origin, _, err := s.find(s.instance + "-" + s.origin)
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
	v := sshViewer{Key: key, Endpoint: endpoint, Block: block, PID: pid, Started: live.ProcessStartedAt(pid)}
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
	checkNew := func() (bool, error) {
		curPID := t.foregroundGroup(context.Background(), raw)
		if curPID != v.PID {
			return false, nil
		}
		started, curArgs := live.ProcessStartedAt(curPID), processArgvFn(curPID)
		if started.IsZero() || len(curArgs) == 0 {
			return false, errors.New("cannot verify the Tern SSH foreground process; refresh Sessions")
		}
		return started.Equal(v.Started) && a.matches(curArgs), nil
	}
	if ok, err := checkNew(); err != nil {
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
