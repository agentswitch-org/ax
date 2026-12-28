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
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

// The caller must be the configured Rex member, not a probed server or a
// replacement at the same socket. Resolve its source again under the placement
// lock: the picker layer is not a launch destination.
func rexViewerSource(m Multiplexer) (rexMux, Inventory, error) {
	m, _ = unwrapCompositeMember(m, "rex")
	r, ok := m.(rexMux)
	if !ok || !r.isViewerCaller() {
		return rexMux{}, Inventory{}, errors.New("cannot verify the calling Rex server; reopen AgentSwitch in the source window")
	}
	inv, err := r.Inventory()
	if err != nil {
		return rexMux{}, Inventory{}, err
	}
	if inv.OriginPane != r.origin || inv.Origin.Instance != r.generation || !inv.Origin.IsTarget() {
		return rexMux{}, Inventory{}, errRexDestination
	}
	return r, inv, nil
}

func (r rexMux) isViewerCaller() bool {
	if !r.Active() || !rexNativeID(r.origin, "block") {
		return false
	}
	current := currentRex()
	return r.generation == current.generation && r.scope() == current.scope() && r.caller == current.caller && r.origin == current.origin
}

// Use a direct argv, never a shell command or an AX agent placement. On
// macOS a login terminal otherwise reports login rather than the client PID.
func (r rexMux) launchViewer(inv Inventory, title, dir string, argv []string, env map[string]any) (Pane, error) {
	if utf8.RuneCountInString(title) > 128 {
		title = strings.TrimSpace(string([]rune(title)[:128]))
	}
	if err := rexPlaceName(title); err != nil {
		return Pane{}, err
	}
	if dir != "" && !config.DirExists(dir) {
		return Pane{}, errors.New("Rex viewer directory is no longer available")
	}
	if env == nil {
		env = make(map[string]any)
	}
	env["TMUX"], env["TMUX_PANE"], env["AX_SESSION_ID"], env["AX_REX_ORIGIN"] = nil, nil, nil, nil
	layout := rexShellLayout(map[string]any{
		"command": argv, "shell": "none", "login": false, "cwd": dir, "env": env,
	})
	parent := inv.Origin
	parent.WindowID, parent.Window = "", ""
	if err := r.checkPickerFocus(inv.Origin); err != nil {
		return Pane{}, err
	}
	loc, id, err := r.launchRex(parent, title, layout)
	if err != nil {
		return Pane{}, err
	}
	if _, exists := inv.Windows[loc.Key()]; exists {
		return Pane{}, errRexLaunch
	}
	for _, p := range inv.Panes {
		if p.ID == id {
			return Pane{}, errRexLaunch
		}
	}
	var proc struct{ Foreground rexProcess }
	if err := r.call("block.method", map[string]string{"session_id": loc.SessionID, "block_id": id, "method": "process"}, &proc); err != nil {
		return Pane{}, fmt.Errorf("Rex created %s but could not verify its foreground: %w", id, err)
	}
	fg := proc.Foreground
	if fg.PID <= 1 || fg.UID != os.Getuid() || fg.Name != filepath.Base(argv[0]) {
		return Pane{}, errors.New("cannot verify the new Rex viewer process; inspect the window before retrying")
	}
	return Pane{Location: loc, ID: id, PID: fg.PID, Cmd: fg.Name}, nil
}

func (r rexMux) focusViewer(p Pane) error {
	if err := r.guard(context.Background(), p, "observe", "", nil); err != nil {
		return err
	}
	_, err := r.focusAt(p.Location, p.ID)
	return err
}

const rexViewerPrefix = "ax-rex-"

func visitRexTmux(m Multiplexer, selected *Inventory, socket string, target Pane, cond string) error {
	return rexPlaceLock(func() error {
		r, inv, err := rexViewerSource(m)
		if err != nil {
			return err
		}
		if selected.memberScopes["rex"] != inv.Scope || !sameRexViewerOrigin(selected, inv) {
			return errors.New("Rex source changed; refresh Locations")
		}
		// A routed OMP can switch conversations without changing tmux's
		// pane PID, command or launch tag while we wait for the Rex lock.
		if target.Agent == "omp" && target.SessionVerified && !VerifiedOMP(target, target.SessionID) {
			return errors.New("tmux OMP Session changed; refresh and retry")
		}
		// A linked tmux window may occur in multiple source sessions. Retain
		// the exact source ID, and distinguish viewers in other Rex sessions.
		parent := sha256.Sum256([]byte(inv.Origin.ParentKey()))
		prefix := fmt.Sprintf("%s%s-%x-", rexViewerPrefix, target.Location.SessionID[1:], parent[:8])
		var existing Pane
		_, err = tmuxViewerBlock(socket, target, cond, prefix, func(pid int) (string, error) {
			for _, p := range inv.Panes {
				if p.PID == pid && !p.Dead && p.Location.ParentKey() == inv.Origin.ParentKey() &&
					normalizeExecBase(p.Cmd) == "tmux" && p.Agent == "" && p.SessionID == "" {
					existing = p
					return p.ID, nil
				}
			}
			return "", errors.New("cannot verify the existing Rex tmux viewer; refresh Locations")
		})
		if err != nil {
			return err
		}
		if existing.ID != "" {
			return r.focusViewer(existing)
		}
		path, err := tmuxExecutable()
		if err != nil {
			return err
		}
		args, viewer := tmuxViewerArgs(socket, target, cond, prefix)
		p, err := r.launchViewer(inv, "tmux "+target.Location.DisplayPath(), "", append([]string{path}, args...), nil)
		if err != nil {
			return err
		}
		if err := waitForTmuxViewer(socket, viewer, p.PID); err != nil {
			return err
		}
		return r.focusViewer(p)
	})
}

func sameRexViewerOrigin(selected *Inventory, fresh Inventory) bool {
	// Composite discovery may have redirected Origin through a hidden viewer.
	id := wrapComposite("rex", fresh.OriginPane)
	loc := wrapCompositeLocation("rex", fresh.Origin)
	for _, panes := range [][]Pane{selected.Panes, selected.viewerPanes} {
		for _, p := range panes {
			if p.ID == id && !p.Dead && p.Location.Key() == loc.Key() {
				return true
			}
		}
	}
	return false
}

func (r rexMux) resolveRexSSHAttach(key, dir, command, endpoint string) (sshAttach, string, error) {
	a, err := verifiedSSHAttach("Rex", key, dir, command, endpoint)
	if err != nil {
		return sshAttach{}, "", err
	}
	if dir != "" || HostTransportUsesRelativePaths(a.host) {
		dir, err = filepath.Abs(dir)
		if err != nil {
			return sshAttach{}, "", err
		}
	}
	// Rex resolves a bare executable on the server's PATH and reports
	// an absolute argv[0]. Pin the caller's resolution before dispatch.
	bin := a.argv[0]
	if filepath.Base(bin) == bin {
		bin, err = exec.LookPath(bin)
		if err != nil {
			return sshAttach{}, "", err
		}
	} else if !filepath.IsAbs(bin) {
		bin = filepath.Join(dir, bin)
	}
	a.argv[0], a.fields[0] = bin, bin
	return a, dir, nil
}

func (r rexMux) reachableOtherSSHSessions(inv Inventory) []string {
	var explicit, owner string
	if r.caller != r.origin {
		explicit = os.Getenv("AX_REX_CLIENT")
		if explicit != "" && !rexNativeID(explicit, "client") {
			return nil
		}
	} else {
		explicit = os.Getenv("REX_CLIENT")
		if explicit != "" && !rexNativeID(explicit, "client") {
			explicit = ""
		}
		if _, w, err := r.placeView(inv.Origin); err == nil {
			for _, layer := range w.Layers {
				for _, b := range layer.Blocks {
					if b.ID == r.origin {
						owner = b.Owner
					}
				}
			}
		}
	}
	var reply struct{ Clients []rexPlaceClient }
	if err := r.call("client.list", nil, &reply); err != nil {
		return nil
	}
	app, err := rexSelectClient(reply.Clients, inv.Origin.SessionID, owner, explicit)
	if err != nil || app == "" {
		return nil
	}
	otherAppOn := func(sid string) bool {
		for _, c := range reply.Clients {
			if c.Info.Kind == "app" && c.State == "connected" && c.ID != app && slices.Contains(c.Sessions, sid) {
				return true
			}
		}
		return false
	}
	seen := map[string]bool{inv.Origin.SessionID: true}
	var out []string
	for _, rec := range inv.Windows {
		sid := rec.Location.SessionID
		if sid == "" || seen[sid] || rec.Location.Instance != inv.Origin.Instance {
			continue
		}
		seen[sid] = true
		if !otherAppOn(sid) {
			out = append(out, sid)
		}
	}
	slices.Sort(out)
	return out
}

func (r rexMux) findExistingSSHViewer(inv Inventory, a sshAttach, key, endpoint string) (Pane, error) {
	checkSession := func(parent Location) (Pane, error) {
		path := sshViewerPath("rex", parent.ParentKey(), key, endpoint)
		var v sshViewer
		if err := axdir.ReadJSON(path, &v); err != nil {
			if os.IsNotExist(err) {
				return Pane{}, nil
			}
			return Pane{}, fmt.Errorf("read Rex SSH viewer: %w", err)
		}
		if v.Key != key || v.Endpoint != endpoint {
			return Pane{}, nil
		}
		scoped := inv
		scoped.Origin = parent
		return v.rexBlock(scoped, a)
	}
	if p, err := checkSession(inv.Origin); err != nil || p.ID != "" {
		return p, err
	}
	for _, sid := range r.reachableOtherSSHSessions(inv) {
		parent := Location{Instance: inv.Origin.Instance, SessionID: sid}
		if p, err := checkSession(parent); err != nil || p.ID != "" {
			return p, err
		}
	}
	return Pane{}, nil
}

func reuseRexDirectSSH(m Multiplexer, key, dir, command, endpoint string) (bool, error) {
	if RexPicker() || DetectedName() != "rex" {
		return false, nil
	}
	var reused bool
	lockErr := rexPlaceLock(func() error {
		r, inv, err := rexViewerSource(m)
		if err != nil {
			return nil
		}
		a, _, err := r.resolveRexSSHAttach(key, dir, command, endpoint)
		if err != nil {
			if strings.Contains(err.Error(), "require an SSH transport") {
				return nil
			}
			reused = true
			return err
		}
		p, err := r.findExistingSSHViewer(inv, a, key, endpoint)
		if err != nil {
			reused = true
			return err
		}
		if p.ID != "" {
			reused = true
			return r.focusViewer(p)
		}
		return nil
	})
	return reused, lockErr
}

func recordRexDirectSSH(m Multiplexer, key, dir, command, endpoint string) {
	if RexPicker() || DetectedName() != "rex" || endpoint == "" {
		return
	}
	pid := os.Getpid()
	started := live.ProcessStartedAt(pid)
	if pid <= 1 || started.IsZero() {
		return
	}
	_ = rexPlaceLock(func() error {
		r, inv, err := rexViewerSource(m)
		if err != nil {
			return err
		}
		if _, _, err := r.resolveRexSSHAttach(key, dir, command, endpoint); err != nil {
			return err
		}
		return axdir.WriteJSON(sshViewerPath("rex", inv.Origin.ParentKey(), key, endpoint), sshViewer{
			Key: key, Endpoint: endpoint, Block: inv.OriginPane, PID: pid, Started: started,
		})
	})
}

// VisitRexSSH handles explicit peer visits only from inside Rex. Once Rex
// owns the visit, errors must not fall through to a second launch or restore.
func VisitRexSSH(m Multiplexer, key, title, dir, command, endpoint string) (bool, error) {
	if DetectedName() != "rex" {
		return false, nil
	}
	return true, rexPlaceLock(func() error {
		r, inv, err := rexViewerSource(m)
		if err != nil {
			return err
		}
		a, resolvedDir, err := r.resolveRexSSHAttach(key, dir, command, endpoint)
		if err != nil {
			return err
		}
		dir = resolvedDir
		// Always reuse an existing verified SSH viewer across reachable
		// same-client Rex sessions before attempting split handoff or creating
		// a new tab.
		if p, err := r.findExistingSSHViewer(inv, a, key, endpoint); err != nil {
			return err
		} else if p.ID != "" {
			return r.focusViewer(p)
		}
		path := sshViewerPath("rex", inv.Origin.ParentKey(), key, endpoint)
		if RexPicker() {
			if req, ok := prepareSplitPeerAttach(a); ok {
				pr, args, claimed, perr := rexPopupArgs(m)
				if claimed {
					if perr != nil {
						return perr
					}
					handled, block, fgPID, serr := pr.tryPopupPeerAttach(args, req)
					if handled {
						if serr != nil {
							return serr
						}
						if started := live.ProcessStartedAt(fgPID); !started.IsZero() {
							_ = axdir.WriteJSON(path, sshViewer{Key: key, Endpoint: endpoint, Block: block, PID: fgPID, Started: started})
						}
						return nil
					}
				}
			}
		}
		p, err := r.launchViewer(inv, title, dir, a.argv, nil)
		if err != nil {
			return err
		}
		v := sshViewer{Key: key, Endpoint: endpoint, Block: p.ID, PID: p.PID, Started: live.ProcessStartedAt(p.PID)}
		if v.Started.IsZero() || !slices.Equal(processArgvFn(p.PID), a.argv) {
			return errors.New("cannot verify the new Rex SSH process; inspect the window before retrying")
		}
		if err := axdir.WriteJSON(path, v); err != nil {
			return fmt.Errorf("Rex opened the SSH viewer but could not record it: %w", err)
		}
		return r.focusViewer(p)
	})
}

// An identical title, destination or argv can belong to another host alias.
// Reuse only the recorded native block and original process incarnation.
func (v sshViewer) rexBlock(inv Inventory, a sshAttach) (Pane, error) {
	for _, p := range inv.Panes {
		if p.ID != v.Block || p.Dead {
			continue
		}
		if p.PID <= 1 || p.Location.ParentKey() != inv.Origin.ParentKey() || p.Agent != "" || p.SessionID != "" {
			return Pane{}, errors.New("cannot verify the existing Rex SSH viewer; refresh Sessions")
		}
		if p.PID != v.PID {
			return Pane{}, nil
		}
		started, argv := live.ProcessStartedAt(p.PID), processArgvFn(p.PID)
		if started.IsZero() || len(argv) == 0 {
			return Pane{}, errors.New("cannot verify the Rex SSH foreground; refresh Sessions")
		}
		if !started.Equal(v.Started) {
			return Pane{}, nil
		}
		if p.Cmd != "ssh" || !a.matches(argv) {
			return Pane{}, errors.New("Rex SSH command changed; inspect the existing viewer before retrying")
		}
		return p, nil
	}
	if !inv.Complete {
		return Pane{}, errors.New("Rex inventory incomplete; cannot exclude a live SSH viewer")
	}
	return Pane{}, nil
}
