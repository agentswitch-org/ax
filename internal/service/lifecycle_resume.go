package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

// A journal observation can veto a start, never authorize a visit or input.
// Recheck by saved UUID: a CLI or Web request need not carry the picker row.
func checkResumeObservation(ctx context.Context, m mux.Multiplexer, inv *mux.Inventory, rows []session.Session, row session.Session, probe ompViewProbe) error {
	if localOMP(row) && ompViews(ctx, m, inv, rows, row.Dir, probe).ViewOnly(row) {
		return ErrObservedOnly
	}
	return nil
}

// CheckResumeObservation also applies to a mux re-exec that deliberately
// skips focusing its own pane. A launch tag doesn't override a native writer.
func (b *OpenBatch) CheckResumeObservation(ctx context.Context, row session.Session) error {
	if !localOMP(row) {
		return nil
	}
	inv, err := b.Inventory()
	if err != nil {
		return err
	}
	return checkResumeObservation(ctx, b.Mux, inv, b.Sessions, row, muxOMPSavedSession)
}

// A permission restart must be able to check the saved source while the
// original owner is still running. Only the ownership checks require exit.
func checkResumeSource(h config.Harness, row session.Session) error {
	if row.ObservedOnly {
		return ErrObservedOnly
	}
	if row.AmbiguousHistory {
		return fmt.Errorf("%w: multiple saved histories for %q; select a single store in your harness configuration", ErrAmbiguousID, row.ID)
	}
	if row.Host != "" || row.NonAgent || row.LivePane != "" || adopt.IsNativeID(row.ID) || adopt.IsNonAgentID(row.ID) {
		return fmt.Errorf("%w: not a saved local Session", ErrInvalidInput)
	}
	return harness.ResumeSupported(h, row)
}

// CheckResume checks a saved local Session before placement or exec. The
// eventual process still has to claim ownership, even after a clean check.
func CheckResume(h config.Harness, row session.Session) error {
	if err := checkResumeSource(h, row); err != nil {
		return err
	}
	if _, managed, err := LocalManaged(row); err != nil {
		return err
	} else if managed {
		return errors.New("Session is already managed; refusing to resume a duplicate")
	}
	if err := harness.CheckAttachBusy(h, row); err != nil {
		return err
	}
	if err := live.CheckIdle(row.ID); err != nil {
		return fmt.Errorf("session is live in another terminal; refusing to open a duplicate: %w", err)
	}
	// A supervisor may have claimed the ID but not published a route yet.
	// Never hold this probe through exec or a synchronous detached start.
	release, err := live.Claim(row.ID)
	if err != nil {
		return err
	}
	release()
	return nil
}

// AttachSelection keeps the exact managed fast path separate from transcript
// lookup. An OMP re-exec with a pinned file must verify that file on disk.
type AttachSelection struct {
	Row      session.Session
	Sessions []session.Session
	Found    bool
}

func ResolveAttach(cfg config.Config, id, launcherID, file string) (AttachSelection, error) {
	if err := localKey(id); err != nil {
		return AttachSelection{}, err
	}
	var rows []session.Session
	if file != "" && launcherID == id {
		rows = session.Index(cfg)
	} else {
		rows = InputSessions(cfg, id)
	}
	row, err := matchSession(rows, id, session.Key)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return AttachSelection{}, err
	}
	result := AttachSelection{Sessions: rows, Found: row != nil}
	if row != nil {
		result.Row = *row
	} else {
		result.Row.ID = id
	}
	if file != "" && launcherID == result.Row.ID && (!localOMP(result.Row) || result.Row.File != file) {
		return AttachSelection{}, fmt.Errorf("omp transcript for %q changed before resume", result.Row.ID)
	}
	info, managed, err := LocalManaged(result.Row)
	if managed {
		result.Row.Managed, result.Row.ManagedRunID, result.Row.ManagedRun = true, info.RunID, nil
		result.Sessions = nil
	}
	return result, err
}

// InputSessions avoids indexing the entire store for an exact routed owner.
// Keep the generation on the row for revalidation before attach or send.
func InputSessions(cfg config.Config, id string) []session.Session {
	if !mux.IsRawPaneTarget(id) && !adopt.IsNonAgentID(id) {
		if info, ok := broker.LookupRouted(id); ok {
			return []session.Session{{
				Details: session.Details{ID: info.ID, Harness: info.Harness, Dir: info.Dir},
				Format:  info.Format, Managed: true, ManagedRunID: info.RunID, ManagedRun: &info,
			}}
		}
	}
	return session.Index(cfg)
}

// VerifyManagedPeer checks the fresh one-hop report, not the SSH process.
func VerifyManagedPeer(host config.Host, row session.Session, nodeID string, rep wire.Report) error {
	if !ValidPeerReportVersion(rep) {
		return fmt.Errorf("cannot verify managed Session on %q; refresh before retrying", host.Name)
	}
	if host.Name == "" || host.Name != row.Host || nodeID == "" || nodeID != rep.NodeID || !row.Managed || row.ManagedRunID == "" {
		return ErrManagedChanged
	}
	found := false
	for _, current := range rep.Sessions {
		if current.ID != row.ID {
			continue
		}
		if found || !current.Managed || current.ObservedOnly || current.State != state.Live || current.ManagedRunID != row.ManagedRunID ||
			peerHarnessName(current.Harness) != row.Harness {
			return ErrManagedChanged
		}
		found = true
	}
	if !found {
		return ErrManagedChanged
	}
	return nil
}

// HerdrViewer finds a verified Core client instead of launching a second
// harness when an interactive tmux caller visits a live Herdr terminal.
func HerdrViewer(cfg config.Config, row session.Session) ([]string, error) {
	if row.Host != "" || os.Getenv("TMUX") == "" || mux.EffectiveName(cfg.Mux) != "tmux" {
		return nil, nil
	}
	entry, ok := live.Snapshot()[row.ID]
	if !ok {
		return nil, nil
	}
	return mux.HerdrAttachClient(row.ID, entry)
}

func sshViewerTitle(row session.Session, backend string) string {
	clean := func(text string) string {
		return strings.TrimSpace(strings.Join(strings.FieldsFunc(text, unicode.IsControl), " "))
	}
	label := cmp.Or(clean(row.Name), clean(row.Title), clean(row.ID))
	title := clean(view.WindowTitle(row, backend)) + " · " + view.Clip(label, 48)
	if strings.HasPrefix(title, "-") {
		title = "ssh " + title
	}
	return title
}

// OpenSessionWindow places a rendered terminal command. An interactive SSH
// visit must not split or restore a remembered remote Target in Tern or Rex.
func OpenSessionWindow(cfg config.Config, m mux.Multiplexer, row session.Session, host config.Host, req mux.AgentPlacement, location mux.Location, group string, focus bool) error {
	if row.ObservedOnly {
		return ErrObservedOnly
	}
	if req.Agent != session.Key(row) || host.Name != row.Host {
		return errors.New("Session changed; refresh and select it again")
	}
	if row.Managed || row.ManagedRunID != "" || row.ManagedRun != nil {
		return ErrManagedChanged
	}
	if focus && row.Host != "" {
		handled, err := mux.VisitTernSSH(m, req.Agent, sshViewerTitle(row, "tern"), req.Dir, req.Command, req.Endpoint)
		if !handled {
			handled, err = mux.VisitRexSSH(m, req.Agent, sshViewerTitle(row, "rex"), req.Dir, req.Command, req.Endpoint)
		}
		if !handled && location.WindowID == "" {
			handled, err = mux.VisitTmuxSSHPopup(m, req.Agent, req.Dir, req.Command, req.Endpoint)
		}
		if handled {
			return err
		}
	}
	if location.WindowID != "" {
		return restoreSessionWindow(m, location, req, focus)
	}
	if focus {
		group = mux.CallerTarget(m, cfg, group)
	}
	title := view.WindowTitle(row, mux.EffectiveMuxName(cfg))
	if opener, ok := m.(mux.EndpointOpener); ok && req.Endpoint != "" {
		return opener.OpenWithEndpoint(req.Dir, title, req.Command, req.Agent, group, req.Endpoint, focus)
	}
	return m.Open(req.Dir, title, req.Command, req.Agent, group, focus)
}

func restoreSessionWindow(m mux.Multiplexer, dst mux.Location, req mux.AgentPlacement, focus bool) error {
	restorer, ok := m.(mux.WindowRestorer)
	if !ok {
		return fmt.Errorf("%w: Client cannot restore a Location", ErrInvalidInput)
	}
	req.Title = dst.Window
	return restorer.RestoreWindow(dst, req, focus)
}

// SSHPane refuses ambiguity, including an untagged harness in the same
// directory. A linked window may expose the same pane more than once.
func SSHPane(panes []mux.Pane, s session.Session, pid int) (string, error) {
	var target string
	unknown := false
	for _, p := range panes {
		if p.Managed && p.SessionID == s.ID {
			return "", ErrManagedChanged
		}
		if (localOMP(s) || mux.IsOMPPane(p)) && !mux.VerifiedOMP(p, s.ID) {
			continue
		}
		if p.SessionID != s.ID && (pid == 0 || pid != p.PID) {
			if p.SessionID == "" && p.Cwd != "" && s.Dir != "" && filepath.Clean(p.Cwd) == filepath.Clean(s.Dir) && (p.Cmd == s.Harness || p.Agent == s.Harness) {
				unknown = true
			}
			continue
		}
		if pid != 0 && p.PID != pid || p.SessionID != "" && p.SessionID != s.ID {
			return "", fmt.Errorf("live process and pane identities disagree; refusing to reconnect")
		}
		if target != "" && target != p.ID {
			return "", fmt.Errorf("multiple tmux panes match; refusing to choose one")
		}
		target = p.ID
	}
	if target == "" && (pid != 0 || unknown) {
		return "", fmt.Errorf("cannot identify the running harness's tmux pane; refusing to start another process")
	}
	return target, nil
}
