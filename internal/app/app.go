package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/dirs"
	"github.com/agentswitch-org/ax/internal/finder"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/remap"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/search"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/google/uuid"
)

type Deps struct {
	Find finder.Finder
	Mux  mux.Multiplexer
	Dirs dirs.Source
}

type App struct {
	find finder.Finder
	mux  mux.Multiplexer
	dirs dirs.Source
}

func New(d Deps) App { return App{find: d.Find, mux: d.Mux, dirs: d.Dirs} }

func muxHasWindows(m mux.Multiplexer) bool {
	return m != nil && m.Active() && m.HasWindows()
}

func harnessByName(harnesses []config.Harness) map[string]config.Harness {
	byName := map[string]config.Harness{}
	for _, h := range harnesses {
		byName[h.Name] = h
	}
	return byName
}

func hostsByName(hosts []config.Host) map[string]config.Host {
	byName := map[string]config.Host{}
	for _, h := range hosts {
		byName[h.Name] = h
	}
	return byName
}

func (a App) Pick() {
	restore := logShellWarnings()
	err := a.find.Pick(finder.View{Load: a.loadPickView}, a.act)
	restore()
	if errors.Is(err, finder.ErrNoSessions) {
		hint := ""
		if config.InWSL() {
			hint = " In WSL, sessions started through the Windows CLI file under the Windows store; run 'ax config stores' to see every store ax indexes."
		}
		fmt.Fprintln(os.Stderr, "ax: no sessions found in this view. Start one with 'ax new' or 'ax claude \"your task\"'; use 'ax list --all' for archived local sessions or 'ax list --federated --all' for configured hosts."+hint)
		return
	}
	exitOnError(err, 1, "ax:")
}

func (a App) act(choice finder.Choice) error {
	cfg := choice.Config
	byName := harnessByName(cfg.Harnesses)
	hostByName := hostsByName(cfg.Hosts)
	if choice.New || choice.NewArgs {
		return a.newSession(cfg, choice)
	}
	if choice.Permissions != "" {
		return a.changePermissions(choice)
	}
	if len(choice.Picked) == 0 {
		return nil
	}

	var override *string
	if !choice.WithArgs {
		empty := ""
		override = &empty
	}

	single, windows := len(choice.Picked) == 1, muxHasWindows(a.mux)
	var windowFor func(session.Session, string) string
	failed := false
	fail := func(id, action string, err error) {
		reportAttachError(id, action, err)
		failed = true
	}
	var opened []string
	for _, s := range choice.Picked {
		if s.LivePane != "" {
			if single {
				if err := adopt.FocusNative(a.mux, s.ID, cfg.HarnessNames()); err != nil {
					fail(s.ID, "focus terminal", err)
				} else {
					recordOpened(s)
				}
			}
			continue
		}
		if s.Host == "" {
			s.ID = resolveIDFromSessions(s.ID, choice.Sessions)
		}
		key := session.Key(s)
		if slices.Contains(opened, key) {
			continue
		}
		if windowFor == nil {
			var err error
			windowFor, err = a.sessionWindows(cfg, choice.Sessions)
			if err != nil {
				fail(key, "read mux inventory", err)
				break
			}
		}
		if win := windowFor(s, ""); win != "" {
			if single {
				if err := a.focusSession(s, win); err != nil {
					fail(key, "focus pane", err)
				}
			}
			continue
		}
		if s.Host == "" {
			dir, err := a.resolveDir(cfg, s)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					if failed {
						break
					}
					return err
				}
				fail(key, "relink directory", err)
				continue
			}
			s.Dir = dir
		}
		if windows {
			if err := a.openSessionWindow(cfg, byName[s.Harness], hostByName[s.Host], s, key, override, single, choice.ResumeLocations[key]); err != nil {
				fail(key, "open window", err)
			} else {
				opened = append(opened, key)
			}
			continue
		}
		if s.Host != "" {
			cmd, err := remoteInteractiveCommand(hostByName[s.Host], attachArgs(s.ID, override)...)
			if err != nil {
				fail(key, "transport", err)
				continue
			}
			if single {
				recordOpened(s)
				execRemoteAttachFn(cmd)
			} else {
				fmt.Println(cmd)
			}
			continue
		}
		cmd := resumeCmd(byName[s.Harness], s, override)
		if err := localAttachPreflight(byName[s.Harness], s, cmd); err != nil {
			fail(s.ID, "attach", err)
			continue
		}
		if !single {
			fmt.Println(cmd)
		} else if err := execSessionFn(byName[s.Harness], s, override); err != nil {
			fail(s.ID, "resume", err)
		}
	}
	if failed {
		exitFn(1)
	}
	return nil
}

func recordOpened(s session.Session) {
	if err := meta.SaveOpened(session.Key(s), time.Now()); err != nil {
		axlog.Printf("record opening %s: %v", session.Key(s), err)
	}
}

func localAttachPreflight(h config.Harness, s session.Session, cmd string) error {
	if err := resumeSupported(h, s); err != nil {
		return err
	}
	if h.Format == "opencode" && s.Isolated && live.OpenCodeSessions()[s.ID] {
		return errors.New("OpenCode has this Session open but no Target was verified; refusing to launch a duplicate")
	}
	if h.Format == "antigravity" && live.AntigravityOpen(s.Database, s.ID) {
		return errors.New("Antigravity has this Session open but no pane was verified; refusing to launch a duplicate")
	}
	if h.Format == "grok" && live.ReadGrokOwners([]config.Harness{h}).Running(s.ID) {
		return errors.New("Grok has this Session open but no unique pane was verified; refusing to launch a duplicate")
	}
	if e, ok := live.Snapshot()[s.ID]; ok && live.Running(e) {
		return fmt.Errorf("session is live in another terminal; no multiplexer pane was found, refusing to open a duplicate")
	}
	if strings.TrimSpace(cmd) == "" {
		return fmt.Errorf("harness has no resume command")
	}
	return nil
}

func resumeSupported(h config.Harness, s session.Session) error {
	if h.Format == "claude" && s.Subagent {
		if s.Parent == "" {
			return fmt.Errorf("Claude subagent %s must be resumed from its parent session; the transcript does not identify the parent", s.ID)
		}
		return fmt.Errorf("Claude subagents resume within their parent session; open %s and ask Claude to resume agent %s", s.Parent, s.ID)
	}
	return nil
}

func reportAttachError(id, action string, err error) {
	fmt.Fprintf(os.Stderr, "ax: attach %s: %s: %v\n", id, action, err)
}

func (a App) loadPickView() finder.View {
	cfg, err := config.Load()
	if err != nil {
		return finder.View{Err: err}
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	db := models.Load()
	base := cfg
	sessions := pickerSessions(session.Index(cfg))
	remoteState := map[string]state.Runtime{}
	var fed *federation
	var hosts []view.HostStatus
	var hostUpdates chan finder.HostUpdate
	if len(cfg.Hosts) > 0 {
		fed = newFederation(cfg.Hosts)
		_, _, hosts = fed.snapshot(len(sessions))
		hostUpdates = make(chan finder.HostUpdate, len(cfg.Hosts))
		local := append([]session.Session(nil), sessions...)
		wg := fed.refresh(time.Now(), func(h config.Host, r hostResult) {
			if r.state != view.HostOnline {
				axlog.Printf("host %s: %s", h.Name, r.state)
			}
			hostUpdates <- pickSnapshot(base, local, fed)
		})
		go func() { wg.Wait(); close(hostUpdates) }()
	}
	_, locations := a.mux.(mux.Inspector)
	if len(sessions) == 0 && fed == nil && !(locations && a.mux.Active()) {
		return finder.View{}
	}
	cfg = composeCols(cfg, false)
	hostByName := hostsByName(cfg.Hosts)

	sessions, loc, inv, invErr := adopt.Discover(a.mux, sessions, cfg.HarnessNames())
	meta := finder.BuildMeta(sessions, loc, remoteState, inv)
	d := view.DefaultSortCol(cfg)
	view.Sort(cfg, sessions, db, d, view.DefaultDescFor(cfg, d), meta)

	var remoteSearch func(string) map[string]bool
	if fed != nil {
		remoteSearch = func(q string) map[string]bool {
			_, _, hosts := fed.snapshot(0)
			return a.remoteSearch(hostByName, hosts, q)
		}
	}

	v := finder.View{
		Inventory: inv, InventoryErr: invErr,
		Config: cfg, Models: db, Sessions: sessions, Meta: meta,
		RemoteState: remoteState, Hosts: hosts, HostUpdates: hostUpdates,
		CodexPermissions: codexPermissions,
		OnKill:           func(picked []session.Session) error { return a.killSessions(hostByName, picked) },
		OnArchive: func(changes []finder.ArchiveChange) map[string]error {
			return a.applyArchiveChanges(hostByName, fed, changes)
		},
		RemotePreview: func(s session.Session) []string { return a.remotePreview(hostByName, s) },
		RemoteSearch:  remoteSearch,
		Reindex:       func() finder.HostUpdate { return a.fedSnapshot(fed) },
	}
	if _, ok := a.mux.(mux.AgentPlacer); ok && a.mux.Active() {
		v.OnPlace = a.placeSessions
	}
	if muxHasWindows(a.mux) {
		v.OnOpenWindows = a.openWindows
	}
	return v
}

func (a App) applyArchiveChanges(hostByName map[string]config.Host, fed *federation, changes []finder.ArchiveChange) map[string]error {
	errs := map[string]error{}
	for _, ch := range changes {
		s := ch.Session
		key := session.Key(s)
		var err error
		if s.Host == "" {
			if ch.Archived {
				err = archiveSession(s.ID, true, nil)
			} else {
				err = meta.SetArchived(s.ID, false)
			}
		} else {
			h, ok := hostByName[s.Host]
			if !ok {
				err = fmt.Errorf("unknown host %q", s.Host)
			} else {
				verb := "unarchive"
				if ch.Archived {
					verb = "archive"
				}
				_, err = remoteOutput(h, remoteVerbTimeout, verb, s.ID)
				if err == nil && fed != nil {
					fed.setArchived(s.Host, s.ID, ch.Archived)
				}
			}
		}
		if err != nil {
			errs[key] = err
		}
	}
	return errs
}

func (a App) sessionWindows(cfg config.Config, sessions []session.Session) (func(session.Session, string) string, error) {
	var panes []mux.Pane
	if muxHasWindows(a.mux) {
		if inspector, ok := a.mux.(mux.Inspector); ok {
			inv, err := inspector.Inventory()
			if err != nil {
				return nil, err
			}
			panes = inv.Panes
		} else {
			panes = a.mux.Panes()
		}
	}
	var matched map[string]mux.Pane
	return func(s session.Session, exclude string) string {
		if p, ok := mux.SessionPane(panes, session.Key(s)); ok && p.Target() != exclude {
			return p.Target()
		}
		if len(panes) > 0 && matched == nil {
			matched = adopt.Match(panes, sessions, mux.Live(panes), cfg.HarnessNames(), live.ProcessStartedAt)
		}
		if p, ok := matched[session.Key(s)]; ok && (exclude == "" || p.ID != exclude && p.Locator != exclude) {
			return p.Target()
		}
		return ""
	}, nil
}

func (a App) focusSession(s session.Session, window string) error {
	if err := a.mux.Focus(window); err != nil {
		return err
	}
	recordOpened(s)
	return nil
}

func (a App) remotePreview(hostByName map[string]config.Host, s session.Session) []string {
	h, ok := hostByName[s.Host]
	if !ok {
		return []string{"", "  unknown host: " + s.Host}
	}
	out, err := remoteOutput(h, fanoutTimeout, "preview", s.ID)
	if err != nil {
		axlog.Printf("preview %s on %s: %v", s.ID, s.Host, err)
		return []string{"", "  preview unavailable from " + s.Host + " (see ax log)"}
	}
	text := strings.ReplaceAll(string(out), "\r\n", "\n")
	return strings.Split(strings.TrimRight(text, "\n"), "\n")
}

func (a App) killSessions(hostByName map[string]config.Host, picked []session.Session) error {
	var errs []error
	for _, s := range picked {
		var err error
		if s.Host != "" {
			_, err = remoteOutput(hostByName[s.Host], remoteVerbTimeout, "kill", s.ID)
		} else {
			err = a.killLocal(s.ID)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", session.Key(s), err))
		}
	}
	return errors.Join(errs...)
}

func (a App) openWindows(cfg config.Config, picked, sessions []session.Session, locations map[string]mux.Location) (int, error) {
	if !muxHasWindows(a.mux) {
		return 0, nil
	}
	byName, hostByName := harnessByName(cfg.Harnesses), hostsByName(cfg.Hosts)
	empty := ""
	var errs []error
	var openedKeys []string
	windowFor, err := a.sessionWindows(cfg, sessions)
	if err != nil {
		return 0, fmt.Errorf("read mux inventory: %w", err)
	}
	for _, s := range picked {
		if s.Host == "" {
			s.ID = resolveIDFromSessions(s.ID, sessions)
		}
		key := session.Key(s)
		if slices.Contains(openedKeys, key) || windowFor(s, "") != "" {
			continue
		}
		var err error
		if s.Host == "" && s.Dir != "" && !config.DirExists(s.Dir) {
			err = fmt.Errorf("directory does not exist: %s", s.Dir)
		} else {
			err = a.openSessionWindow(cfg, byName[s.Harness], hostByName[s.Host], s, key, &empty, false, locations[key])
		}
		if err != nil {
			axlog.Printf("open window %s: %v", key, err)
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		} else {
			openedKeys = append(openedKeys, key)
		}
	}
	return len(openedKeys), errors.Join(errs...)
}

func (a App) openSessionWindow(cfg config.Config, h config.Harness, host config.Host, s session.Session, key string, override *string, focus bool, location mux.Location) error {
	var client []string
	var dir, cmd string
	var err error
	if focus {
		client, err = herdrClientInTmux(cfg, s)
		if err != nil {
			return err
		}
	}
	if len(client) != 0 {
		cmd, err = nativeWindowCommand(client, "")
		// The tmux server can have a different environment than the picker.
		// Use the same Core endpoint for the viewer as for verification.
		cmd = shell.InheritEnv(herdrClientEnv(), cmd)
	} else {
		dir, cmd, err = sessionWindowCommand(h, host, s, override)
	}
	if err != nil {
		return err
	}
	if location.WindowID != "" {
		restorer, ok := a.mux.(mux.WindowRestorer)
		if !ok {
			return errors.New("this multiplexer cannot restore a location")
		}
		err = restorer.RestoreWindow(location, mux.AgentPlacement{Agent: key, Dir: dir, Command: cmd, Title: location.Window}, focus)
	} else {
		title := view.WindowTitle(s, mux.EffectiveName(cfg.Mux))
		err = a.mux.Open(dir, title, cmd, key, muxTargetFor(s.Labels, cfg.MuxGroup), focus)
	}
	if err == nil && focus && (s.Host != "" || len(client) != 0) {
		recordOpened(s)
	}
	return err
}

func herdrClientInTmux(cfg config.Config, s session.Session) ([]string, error) {
	if s.Host != "" || os.Getenv("TMUX") == "" || mux.EffectiveName(cfg.Mux) != "tmux" {
		return nil, nil
	}
	entry, ok := live.Snapshot()[s.ID]
	if !ok {
		return nil, nil
	}
	return mux.HerdrAttachClient(s.ID, entry)
}

func herdrClientEnv() []shell.Op {
	socket := cmp.Or(os.Getenv("HC_SOCKET"), os.Getenv("HC_TERMINAL_SOCKET"))
	op := shell.Unset("HC_SOCKET")
	if socket != "" {
		op = shell.SetLiteral("HC_SOCKET", socket)
	}
	return []shell.Op{shell.Unset("HC_TERMINAL_SOCKET"), op}
}

func sessionWindowCommand(h config.Harness, host config.Host, s session.Session, override *string) (string, string, error) {
	var cmd string
	var err error
	dir := s.Dir
	if s.Host != "" {
		dir = ""
		cmd, err = remoteInteractiveCommand(host, attachArgs(s.ID, override)...)
	} else {
		if err := localAttachPreflight(h, s, resumeCmd(h, s, override)); err != nil {
			return "", "", err
		}
		cmd, err = nativeWindowCommand(attachArgs(s.ID, override, self()), s.ID)
	}
	if err != nil {
		return "", "", err
	}
	return dir, cmd, nil
}

func (a App) placeSessions(cfg config.Config, picked, all []session.Session, dst mux.Location) (mux.Location, map[string]error) {
	failed := map[string]error{}
	placer := a.mux.(mux.AgentPlacer)
	harnesses, hosts := harnessByName(cfg.Harnesses), hostsByName(cfg.Hosts)
	running := live.Snapshot()
	wasSession := dst.WindowID == ""
	backend := mux.EffectiveName(cfg.Mux)
	var placed mux.Location
	empty := ""
	for _, s := range picked {
		key := session.Key(s)
		locators, inventory, err := adopt.Snapshot(a.mux, all, cfg.HarnessNames())
		if err != nil {
			failed[key] = err
			continue
		}
		if inventory == nil {
			failed[key] = errors.New("multiplexer inventory unavailable")
			continue
		}
		pane, identified := mux.SessionPane(inventory.Panes, key)
		if s.LivePane != "" {
			pane, err = adopt.NativePane(inventory, key, cfg.HarnessNames())
			if err != nil {
				failed[key] = err
				continue
			}
			identified = true
		}
		if !identified {
			entry := running[key]
			if locators[key] != "" {
				for _, candidate := range inventory.Panes {
					if candidate.Locator == locators[key] && candidate.PID == entry.PID && live.Running(entry) {
						pane, identified = candidate, true
						break
					}
				}
				if !identified {
					failed[key] = errors.New("cannot verify which live pane belongs to this conversation")
					continue
				}
			} else if live.Running(entry) {
				failed[key] = errors.New("running conversation has no identifiable pane")
				continue
			}
		}
		title := view.WindowTitle(s, backend)
		if backend != "tmux" || !wasSession {
			title = view.Clip(strings.Join(strings.Fields(cmp.Or(s.Name, s.Title, title)), " "), 48)
		}
		spec := mux.AgentPlacement{Agent: key, Pane: pane.ID, Title: title}
		if s.LivePane != "" {
			spec.Agent = pane.SessionID
			spec.NativePID = pane.PID
		}
		if !identified {
			if s.Host == "" && s.Dir != "" && !config.DirExists(s.Dir) {
				err = fmt.Errorf("directory does not exist: %s", s.Dir)
			} else {
				spec.Dir, spec.Command, err = sessionWindowCommand(harnesses[s.Harness], hosts[s.Host], s, &empty)
			}
		}
		var loc mux.Location
		if err == nil {
			loc, err = placer.PlaceAgent(dst, spec)
		}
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
	if len(picked) > 1 && wasSession {
		placed.WindowID, placed.Window = "", ""
	}
	return placed, failed
}

func (a App) resolveDir(cfg config.Config, s session.Session) (string, error) {
	if config.DirExists(s.Dir) || s.Dir == "" {
		return s.Dir, nil
	}
	var cands []string
	for _, d := range a.candidateDirs(cfg) {
		if config.DirExists(d) {
			cands = append(cands, d)
		}
	}

	browse := func(query string) []string { return browseDirs(query, cands) }
	header := "folder gone: " + s.Dir + "   pick its new location (type / or ~ to browse, esc to cancel)"
	sel, _, err := a.find.ChooseDir("relink "+filepath.Base(s.Dir)+"❯ ", header, browse, nil)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(sel) == "" {
		return "", context.Canceled
	}
	nd := config.ExpandHome(sel)
	return nd, remap.Add(s.Dir, nd)
}

func (a App) Attach(args []string) {
	if host, rest, _ := routeHost(args, func(arg string) bool { return arg == "--args" }); host != "" {
		h, ok := findHost(host)
		if !ok {
			exitf(1, "ax: unknown host %q", host)
			return
		}
		cmd, err := remoteInteractiveCommand(h, append([]string{"attach"}, rest...)...)
		if err != nil {
			exitf(1, "ax: %v", err)
			return
		}
		execRemoteAttachFn(cmd)
		return
	}

	id, override, yolo, parseErr := parseAttachArgs(args)
	if parseErr != nil {
		exitf(2, "ax: %v", parseErr)
		return
	}
	if id == "" {
		exitf(2, "usage: ax attach <id> [--args <flags>] [--yolo]")
		return
	}
	cfg := loadConfig()
	if adopt.IsNativeID(id) {
		if yolo || override != nil {
			exitf(2, "ax: a live terminal can be focused without launch arguments")
			return
		}
		if err := adopt.FocusNative(a.mux, id, cfg.HarnessNames()); err != nil {
			exitf(1, "ax: %v", err)
		} else {
			recordOpened(session.Session{Details: session.Details{ID: id}})
		}
		return
	}
	sessions := session.Index(cfg)
	byName := harnessByName(cfg.Harnesses)
	id = resolveIDFromSessions(id, sessions)
	i := slices.IndexFunc(sessions, func(s session.Session) bool { return s.ID == id })
	if i < 0 {
		exitf(1, "ax: no session %q", id)
		return
	}
	s := sessions[i]
	if !yolo {
		argv, err := a.sshTmuxCommand(cfg.Mux, byName[s.Harness], s, override)
		if err == nil && len(argv) != 0 {
			err = execReplaceFn(argv[0], argv, os.Environ())
		}
		if err != nil {
			reportAttachError(s.ID, "attach over SSH", err)
			exitFn(1)
			return
		}
		if len(argv) != 0 {
			return
		}
	}
	if !yolo && os.Getenv("AX_SESSION_ID") != s.ID {
		windowFor, err := a.sessionWindows(cfg, sessions)
		if err != nil {
			exitf(1, "ax: read mux inventory: %v", err)
			return
		}
		if win := windowFor(s, mux.CurrentPane(cfg.Mux)); win != "" {
			if err := a.focusSession(s, win); err != nil {
				reportAttachError(s.ID, "focus pane", err)
				exitFn(1)
			}
			return
		}
	}

	if err := resumeSupported(byName[s.Harness], s); err != nil {
		reportAttachError(s.ID, "resume", err)
		exitFn(1)
		return
	}
	if yolo {
		if byName[s.Harness].SkipPermissions == "" {
			exitf(2, "ax: %s has no configured permission-bypass flag; Session unchanged", s.Harness)
			return
		}
		override = yoloOverride(byName[s.Harness], override)
		if err := stopForRelaunch(s.ID); err != nil {
			reportAttachError(s.ID, "stop for relaunch", err)
			exitFn(1)
			return
		}
	}
	cmd := resumeCmd(byName[s.Harness], s, override)
	if err := localAttachPreflight(byName[s.Harness], s, cmd); err != nil {
		reportAttachError(s.ID, "attach", err)
		exitFn(1)
		return
	}
	if err := execSessionFn(byName[s.Harness], s, override); err != nil {
		reportAttachError(s.ID, "resume", err)
		exitFn(1)
	}
}

func yoloOverride(h config.Harness, override *string) *string {
	base := h.Args
	if override != nil {
		base = *override
	}
	bp := h.SkipPermissions
	if bp == "" {
		fmt.Fprintf(os.Stderr, "ax: harness %q has no permission-bypass flag configured (skip_permissions); relaunching with its default args\n", h.Name)
		return &base
	}
	if !strings.Contains(" "+base+" ", " "+bp+" ") {
		base = strings.TrimSpace(base + " " + bp)
	}
	return &base
}

func stopForRelaunch(id string) error {
	if err := live.Kill(id); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		e, ok := live.Snapshot()[id]
		if !ok || !live.Running(e) {
			killCleanup(id)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("session did not stop within 5 seconds; relaunch cancelled")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func parseAttachArgs(args []string) (id string, override *string, yolo bool, err error) {
	var pos []string
	pos, err = parseFlags(args, map[string]any{"--yolo": &yolo, "--args": &override}, true)
	if len(pos) > 0 {
		id = pos[0]
	}
	return
}

var (
	execRemoteAttachFn = execRemote
	execRemoteNewFn    = execRemote
	execReplaceFn      = execReplace
	exitFn             = os.Exit
)

func execRemote(cmd string) {
	path, argv := shell.ExecReplaceArgs(cmd)
	exitOnError(execReplaceFn(path, argv, os.Environ()), 1, "ax:")
}

func (a App) Kill(args []string) {
	if host, rest := dehost(args); host != "" {
		a.remoteVerb("kill", host, rest, false)
		return
	}
	if len(args) == 0 {
		exitf(2, "usage: ax kill <id>...")
	}
	failed := false
	sessions := session.Index(loadConfig())
	for _, id := range args {
		id = resolveIDFromSessions(id, sessions)
		if err := a.killLocal(id); err != nil {
			fmt.Fprintf(os.Stderr, "ax: kill %s: %v\n", id, err)
			failed = true
		}
	}
	if failed {
		exitFn(1)
	}
}

func (a App) killLocal(id string) error {
	var err error
	if e, ok := live.Snapshot()[id]; ok && live.Running(e) {
		err = live.Kill(id)
	} else if muxHasWindows(a.mux) {
		err = a.mux.CloseWindow(id)
	} else {
		err = fmt.Errorf("session is not running in a known process or pane")
	}
	if err == nil {
		killCleanup(id)
	}
	return err
}

func killCleanup(id string) {
	if !state.Terminal(id) {
		state.RemoveHook(id)
	}
}

func resolveID(id string) string {
	return resolveIDFromSessions(id, session.Index(loadConfig()))
}

func resolveIDFromSessions(id string, sessions []session.Session) string {
	if id == "" {
		return ""
	}

	matched, count := "", 0
	for _, s := range sessions {
		if s.Host != "" {
			continue
		}
		if s.ID == id {
			return id
		}
		if strings.HasPrefix(s.ID, id) {
			matched, count = s.ID, count+1
		}
	}
	if count == 1 {
		return matched
	}
	return id
}

func self() string {
	if p, err := os.Executable(); err == nil {
		return p
	}
	return "ax"
}

func quoteVal(s string) string {
	if s == "" {
		return ""
	}
	return shell.Quote(s)
}

func (a App) New(name string, withArgs bool, explicit *string) {
	reportLaunchError(a.newLocalSession(name, withArgs, explicit, sessionDestination{}))
}

func reportLaunchError(err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		exitf(1, "ax: %v", err)
	}
}

func (a App) newLocalSession(name string, withArgs bool, explicit *string, dst sessionDestination) error {
	cfg := loadConfig()
	if name == "" {
		var names []string
		for _, h := range cfg.Harnesses {
			names = append(names, h.Name)
		}
		shellItem := "Shell"
		if dst.specified() {
			for slices.Contains(names, shellItem) {
				shellItem += " (terminal)"
			}
			names = append(names, shellItem)
		}
		var err error
		name, err = dst.choose(a.find, "Harness ❯ ", names)
		if err != nil {
			return err
		}
		if dst.specified() && name == shellItem {
			return a.openNewAt(dst, mux.AgentPlacement{})
		}
	}
	harness := harnessByName(cfg.Harnesses)[name]
	if harness.Name == "" {
		return fmt.Errorf("unknown harness %q", name)
	}
	var dir string
	if dst.WindowID == "" { // Splits inherit the selected terminal's directory.
		var err error
		dir, err = a.pickDir(cfg, harness.Name)
		if err != nil {
			return err
		}
	}
	args := ""
	switch {
	case explicit != nil:
		args = *explicit
	case withArgs:
		args = harness.Args
	}

	newid := ""
	if strings.Contains(harness.Launch, "{newid}") || strings.Contains(strings.Join(harness.LaunchArgv, " "), "{newid}") {
		newid = uuid.NewString()
	}
	plan, err := launchPlan(harness, dir, newid, args)
	if err != nil {
		return err
	}
	prepareOpenCode(harness, &plan)
	prepareCodexIdentity(harness, &plan)
	if muxHasWindows(a.mux) {
		argv, err := configuredNativeArgv(plan.Argv, cfg.Shell)
		if err != nil {
			return err
		}
		cmd, err := nativeWindowCommand(argv, newid)
		if err != nil {
			return err
		}
		for _, entry := range plan.Env {
			key, value, _ := strings.Cut(entry, "=")
			cmd = shell.InheritEnv([]shell.Op{shell.SetLiteral(key, value)}, cmd)
		}
		target := muxTargetFor(seedProjectLabel(nil, dir), cfg.MuxGroup)
		title := view.NewWindowTitle(dir, harness.Name, mux.EffectiveName(cfg.Mux))
		if dst.specified() {
			return a.openNewAt(dst, mux.AgentPlacement{Title: title, Command: cmd, Dir: dir, Agent: newid})
		}
		return a.mux.Open(dir, title, cmd, newid, target, true)
	}
	if dst.specified() {
		return errors.New("selected location is no longer available")
	}
	return execNativeFn(newid, plan)
}

func (a App) openNewAt(dst sessionDestination, launch mux.AgentPlacement) error {
	windows, ok := a.mux.(mux.WindowActions)
	if !ok || !a.mux.Active() {
		return fmt.Errorf("selected location is not available")
	}
	if !dst.specified() || !dst.IsTarget() && dst.newTargetName == "" {
		return errors.New("missing Target destination")
	}
	if dst.IsTarget() {
		return windows.NewPane(dst.Location, launch.Command)
	}
	var loc mux.Location
	var err error
	launch.Title, launch.ExactTitle = dst.newTargetName, true
	if launcher, ok := a.mux.(mux.ParentLauncher); ok && (launch.Command != "" || dst.SessionID == "") {
		return launcher.LaunchInParent(dst.Location, launch)
	}
	if launch.Command == "" { // Shell: the new Target's initial terminal is enough.
		loc, err = mux.CreateLocation(a.mux, dst.Location, dst.newTargetName)
	} else {
		placer, ok := a.mux.(mux.AgentPlacer)
		if !ok {
			return errors.New("this multiplexer cannot create the requested Target")
		}
		loc, err = placer.PlaceAgent(dst.Location, launch)
	}
	if err != nil {
		return err
	}
	if !loc.IsTarget() || (dst.SessionID != "" && loc.ParentKey() != dst.ParentKey()) || (dst.SessionID == "" && loc.Session != dst.Session) || loc.Window != dst.newTargetName {
		return errors.New("multiplexer did not return the requested Target")
	}
	_, err = windows.FocusLocation(loc)
	return err
}

func (a App) newSession(cfg config.Config, choice finder.Choice) error {
	dst := sessionDestination{Location: choice.NewLocation, owners: choice.TargetOwners, controls: mux.Controls(mux.EffectiveName(cfg.Mux))}
	if choice.NewTarget || dst.specified() {
		if !muxHasWindows(a.mux) || dst.controls.ChildName == "" {
			return errors.New("selected location is not available")
		}
		if !dst.IsTarget() {
			if !choice.NewTarget && dst.SessionID != "" {
				// An explicitly selected mux session/space is already resolved.
				// Ask only for its new window/tab, not for the owner again.
				if err := dst.promptChild(a.find, dst.Location); err != nil {
					return err
				}
			} else if err := dst.promptTarget(a.find); err != nil {
				return err
			}
		}
	}
	var names []string
	for _, h := range choice.Hosts {
		if h.State == view.HostLocal || h.State == view.HostOnline || h.State == view.HostPending {
			names = append(names, h.Name)
		}
	}
	host := ""
	if len(names) > 1 {
		var err error
		host, err = dst.choose(a.find, "Host ❯ ", names)
		if err != nil {
			return err
		}
	}
	if host == "" || host == "local" {
		return a.newLocalSession("", choice.NewArgs, nil, dst)
	}
	args := []string{"new"}
	if cfg.PopupVim != nil {
		args = append(args, fmt.Sprintf("--popup-vim=%t", *cfg.PopupVim))
	}
	if choice.NewArgs {
		args = append(args, "--with-args")
	}
	cmd, err := remoteInteractiveCommand(hostsByName(cfg.Hosts)[host], args...)
	if err != nil {
		return err
	}
	if muxHasWindows(a.mux) {
		cmd = holdRemoteLaunchFailure(cmd)
		title := host + "·new"
		if mux.EffectiveName(cfg.Mux) == "tmux" {
			title = host + "-new"
		}
		if dst.specified() {
			return a.openNewAt(dst, mux.AgentPlacement{Title: title, Command: cmd})
		}
		return a.mux.Open("", title, cmd, "", "", true)
	}
	if dst.specified() {
		return errors.New("selected location is no longer available")
	}
	execRemoteNewFn(cmd)
	return nil
}

func (a App) pickDir(cfg config.Config, harness string) (string, error) {
	cands := a.candidateDirs(cfg)
	browse := func(query string) []string { return browseDirs(query, cands) }
	sel, key, err := a.find.ChooseDir(harness+" dir❯ ",
		"enter: use directory   ctrl-n: make a subdir   type / or ~ to browse", browse, []string{"ctrl-n"})
	if err != nil {
		return "", err
	}
	if sel == "" {
		return "", context.Canceled
	}
	dir := config.ExpandHome(sel)
	if key == "ctrl-n" {
		entered, err := a.find.Prompt(fmt.Sprintf("new subdir under %s (blank = use as-is)", dir), "")
		if err != nil {
			return "", err
		}
		sub := strings.TrimSpace(entered)
		if sub != "" {
			dir = filepath.Join(dir, sub)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return "", err
			}
		}
	}
	return dir, nil
}

func browseDirs(query string, base []string) []string {
	return browseDirsWithReadDir(query, base, func(prefix string) ([]fs.DirEntry, error) {
		return os.ReadDir(config.ExpandHome(prefix))
	})
}

func browseDirsWithReadDir(query string, base []string, readDir func(string) ([]fs.DirEntry, error)) []string {
	out := append([]string{}, base...)
	q := strings.TrimSpace(query)
	prefix, leaf, ok := browsePrefix(q)
	if !ok {
		return out
	}
	entries, err := readDir(prefix)
	if err != nil {
		return out
	}
	if q != "" && leaf == "" {
		// The directory itself is a valid choice, even when it has no children.
		out = append([]string{q}, slices.DeleteFunc(out, func(dir string) bool { return dir == q })...)
	}
	showHidden := q != "" && strings.HasPrefix(leaf, ".")
	for _, e := range entries {
		if e.IsDir() && (showHidden || !strings.HasPrefix(e.Name(), ".")) {
			out = append(out, prefix+e.Name())
		}
	}
	return out
}

func browsePrefix(q string) (prefix, leaf string, ok bool) {
	switch {
	case q == "" || q == "~":
		return "~/", "", true
	case strings.HasPrefix(q, "/"), strings.HasPrefix(q, "~"), isWindowsPathQuery(q):
		sep := lastPathSeparator(q)
		if sep >= 0 {
			return q[:sep+1], q[sep+1:], true
		}
		if isWindowsDriveQuery(q) {
			return q, "", true
		}
	}
	return "", "", false
}

func isWindowsPathQuery(q string) bool {
	return isWindowsDriveQuery(q) || strings.HasPrefix(q, `\\`) || strings.Contains(q, `\`)
}

func isWindowsDriveQuery(q string) bool {
	if len(q) < 2 || q[1] != ':' {
		return false
	}
	c := q[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func lastPathSeparator(s string) int {
	return strings.LastIndexAny(s, `/\`)
}

func (a App) candidateDirs(cfg config.Config) []string {
	seen := map[string]bool{}
	var out []string
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" || seen[d] {
			return
		}
		seen[d] = true
		out = append(out, d)
	}
	for _, s := range session.Index(cfg) {
		add(s.Dir)
	}
	for _, d := range a.dirs.Candidates() {
		add(d)
	}
	return out
}

func (a App) List(args []string) {
	var group string
	var jsonOut, federated bool
	arch := retention.ActiveOnly
	_, err := parseFlags(args, map[string]any{
		"--run": &group, "--group": &group, "--json": &jsonOut,
		"--federated": &federated, "--hosts": &federated,
		"--all": func() { arch = retention.All }, "--archived": func() { arch = retention.ArchivedOnly },
	}, true)
	exitOnError(err, 2, "ax list:")
	v := a.listView(group, arch, federated)
	if v.InventoryErr != nil {
		fmt.Fprintf(os.Stderr, "ax: multiplexer inventory: %v\n", v.InventoryErr)
	}
	if jsonOut {
		encodeReport(listReport(v))
		return
	}
	cfg, sessions, meta := v.Config, v.Sessions, v.Meta
	db := models.Load()
	d := view.DefaultSortCol(cfg)
	view.Sort(cfg, sessions, db, d, view.DefaultDescFor(cfg, d), meta)

	if st, err := os.Stdout.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		fmt.Println(view.StripANSI(view.Columns(cfg, -1, d, view.DefaultDescFor(cfg, d))))
	}
	for _, s := range sessions {
		fmt.Println(view.StripANSI(view.Row(cfg, db, s, meta[session.Key(s)], 0)))
	}
}

func (a App) Preview(args []string) {
	if host, rest := dehost(args); host != "" {
		a.remoteVerb("preview", host, rest, false)
		return
	}
	if len(args) < 1 {
		exitf(1, "ax: preview needs a session id")
		return
	}
	cfg := loadConfig()
	if adopt.IsNativeID(args[0]) {
		p, screen, err := adopt.ReadNativeScreen(a.mux, nil, args[0], cfg.HarnessNames())
		exitOnError(err, 1, "ax preview:")
		id := view.ScreenText(cmp.Or(p.SessionID, "not linked"))
		fmt.Printf("Target: %s\nSession: %s\n\n%s\n", p.Location.DisplayPath(), view.Clip(id, 256), view.ScreenText(screen))
		return
	}
	db := models.Load()
	sessions := session.Index(cfg)
	id := resolveIDFromSessions(args[0], sessions)
	for _, s := range sessions {
		if s.ID == id {
			fmt.Print(view.Preview(cfg, db, s))
			return
		}
	}
	exitf(1, "ax: session not found: %v", args[0])
}

type SearchResult struct {
	ID        string    `json:"id"`
	Harness   string    `json:"harness"`
	Name      string    `json:"name,omitempty"`
	Title     string    `json:"title,omitempty"`
	Project   string    `json:"project,omitempty"`
	Group     string    `json:"group,omitempty"`
	Labels    []string  `json:"labels,omitempty"`
	State     string    `json:"state"`
	Dir       string    `json:"dir,omitempty"`
	Model     string    `json:"model,omitempty"`
	CtxTok    int       `json:"ctx_tok"`
	CtxWindow int       `json:"ctx_window"`
	Last      time.Time `json:"last"`
	Cost      float64   `json:"cost,omitempty"`
	HasCost   bool      `json:"has_cost,omitempty"`
	Hits      int       `json:"hits"`
	Snippets  []string  `json:"snippets,omitempty"`
}

const (
	searchHitCap     = 50
	searchSnippetCap = 5
)

func (a App) Search(args []string) {
	jsonOut := false
	qp, err := parseFlags(args, map[string]any{"--json": &jsonOut}, false)
	exitOnError(err, 2, "ax search:")
	query := strings.Join(qp, " ")

	cfg := loadConfig()
	sessions := session.Index(cfg)
	results := a.searchResults(cfg, sessions, query)

	if jsonOut {
		ids := make([]string, len(results))
		for i, r := range results {
			ids[i] = r.ID
		}
		encodeReport(struct {
			Results []SearchResult `json:"results"`
			IDs     []string       `json:"ids"`
		}{results, ids})
		return
	}
	for _, r := range results {
		fmt.Println(r.ID)
	}
}

func (a App) searchResults(cfg config.Config, sessions []session.Session, query string) []SearchResult {
	if strings.TrimSpace(query) == "" {
		return []SearchResult{}
	}
	fileSess := map[string]session.Session{}
	var files []string
	for _, s := range sessions {
		if s.Host != "" {
			continue
		}
		if f := view.TextFile(cfg, s); f != "" {
			fileSess[f] = s
			files = append(files, f)
		}
	}
	rt := state.ComputeAll(sessions, adopt.Locators(a.mux, sessions, cfg.HarnessNames()))
	matches := search.New(cfg).Matches(query, files, searchHitCap)
	results := make([]SearchResult, 0, len(matches))
	for f, lines := range matches {
		s, ok := fileSess[f]
		if !ok {
			continue
		}
		results = append(results, SearchResult{
			ID:        s.ID,
			Harness:   s.Harness,
			Name:      s.Name,
			Title:     s.Title,
			Project:   session.LabelValue(s.Labels, "project"),
			Group:     s.Group,
			Labels:    s.Labels,
			State:     flatState(s, rt[s.ID]),
			Dir:       s.Dir,
			Model:     s.Model,
			CtxTok:    s.CtxTok,
			CtxWindow: s.CtxWindow,
			Last:      s.Last,
			Cost:      s.Cost,
			HasCost:   s.HasCost,
			Hits:      len(lines),
			Snippets:  snippetLines(f, lines, searchSnippetCap),
		})
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].Hits != results[j].Hits {
			return results[i].Hits > results[j].Hits
		}
		if !results[i].Last.Equal(results[j].Last) {
			return results[i].Last.After(results[j].Last)
		}
		return results[i].ID < results[j].ID
	})
	return results
}

func flatState(s session.Session, r state.Runtime) string {
	switch {
	case r.Failed:
		return "failed"
	case r.Done:
		return "done"
	case r.Waiting == "input":
		return "blocked"
	case r.Waiting == "children" || r.Activity == state.Working:
		return "working"
	case r.State == state.Live:
		return "idle"
	case r.State == state.Crash:
		return "crash"
	default:
		return "inactive"
	}
}

func snippetLines(file string, lines []int, limit int) []string {
	if len(lines) == 0 || limit == 0 {
		return nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	all := strings.Split(string(data), "\n")
	out := make([]string, 0, limit)
	for _, n := range lines {
		if n < 1 || n > len(all) {
			continue
		}
		s := strings.TrimSpace(all[n-1])
		if s == "" {
			continue
		}
		out = append(out, view.Fit(s, 200))
		if len(out) >= limit {
			break
		}
	}
	return out
}

func (a App) remoteSearch(hostByName map[string]config.Host, hosts []view.HostStatus, query string) map[string]bool {
	out := map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, hs := range hosts {
		h, ok := hostByName[hs.Name]
		if !ok || hs.State != view.HostOnline {
			continue
		}
		wg.Go(func() {
			res, err := remoteOutput(h, 4*time.Second, "search", query, "--json")
			var payload struct {
				IDs []string `json:"ids"`
			}
			if err == nil {
				err = json.Unmarshal(res, &payload)
			}
			if err != nil {
				axlog.Printf("search on %s: %v", hs.Name, err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, id := range payload.IDs {
				out[hs.Name+"/"+id] = true
			}
		})
	}
	wg.Wait()
	return out
}

func (a App) listView(group string, arch retention.ArchiveFilter, federated bool) finder.View {
	cfg := loadConfig()
	sessions := session.Index(cfg)
	var remoteState map[string]state.Runtime
	if federated {
		var remote []session.Session
		remote, remoteState = federatedHostsWithFilter(hostreg.Merge(cfg.Hosts), retention.All)
		sessions = append(sessions, remote...)
	}
	sessions, loc, inv, invErr := adopt.Discover(a.mux, sessions, cfg.HarnessNames())
	sessions = retention.FilterSessions(sessions, arch)
	if group != "" {
		sessions = filterGroup(sessions, group)
	}
	return finder.View{Config: composeCols(cfg, len(remoteState) > 0), Sessions: sessions, Inventory: inv, InventoryErr: invErr, Meta: finder.BuildMeta(sessions, loc, remoteState, inv)}
}

func listReport(v finder.View) wire.Report {
	host, _ := os.Hostname()
	rep := wire.Report{
		SchemaVersion: wire.SchemaVersion, Hostname: host, GeneratedAt: time.Now(),
		Sessions: make([]wire.Session, len(v.Sessions)), Capability: capabilityReport(v.Config),
	}
	for i, s := range v.Sessions {
		rep.Sessions[i] = toWire(s, v.Meta[session.Key(s)].Runtime)
		rep.Sessions[i].ID = session.Key(s)
	}
	return rep
}

func encodeReport(rep any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	exitOnError(enc.Encode(rep), 1, "ax:")
}

func toWire(s session.Session, r state.Runtime) wire.Session {
	return wire.Session{Details: s.Details, Runtime: r, Lifecycle: state.Lifecycle(r), Ephemeral: state.Ephemeral(s.Parent), IdleSince: s.Last, LastOpened: s.LastOpened}
}

const fanoutTimeout = 3 * time.Second
const remoteRefreshInterval = 5 * time.Second

type federation struct {
	mu    sync.Mutex
	hosts []config.Host
	got   map[string]hostResult
}

type hostResult struct {
	sessions    []session.Session
	rt          map[string]state.Runtime
	state       string
	refreshing  bool
	nextRefresh time.Time
}

func newFederation(hosts []config.Host) *federation {
	return &federation{hosts: hosts, got: map[string]hostResult{}}
}

func (f *federation) record(name string, r hostResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.nextRefresh = time.Now().Add(remoteRefreshInterval)
	f.got[name] = r
}

func (f *federation) setArchived(host, id string, archived bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.got[host]
	if !ok {
		return
	}
	now := time.Now()
	for i := range r.sessions {
		if r.sessions[i].ID != id {
			continue
		}
		r.sessions[i].Archived = archived
		if archived {
			r.sessions[i].ArchivedAt = now
		} else {
			r.sessions[i].ArchivedAt = time.Time{}
		}
	}
	f.got[host] = r
}

func (f *federation) refresh(now time.Time, updated func(config.Host, hostResult)) *sync.WaitGroup {
	var wg sync.WaitGroup
	f.mu.Lock()
	defer f.mu.Unlock()
	fetch := fetchHostFn
	for _, h := range f.hosts {
		r := f.got[h.Name]
		if r.refreshing || now.Before(r.nextRefresh) {
			continue
		}
		r.refreshing = true
		f.got[h.Name] = r
		wg.Go(func() {
			ss, rt, st := fetch(h)
			r := hostResult{sessions: ss, rt: rt, state: st}
			f.record(h.Name, r)
			if updated != nil {
				updated(h, r)
			}
		})
	}
	return &wg
}

func (f *federation) snapshot(localCount int) ([]session.Session, map[string]state.Runtime, []view.HostStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var sessions []session.Session
	rt := map[string]state.Runtime{}
	hosts := []view.HostStatus{{Name: "local", State: view.HostLocal, Sessions: localCount}}
	for _, h := range f.hosts {
		r := f.got[h.Name]
		hosts = append(hosts, view.HostStatus{Name: h.Name, State: cmp.Or(r.state, view.HostPending), Sessions: len(r.sessions)})
		if r.state == view.HostOnline {
			sessions = append(sessions, r.sessions...)
			maps.Copy(rt, r.rt)
		}
	}
	return sessions, rt, hosts
}

func (a App) fedSnapshot(fed *federation) finder.HostUpdate {
	ncfg, err := config.Load()
	if err != nil {
		return finder.HostUpdate{Err: err}
	}
	ncfg.Hosts = hostreg.Merge(ncfg.Hosts)
	if fed != nil {
		fed.refresh(time.Now(), nil)
	}
	return pickSnapshot(ncfg, session.Index(ncfg), fed)
}

func pickerSessions(all []session.Session) []session.Session {
	if all == nil {
		return []session.Session{}
	}
	return slices.DeleteFunc(all, func(s session.Session) bool { return s.Mode == "recipe" || s.Harness == "recipe" })
}

func pickSnapshot(cfg config.Config, local []session.Session, fed *federation) finder.HostUpdate {
	all := append([]session.Session(nil), local...)
	rt := map[string]state.Runtime{}
	var roster []view.HostStatus
	if fed != nil {
		var remote []session.Session
		remote, rt, roster = fed.snapshot(len(local))
		all = append(all, remote...)
	}
	return finder.HostUpdate{
		Sessions:    pickerSessions(all),
		Config:      composeCols(cfg, len(rt) > 0),
		RemoteState: rt,
		Hosts:       roster,
	}
}

var fetchHostFn = fetchHost

func federatedHostsWithFilter(hosts []config.Host, arch retention.ArchiveFilter) ([]session.Session, map[string]state.Runtime) {
	if len(hosts) == 0 {
		return nil, nil
	}
	fed := newFederation(hosts)
	fed.refresh(time.Now(), func(h config.Host, r hostResult) {
		if r.state != view.HostOnline {
			fmt.Fprintf(os.Stderr, "ax: host %s: %s\n", h.Name, r.state)
		}
	}).Wait()
	ss, rt, _ := fed.snapshot(0)
	ss = retention.FilterSessions(ss, arch)
	frt := make(map[string]state.Runtime, len(ss))
	for _, s := range ss {
		k := session.Key(s)
		if r, ok := rt[k]; ok {
			frt[k] = r
		}
	}
	return ss, frt
}

func fetchHost(h config.Host) ([]session.Session, map[string]state.Runtime, string) {
	rep, status, _ := fetchReport(h, "list", "--json", "--all")
	if status != view.HostOnline {
		return nil, nil, status
	}
	if rep.SchemaVersion < wire.MinSchemaVersion || rep.SchemaVersion > wire.SchemaVersion {
		return nil, nil, view.HostStale
	}
	sessions := make([]session.Session, len(rep.Sessions))
	rt := make(map[string]state.Runtime, len(rep.Sessions))
	for i, ws := range rep.Sessions {
		sessions[i] = fromWire(ws, h.Name)

		rt[session.Key(sessions[i])] = ws.Runtime
	}
	return sessions, rt, view.HostOnline
}

func fromWire(ws wire.Session, host string) session.Session {
	opened := meta.OpenedAt(host + "/" + ws.ID)
	if ws.LastOpened.After(opened) {
		opened = ws.LastOpened
	}
	if ws.Last.IsZero() {
		ws.Last = ws.IdleSince
	}
	return session.Session{Details: ws.Details, Host: host, LastOpened: opened}
}

func composeCols(cfg config.Config, hasRemote bool) config.Config {
	cfg = view.WithDefaultColumns(cfg)
	if hasRemote {
		cfg = view.WithHostColumn(cfg)
	}
	return cfg
}

func UpdateModels(cfg config.Config, args []string) {
	if len(args) == 0 || args[0] != "update" {
		exitf(2, "usage: ax models update")
	}
	if cfg.Offline || os.Getenv("AX_OFFLINE") != "" {
		exitf(1, "ax: offline mode is on; models.dev network call skipped (unset offline / AX_OFFLINE to update)")
	}
	n, err := models.Update()
	exitOnError(err, 1, "ax: models update failed:")
	fmt.Printf("updated %d models from models.dev\n", n)
}

func resumeCmd(h config.Harness, s session.Session, override *string) string {
	if len(h.ResumeArgv) > 0 {
		cmd := nativeShellCommand(resumeArgv(h, s, override))
		if s.Dir != "" {
			cmd = "cd " + shell.Quote(s.Dir) + " && " + cmd
		}
		return transcriptCommand(h, cmp.Or(s.Database, s.File), cmd)
	}

	values := resumeValues(h, s)
	if strings.HasPrefix(values["model"], "<") {
		values["model"] = ""
	}
	values["args"] = argsFor(h, override)
	cmd := fillTemplate(h.Resume, values)
	return transcriptCommand(h, cmp.Or(s.Database, s.File), cmd)
}

func launchCmd(h config.Harness, override *string, newid, dir string) string {
	return fillTemplate(h.Launch, map[string]string{
		"newid": newid, "args": argsFor(h, override), "dir": dir,
	})
}

func fillTemplate(tmpl string, vals map[string]string) string {
	if vals["model"] == "" {
		tmpl = dropFlagged(tmpl, "{model}")
	}
	args := strings.TrimSpace(vals["args"])
	if args == "" {
		tmpl = strings.ReplaceAll(tmpl, " {args}", "")
	} else if !strings.Contains(tmpl, "{args}") {
		tmpl += " {args}"
	}
	return strings.NewReplacer(
		"{session}", quoteVal(vals["session"]),
		"{transcript}", quoteVal(vals["transcript"]),
		"{isolation}", quoteVal(vals["isolation"]),
		"{id}", quoteVal(vals["id"]),
		"{dir}", shell.Quote(cmp.Or(vals["dir"], ".")),
		"{newid}", quoteVal(vals["newid"]),
		"{model}", quoteVal(vals["model"]),
		"{args}", args,
	).Replace(tmpl)
}

func dropFlagged(tmpl, ph string) string {
	i := strings.Index(tmpl, ph)
	if i < 0 {
		return tmpl
	}
	end := i + len(ph)
	start := i
	if start > 0 && tmpl[start-1] == ' ' {
		start--
	}
	j := start
	for j > 0 && tmpl[j-1] != ' ' {
		j--
	}
	if strings.HasPrefix(tmpl[j:start], "-") {
		start = j
		if start > 0 && tmpl[start-1] == ' ' {
			start--
		}
	}
	return tmpl[:start] + tmpl[end:]
}

func argsFor(h config.Harness, override *string) string {
	if override != nil {
		return *override
	}
	return h.Args
}
