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
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/dirs"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/harness"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/remap"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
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
	fed  *federation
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
	for _, h := range harnesses {
		if h.Format == "antigravity" {
			if _, ok := byName["antigravity"]; !ok {
				byName["antigravity"] = h
			}
		}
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
	// A tmux popup has no pane of its own. Pin the invoking client before
	// the selection can outlive its original window.
	mux.TmuxPicker()
	a.fed = newFederation(nil)
	restore := logShellWarnings()
	err := a.find.Pick(finder.View{Load: a.loadPickView}, a.act)
	restore()
	if errors.Is(err, finder.ErrNoSessions) {
		hint := ""
		if config.InWSL() {
			hint = " In WSL, sessions started through the Windows CLI file under the Windows store; run 'ax config stores' to see every store AgentSwitch indexes."
		}
		fmt.Fprintln(os.Stderr, "ax: no sessions found in this view. Start one with 'ax new' or 'ax claude \"your task\"'; use 'ax list --all' for archived local sessions or 'ax list --federated --all' for configured hosts."+hint)
		return
	}
	exitOnError(err, 1, "ax:")
}

func (a App) act(choice finder.Choice) error {
	cfg := choice.Config
	managedVisit := !choice.New && !choice.NewArgs && !choice.Fork && choice.Permissions == "" &&
		len(choice.Picked) != 0 && !slices.ContainsFunc(choice.Picked, func(row session.Session) bool { return !row.Managed })
	var err error
	if !managedVisit && mux.BackendName(a.mux, cfg) == "rex" && !muxHasWindows(a.mux) {
		err = errors.New("Rex is unavailable; start the local Rex server and reopen AgentSwitch")
	}
	if choice.New || choice.NewArgs {
		if err == nil {
			err = a.newSession(cfg, choice)
		}
		if err != nil && !errors.Is(err, context.Canceled) && mux.RexPicker() {
			return finder.SelectionError(err.Error())
		}
		return err
	}
	if err != nil {
		return err
	}
	if choice.Permissions != "" || choice.WithArgs && !managedVisit {
		if slices.ContainsFunc(choice.Picked, choice.OMPViews.ViewOnly) {
			return service.ErrObservedOnly
		}
	}
	if choice.Fork {
		if slices.ContainsFunc(choice.Picked, func(s session.Session) bool { return s.NonAgent }) {
			return errors.New("cannot fork a non-agent pane")
		}
		return a.forkSession(cfg, choice)
	}
	if choice.Permissions != "" {
		if slices.ContainsFunc(choice.Picked, func(s session.Session) bool { return s.NonAgent }) {
			return errors.New("cannot change permissions on a non-agent pane")
		}
		return a.changePermissions(choice)
	}
	_, err = a.openSelection(choice, false)
	return err
}

func recordOpened(s session.Session) {
	if err := service.RecordOpened(s); err != nil {
		axlog.Printf("record opening %s: %v", session.Key(s), err)
	}
}

func localAttachPreflight(h config.Harness, s session.Session, cmd string) error {
	if err := service.CheckResume(h, s); err != nil {
		return err
	}
	if strings.TrimSpace(cmd) == "" {
		return fmt.Errorf("harness has no resume command")
	}
	return nil
}

// AttachDiagnostic keeps terminal recovery advice out of service responses.
func AttachDiagnostic(err error) string {
	switch {
	case errors.Is(err, service.ErrObservedOnly):
		return err.Error() + "; use the original terminal, save and quit normally, then verify the saved Session ID in ax list --all --json before attaching"
	case errors.Is(err, service.ErrNotFound):
		return err.Error() + "; look for the saved Session ID in ax list --all --json, not a process reference; check ax config stores on the original host"
	case errors.Is(err, service.ErrAmbiguousID):
		return err.Error() + "; use one full Session ID and check ax config stores for duplicate histories"
	}
	return err.Error()
}

func reportAttachError(id, action string, err error) {
	fmt.Fprintf(os.Stderr, "ax: attach %s: %s: %s\n", id, action, AttachDiagnostic(err))
}

func (a App) loadPickView() finder.View {
	cfg, err := config.Load()
	if err != nil {
		return finder.View{Err: err}
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	db := models.Load()
	base := cfg
	index := service.IndexCatalog(cfg, a.mux)
	sessions := pickerSessions(index.Sessions)
	remoteState := map[string]state.Runtime{}
	fed := a.fed
	if fed == nil {
		fed = newFederation(cfg.Hosts)
	} else {
		fed.updateHosts(cfg.Hosts)
	}
	var hosts []view.HostStatus
	var hostUpdates chan finder.HostUpdate
	hasHosts := len(cfg.Hosts) > 0
	if hasHosts {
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
	if len(sessions) == 0 && !hasHosts && index.Inventory == nil {
		return finder.View{}
	}
	cfg = composeCols(cfg, false)

	local := finder.HostUpdate{Config: cfg, Sessions: sessions, RemoteState: remoteState}
	local.DiscoverLocal(a.mux, index.Inventory, index.InventoryErr, true)
	sessions, meta := local.Sessions, local.Meta

	remoteSearch := func(q string) map[string]bool {
		_, _, hosts := fed.snapshot(0)
		if len(hosts) == 0 {
			return nil
		}
		return a.remoteSearch(fed.hostMap(), hosts, q)
	}

	axqlSvc := service.New(service.Options{Mux: a.mux, FetchPeer: fed.peerReportFetcher(), PeerCacheManaged: true})

	v := finder.View{
		Inventory: local.Inventory, InventoryErr: local.InventoryErr, OMPViews: local.OMPViews, Targets: local.Targets,
		Config: cfg, Models: db, Sessions: sessions, Meta: meta,
		RemoteState: remoteState, Hosts: hosts, HostUpdates: hostUpdates,
		CodexPermissions: codexPermissions,
		OnKill:           func(picked []session.Session) error { return a.killSessions(fed.hostMap(), picked) },
		OnArchive: func(changes []finder.ArchiveChange) map[string]error {
			return a.applyArchiveChanges(fed.hostMap(), fed, changes)
		},
		RemoteRename:  renameRemoteSession,
		RemotePreview: func(s session.Session) []string { return a.remotePreview(fed.hostMap(), s) },
		RemoteSearch:  remoteSearch,
		AXQL: func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
			req.OwnerHistory = true
			return axqlSvc.AXQL(caller.CLI(ctx), req, allowWrite)
		},
		Reindex:      func() finder.HostUpdate { return a.fedSnapshot(fed) },
		ReindexLocal: func() finder.HostUpdate { return a.pickIndex(fed, false) },
	}
	_, placer := a.mux.(mux.AgentPlacer)
	_, launcher := a.mux.(mux.ParentLauncher)
	if (placer || launcher) && a.mux.Active() {
		v.OnPlace = a.placeSessions
	}
	if muxHasWindows(a.mux) {
		v.OnOpenWindows = a.openWindows
	}
	if a.mux != nil && a.mux.Active() {
		// The first background reindex supplies the restore banner. Inferring
		// it can require a scrollback capture for every shell in every mux.
		v.PlanRestore = func(cfg config.Config, sessions []session.Session, locators map[string]string, inv *mux.Inventory) finder.RestoreSummary {
			return a.restoreSummaryFromFed(fed, cfg, sessions, locators, inv)
		}
		v.OnRestore = a.runPickerRestore
		v.OnDismissRestore = a.dismissPickerRestore
	}
	d := view.DefaultSortCol(cfg)
	view.Sort(cfg, sessions, db, d, view.DefaultDescFor(cfg, d), meta)
	return v
}

func renameRemoteSession(host config.Host, id, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err := service.UpdateSelectedPeerMeta(ctx, host, id, service.MetaPatch{Name: &name})
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (a App) applyArchiveChanges(hostByName map[string]config.Host, fed *federation, changes []finder.ArchiveChange) map[string]error {
	batch := make([]service.ArchiveChange, len(changes))
	for i, change := range changes {
		batch[i] = service.ArchiveChange(change)
	}
	errs := service.ArchiveSessions(context.Background(), hostByName, batch)
	if fed != nil {
		for _, change := range changes {
			s := change.Session
			if s.Host != "" && errs[session.Key(s)] == nil {
				fed.setArchived(s.Host, s.ID, change.Archived)
			}
		}
	}
	return errs
}

func currentPaneForConfig(cfg config.Config) string {
	name := mux.EffectiveMuxName(cfg)
	if name != "composite" {
		return mux.CurrentPane(name)
	}
	owner := mux.DetectedName()
	if id := mux.CurrentPane(owner); id != "" {
		return owner + "::" + id
	}
	return ""
}

func (a App) remotePreview(hostByName map[string]config.Host, s session.Session) []string {
	h, ok := hostByName[s.Host]
	if !ok {
		return finder.UnavailablePreview("", "  unknown host: "+s.Host)
	}
	ctx, cancel := context.WithTimeout(context.Background(), fanoutTimeout)
	defer cancel()
	body, err := service.ReadPeerPreview(ctx, h, s)
	if err != nil {
		axlog.Printf("preview %s on %s: %v", s.ID, s.Host, err)
		return finder.UnavailablePreview("", "  preview unavailable from "+s.Host+" (see ax log)")
	}
	if body.Kind == service.PreviewScreen {
		return strings.Split(view.ScreenText(body.Text), "\n")
	}
	text := view.Preview(models.Load(), s, body.Turns)
	return strings.Split(strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
}

func (a App) killSessions(hostByName map[string]config.Host, picked []session.Session) error {
	svc := service.New(service.Options{Mux: a.mux})
	failed := svc.KillSelected(context.Background(), hostByName, picked)
	var errs []error
	for _, row := range picked {
		key := session.Key(row)
		if err := failed[key]; err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

func (a App) openWindows(cfg config.Config, picked, sessions []session.Session, locations map[string]mux.Location) (int, error) {
	if !muxHasWindows(a.mux) {
		return 0, nil
	}
	return a.openSelection(finder.Choice{
		Config: cfg, Picked: picked, Sessions: sessions, ResumeLocations: locations,
	}, true)
}

func (a App) openSessionWindow(cfg config.Config, h config.Harness, host config.Host, s session.Session, key string, override *string, focus bool, location mux.Location) error {
	var client []string
	var dir, cmd, endpoint string
	var err error
	if focus {
		client, err = service.HerdrViewer(cfg, s)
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
		dir, cmd, endpoint, err = sessionWindowCommand(h, host, s, override)
	}
	if err != nil {
		return err
	}
	group := ""
	if !focus {
		group = service.MuxGroup(cfg.MuxGroup, s.Labels, "")
	}
	err = service.OpenSessionWindow(cfg, a.mux, s, host, mux.AgentPlacement{
		Agent: key, Dir: dir, Command: cmd, Harness: s.Harness, Endpoint: endpoint,
	}, location, group, focus)
	if err == nil && focus && (s.Host != "" || len(client) != 0) {
		recordOpened(s)
	}
	return err
}

func herdrClientEnv() []shell.Op {
	socket := cmp.Or(os.Getenv("HC_SOCKET"), os.Getenv("HC_TERMINAL_SOCKET"))
	op := shell.Unset("HC_SOCKET")
	if socket != "" {
		op = shell.SetLiteral("HC_SOCKET", socket)
	}
	return []shell.Op{shell.Unset("HC_TERMINAL_SOCKET"), op}
}

func moveToFront(items []string, value string) []string {
	return append([]string{value}, slices.DeleteFunc(items, func(v string) bool { return v == value })...)
}

func hostTransportDir(host config.Host, hostName string) (string, error) {
	if !mux.HostTransportUsesRelativePaths(host) {
		return "", nil
	}
	wd, err := os.Getwd()
	if err != nil || wd == "" {
		return "", fmt.Errorf("resolve working directory for remote host %q: %w", hostName, err)
	}
	return wd, nil
}

func sessionWindowCommand(h config.Harness, host config.Host, s session.Session, override *string) (string, string, string, error) {
	var cmd, endpoint string
	var err error
	dir := s.Dir
	if s.Host != "" {
		dir, err = hostTransportDir(host, s.Host)
		if err != nil {
			return "", "", "", err
		}
		fields, ep, ok := mux.ResolveHostTransport(host, dir)
		if !ok {
			if _, _, tErr := host.TransportFields(true); tErr != nil {
				return "", "", "", tErr
			}
			return "", "", "", fmt.Errorf("invalid transport for remote host %q", s.Host)
		}
		endpoint = ep
		args, visitErr := peerVisitArgs(s, override)
		if visitErr != nil {
			return "", "", "", visitErr
		}
		cmd, err = remoteInteractiveCommandWithFields(host, fields, args...)
	} else {
		if err := localAttachPreflight(h, s, resumeCmd(h, s, override)); err != nil {
			return "", "", "", err
		}
		cmd, err = resumeWindowCommand(h, s, override)
	}
	if err != nil {
		return "", "", "", err
	}
	return dir, cmd, endpoint, nil
}

func (a App) placeSessions(cfg config.Config, picked, all []session.Session, dst mux.Location) (mux.Location, map[string]error) {
	svc := service.New(service.Options{Mux: a.mux})
	return svc.MoveSelected(caller.CLI(context.Background()), cfg, picked, all, dst)
}

func (a App) resolveDir(cfg config.Config, s session.Session) (string, error) {
	if config.DirExists(s.Dir) || s.Dir == "" {
		return s.Dir, nil
	}
	var cands []string
	for _, d := range a.candidateDirs(cfg, s.Harness) {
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

func tryExecSSHAttach(id string, argv []string, err error, markOpened bool) bool {
	if err == nil && len(argv) == 0 {
		return false
	}
	if err == nil {
		if markOpened {
			recordOpened(session.Session{Details: session.Details{ID: id}})
		}
		err = execReplaceFn(argv[0], argv, os.Environ())
	}
	if err != nil {
		reportAttachError(id, "attach over SSH", err)
		exitFn(1)
	}
	return true
}

func (a App) Attach(args []string) {
	host, rest, _, routeErr := routeHostErr(args, func(arg string) bool { return arg == "--args" }, false)
	if routeErr != nil {
		exitf(2, "ax attach: %v", routeErr)
		return
	}
	id, override, yolo, parseErr := parseAttachArgs(rest)
	if parseErr != nil {
		exitf(2, "ax attach: %v", parseErr)
		return
	}
	if id == "" {
		exitf(2, "usage: ax attach [--host H] <id> [--args <flags>] [--yolo]")
		return
	}
	if host != "" {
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

	cfg := loadConfig()
	rexUnavailable := mux.BackendName(a.mux, cfg) == "rex" && !muxHasWindows(a.mux)
	if adopt.IsNativeID(id) {
		if rexUnavailable {
			exitf(1, "ax: Rex is unavailable; cannot attach to a Rex block")
			return
		}
		if yolo || override != nil {
			exitf(2, "ax: a live terminal can be focused without launch arguments")
			return
		}
		if argv, err := a.sshAttachNativePane(cfg, id); tryExecSSHAttach(id, argv, err, true) {
			return
		}
		if err := service.FocusTerminal(a.mux, cfg, id); err != nil {
			exitf(1, "ax: %v", err)
		} else {
			recordOpened(session.Session{Details: session.Details{ID: id}})
		}
		return
	}
	selection, err := service.ResolveAttach(cfg, id, os.Getenv("AX_SESSION_ID"), os.Getenv("AX_OMP_RESUME_FILE"))
	if err != nil {
		exitf(1, "ax attach: %s", AttachDiagnostic(err))
		return
	}
	s := selection.Row
	id = s.ID
	if s.Managed {
		if yolo || override != nil && *override != "" {
			exitf(2, "ax attach: launch arguments cannot change a running Session; use ax permissions for permission changes")
			return
		}
		exitOnError(attachManaged(s.ID, s.ManagedRunID), 1, "ax attach:")
		return
	}
	if rexUnavailable {
		exitf(1, "ax: Rex is unavailable; cannot attach to a Rex block")
		return
	}
	batch := service.OpenBatch{Config: cfg, Mux: a.mux, Sessions: selection.Sessions, Focus: true}
	if !selection.Found {
		if !yolo && override == nil {
			if argv, err := a.sshAttachLivePane(cfg, id); tryExecSSHAttach(id, argv, err, false) {
				return
			}
			// Before the first save the UUID is known only to the route.
			if live.OMPOwners()[id].PID > 0 {
				fresh := session.Session{Details: session.Details{ID: id, Harness: "omp"}}
				if found, err := batch.FocusExisting(fresh, currentPaneForConfig(cfg)); err != nil {
					exitf(1, "ax: focus omp: %v", err)
					return
				} else if found {
					recordOpened(fresh)
					return
				}
			}
		}
		exitf(1, "ax attach: %s", AttachDiagnostic(fmt.Errorf("%w: %q", service.ErrNotFound, id)))
		return
	}
	h, _ := harness.LookupConfig(cfg.Harnesses, s.Harness)
	if err := harness.ResumeSupported(h, s); err != nil {
		reportAttachError(s.ID, "resume", err)
		exitFn(1)
		return
	}
	if !yolo {
		if argv, err := a.sshTmuxCommand(cfg.Mux, cfg.Harnesses, h, s, override); tryExecSSHAttach(s.ID, argv, err, false) {
			return
		}
	}
	var previous live.Entry
	if yolo {
		if h.SkipPermissions == "" {
			exitf(2, "ax: %s has no configured permission-bypass flag; Session unchanged", s.Harness)
			return
		}
		if h.Format == "omp" {
			args, err := shell.SplitPosix(argsFor(h, override))
			if err == nil {
				args, err = harness.OMPPermissions(h, args, "on")
			}
			if err != nil {
				reportAttachError(s.ID, "attach", err)
				exitFn(1)
				return
			}
			for i := range args {
				args[i] = shell.QuotePosix(args[i])
			}
			raw := strings.Join(args, " ")
			override = &raw
		} else {
			override = yoloOverride(h, override)
		}
		if _, err := resumePlan(h, s, override); err != nil {
			reportAttachError(s.ID, "attach", err)
			exitFn(1)
			return
		}
		if s.Dir != "" && !config.DirExists(s.Dir) {
			reportAttachError(s.ID, "attach", fmt.Errorf("directory does not exist: %s", s.Dir))
			exitFn(1)
			return
		}
		if h.Format != "omp" {
			previous = live.Snapshot()[s.ID]
		}
	}
	action, err := attachHere(&batch, h, s, override, !yolo && os.Getenv("AX_SESSION_ID") != s.ID, previous)
	if err != nil {
		reportAttachError(s.ID, action, err)
		exitFn(1)
	}
}

// Unix exec closes the admission lock before __ax_run starts its viewer.
// Existing managed viewers and remote visits never enter this path.
func attachHere(batch *service.OpenBatch, h config.Harness, s session.Session, override *string, focusExisting bool, previous live.Entry) (string, error) {
	action := "attach"
	start := func() error {
		if focusExisting {
			found, err := batch.FocusExisting(s, currentPaneForConfig(batch.Config))
			if err != nil {
				action = "focus pane"
				return err
			}
			if found {
				recordOpened(s)
				return nil
			}
		}
		if err := batch.CheckResumeObservation(context.Background(), s); err != nil {
			return err
		}
		if live.Running(previous) {
			if err := stopForRelaunch(s.ID, previous); err != nil {
				action = "stop for relaunch"
				return err
			}
		}
		if err := localAttachPreflight(h, s, resumeCmd(h, s, override)); err != nil {
			return err
		}
		action = "resume"
		return execSessionFn(h, s, override)
	}
	var err error
	if broker.Available() {
		err = service.WithResumeLock(s.ID, start)
	} else {
		err = start()
	}
	return action, err
}

func yoloOverride(h config.Harness, override *string) *string {
	base := h.Args
	if override != nil {
		base = *override
	}
	bp := h.SkipPermissions
	if bp != "" && !strings.Contains(" "+base+" ", " "+bp+" ") {
		base = strings.TrimSpace(base + " " + bp)
	}
	return &base
}

func stopForRelaunch(id string, e live.Entry) error {
	if _, managed := broker.Lookup(id); managed {
		return errManagedChanged
	}
	if err := live.StopOwner(id, e); err != nil {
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
	if len(pos) > 1 {
		return "", nil, false, errors.New("expected one Session ID; attach to each Session separately")
	}
	if len(pos) == 1 {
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
	host, rest, err := dehostErr(args, true)
	exitOnError(err, 2, "ax kill:")
	if host != "" {
		a.remoteVerb("kill", host, rest, false)
		return
	}
	if len(rest) == 0 {
		exitf(2, "usage: ax kill <id>...")
		return
	}
	failed := false
	cfg := loadConfig()
	m := mux.ProbeForInventory(a.mux, cfg)
	sessions := session.Index(cfg)
	svc := service.New(service.Options{Mux: m})
	for _, id := range rest {
		id = resolveIDFromSessions(id, sessions)
		if err := svc.KillLocal(context.Background(), cfg, sessions, id); err != nil {
			fmt.Fprintf(os.Stderr, "ax: kill %s: %v\n", id, err)
			failed = true
		}
	}
	if failed {
		exitFn(1)
	}
}

func killCleanup(id string) {
	if !state.Terminal(id) {
		state.RemoveHook(id)
	}
}

func resolveID(id string) string {
	return resolveIDFromSessions(id, session.Index(loadConfig()))
}

func resolveLocalSession(id string, sessions []session.Session) (session.Session, int) {
	if id == "" {
		return session.Session{}, 0
	}
	var matched session.Session
	count := 0
	for _, s := range sessions {
		if s.Host != "" {
			continue
		}
		if s.ID == id {
			return s, 1
		}
		if strings.HasPrefix(s.ID, id) {
			matched, count = s, count+1
		}
	}
	return matched, count
}

func resolveIDFromSessions(id string, sessions []session.Session) string {
	if s, n := resolveLocalSession(id, sessions); n == 1 {
		return s.ID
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

func (a App) New(name string, withArgs bool, explicit []string) {
	reportLaunchError(a.newLocalSession(name, withArgs, explicit, sessionDestination{}))
}

func reportLaunchError(err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		exitf(1, "ax: %v", err)
	}
}

func (a App) newLocalSession(name string, withArgs bool, explicit []string, dst sessionDestination) error {
	cfg := loadConfig()
	if mux.BackendName(a.mux, cfg) == "rex" && !muxHasWindows(a.mux) {
		return errors.New("Rex is unavailable; start the local Rex server before launching a Session")
	}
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
			return dst.launch(cfg, a.mux, "", mux.AgentPlacement{})
		}
	}
	h := harnessByName(cfg.Harnesses)[name]
	if h.Name == "" {
		return fmt.Errorf("unknown harness %q", name)
	}
	var dir string
	if dst.WindowID == "" { // Splits inherit the selected terminal's directory.
		var err error
		dir, err = a.pickDir(cfg, h.Name)
		if err != nil {
			return err
		}
	}
	args := ""
	if explicit == nil && withArgs {
		args = h.Args
	}

	window := muxHasWindows(a.mux)
	plan, err := service.PlanInteractiveLaunch(cfg, h, harness.LaunchPlanOptions{
		Dir: dir, Args: explicit, RawArgs: args, LegacyCmd: legacyLaunchCmd,
	}, window)
	if err != nil {
		return err
	}
	if window {
		argv := plan.Argv
		if plan.Managed() {
			// Validate before placement. Only the supervised child wraps the
			// harness; the viewer must exec AX directly.
			if cfg.Shell != "" {
				if _, err := configuredNativeArgv(nil, cfg.Shell); err != nil {
					return err
				}
			}
		} else {
			prepareOpenCode(h, &plan)
			prepareCodexIdentity(h, &plan)
			argv, err = configuredNativeArgv(plan.Argv, cfg.Shell)
			if err != nil {
				return err
			}
		}
		extraOps := make([]shell.Op, 0, len(plan.UnsetEnv)+len(plan.Env))
		for _, key := range plan.UnsetEnv {
			extraOps = append(extraOps, shell.Unset(key))
		}
		for _, entry := range plan.Env {
			key, value, _ := strings.Cut(entry, "=")
			extraOps = append(extraOps, shell.SetLiteral(key, value))
		}
		var launchKey string
		if plan.Managed() && dst.specified() && mux.RexPicker() &&
			(strings.HasPrefix(dst.Instance, "rex:") || dst.Instance == "" && mux.BackendName(a.mux, cfg) == "rex") {
			// The connection records its own visit. Only confirmed foreground
			// launch should also acknowledge the Session's attention marker.
			launchKey = argv[2]
			extraOps = append(extraOps, shell.SetLiteral("AX_PENDING_VISIT", launchKey))
		}
		cmd, err := nativeWindowCommand(argv, plan.SessionID, extraOps...)
		if err != nil {
			return err
		}
		var target string
		if !dst.specified() {
			target = service.MuxGroup(cfg.MuxGroup, nil, plan.Dir)
		}
		title := view.NewWindowTitle(plan.Dir, h.Name, mux.EffectiveMuxName(cfg))
		err = dst.launch(cfg, a.mux, target, mux.AgentPlacement{
			Title: title, Command: cmd, Dir: plan.Dir, Agent: plan.SessionID, Harness: h.Name, LaunchKey: launchKey,
		})
		if err == nil && launchKey != "" {
			recordOpened(session.Session{Details: session.Details{ID: plan.SessionID}})
		}
		return err
	}
	if dst.specified() {
		return errors.New("selected location is no longer available")
	}
	return execInteractive(h, plan.SessionID, plan)
}

func (a App) newSession(cfg config.Config, choice finder.Choice) error {
	backend := mux.EffectiveMuxName(cfg)
	if owner, _, wrapped := mux.UnwrapLocation(choice.NewLocation); wrapped && backend == "composite" {
		backend = owner
	}
	dst := sessionDestination{Location: choice.NewLocation, owners: choice.TargetOwners, controls: mux.Controls(backend), closed: choice.ClosedLaunch}
	if dst.closed != nil {
		if choice.NewTarget || dst.Location != dst.closed.Parent() || !dst.specified() {
			return errors.New("invalid closed Location destination")
		}
		dst.newTargetName = dst.closed.Child()
	}
	if choice.NewTarget || dst.specified() {
		if !muxHasWindows(a.mux) || dst.controls.ChildName == "" {
			return errors.New("selected location is not available")
		}
		if !dst.IsTarget() && dst.newTargetName == "" {
			if !choice.NewTarget && (dst.SessionID != "" || dst.closed != nil) {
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
	stateByName := map[string]string{}
	for _, h := range choice.Hosts {
		stateByName[h.Name] = h.State
		if h.State == view.HostLocal || h.State == view.HostOnline || h.State == view.HostPending {
			names = append(names, h.Name)
		}
	}
	// If the chosen Location's parent/window name references a configured host
	// (e.g. tmux session "Lab worker-a"), put that host first as the default.
	hostHint := dst.Location
	if dst.closed != nil {
		hostHint.Window = dst.newTargetName
	}
	if inferred := inferHostFromLocation(hostHint, names); inferred != "" {
		names = moveToFront(names, inferred)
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
	h, ok := hostsByName(cfg.Hosts)[host]
	if !ok {
		return fmt.Errorf("unknown host %q", host)
	}
	// Verify pending remote hosts are actually reachable before creating a Target
	// or opening a remote SSH pane so offline hosts never leave orphaned panes.
	if stateByName[host] != view.HostOnline {
		if _, st, _ := fetchHostReportFn(h); st != view.HostOnline {
			if st == view.HostNoAx {
				return fmt.Errorf("host %q is reachable, but ax is not installed on it", host)
			}
			return fmt.Errorf("host %q is offline or unreachable", host)
		}
	}
	args := []string{"new"}
	if cfg.PopupVim != nil {
		args = append(args, fmt.Sprintf("--popup-vim=%t", *cfg.PopupVim))
	}
	if choice.NewArgs {
		args = append(args, "--with-args")
	}
	if muxHasWindows(a.mux) {
		cmd, err := remoteInteractiveCommandResolved(h, args...)
		if err != nil {
			return err
		}
		cmd = holdRemoteLaunchFailure(cmd)
		dir, err := hostTransportDir(h, host)
		if err != nil {
			return err
		}
		title := host + "·new"
		if mux.EffectiveName(cfg.Mux) == "tmux" {
			title = host + "-new"
		}
		return dst.launch(cfg, a.mux, "", mux.AgentPlacement{
			Dir: dir, Title: title, Command: cmd,
		})
	}
	cmd, err := remoteInteractiveCommand(h, args...)
	if err != nil {
		return err
	}
	if dst.specified() {
		return errors.New("selected location is no longer available")
	}
	execRemoteNewFn(cmd)
	return nil
}

// inferHostFromLocation checks whether a mux Location's parent or window label
// references a configured remote host name (for example "Lab worker-a" -> "worker-a").
func inferHostFromLocation(loc mux.Location, hosts []string) string {
	haystack := strings.ToLower(strings.TrimSpace(loc.Session + " " + loc.Window))
	if haystack == "" {
		return ""
	}
	tokens := strings.FieldsFunc(haystack, func(r rune) bool {
		return r == ' ' || r == '/' || r == ':' || r == '\t' || r == '|'
	})
	for _, name := range hosts {
		if name == "" || name == "local" {
			continue
		}
		lower := strings.ToLower(name)
		if slices.Contains(tokens, lower) {
			return name
		}
	}
	return ""
}

func (a App) pickDir(cfg config.Config, harness string) (string, error) {
	cands := a.candidateDirs(cfg, harness)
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
		if isDirEntry(prefix, e) && (showHidden || !strings.HasPrefix(e.Name(), ".")) {
			out = append(out, prefix+e.Name())
		}
	}
	return out
}

func isDirEntry(prefix string, e fs.DirEntry) bool {
	if e.IsDir() {
		return true
	}
	if e.Type()&fs.ModeSymlink != 0 {
		if fi, err := os.Stat(filepath.Join(config.ExpandHome(prefix), e.Name())); err == nil && fi.IsDir() {
			return true
		}
	}
	return false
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
			return q[:2] + `\`, q[2:], true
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

func (a App) candidateDirs(cfg config.Config, harnessName string) []string {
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
	sessions := session.Index(cfg)
	// Prefer directories previously used by this harness first.
	if harnessName != "" {
		for _, s := range sessions {
			if s.Harness == harnessName {
				add(s.Dir)
			}
		}
	}
	// Next prefer the current working directory and home directory so a harness
	// with no prior sessions (e.g. a fresh remote host) doesn't inherit another
	// harness's project directory as its default.
	if wd, err := os.Getwd(); err == nil {
		add(wd)
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(home)
	}
	for _, s := range sessions {
		add(s.Dir)
	}
	for _, d := range a.dirs.Candidates() {
		add(d)
	}
	return out
}

func (a App) List(args []string) {
	var group string
	var jsonOut, federated, popupViewers bool
	arch := retention.ActiveOnly
	_, err := parseFlags(args, map[string]any{
		"--run": &group, "--group": &group, "--json": &jsonOut,
		"--federated": &federated, "--hosts": &federated, "--popup-viewers": &popupViewers,
		"--all": func() { arch = retention.All }, "--archived": func() { arch = retention.ArchivedOnly },
	}, true)
	exitOnError(err, 2, "ax list:")
	v := a.listView(group, arch, federated)
	if v.InventoryErr != nil {
		fmt.Fprintf(os.Stderr, "ax: Client inventory: %v\n", v.InventoryErr)
	}
	if jsonOut {
		rep := listReport(v)
		if popupViewers && !federated {
			for i, s := range v.Sessions {
				if run := s.ManagedRun; s.Host == "" && s.Managed && run != nil && run.RunID == s.ManagedRunID && run.PopupSources != nil {
					rep.Sessions[i].PopupSources = &run.PopupSources
				}
			}
		}
		encodeReport(rep)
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
	host, rest, err := dehostErr(args, false)
	exitOnError(err, 2, "ax preview:")
	if host != "" {
		a.remoteVerb("preview", host, rest, false)
		return
	}
	if len(rest) < 1 {
		exitf(1, "ax: preview needs a session id")
		return
	}
	cfg := loadConfig()
	if adopt.IsNativeID(rest[0]) {
		loc, id, screen, err := service.ReadNativePreview(context.Background(), cfg, a.mux, rest[0])
		exitOnError(err, 1, "ax preview:")
		id = view.ScreenText(cmp.Or(id, "not linked"))
		fmt.Printf("Location: %s\nSession: %s\n\n%s\n", loc.DisplayPath(), view.Clip(id, 256), view.ScreenText(screen))
		return
	}
	db := models.Load()
	if s, n := resolveLocalSession(rest[0], session.Index(cfg)); n == 1 {
		body, err := service.ReadLocalPreview(cfg, a.mux, nil, s, "", false)
		exitOnError(err, 1, "ax preview:")
		if body.Kind == service.PreviewText {
			fmt.Print(view.PreviewText(body.Text, body.Truncated))
		} else {
			fmt.Print(view.Preview(db, s, body.Turns))
		}
		return
	}
	exitf(1, "ax: session not found: %v", rest[0])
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
	results := a.searchResultsWithDetails(cfg, sessions, query, jsonOut)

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
	return a.searchResultsWithDetails(cfg, sessions, query, true)
}

func (a App) searchResultsWithDetails(cfg config.Config, sessions []session.Session, query string, withDetails bool) []SearchResult {
	if strings.TrimSpace(query) == "" {
		return []SearchResult{}
	}
	var rt map[string]state.Runtime
	if withDetails {
		rt = state.ComputeWithConfig(cfg, sessions, adopt.Locators(a.mux, sessions, cfg.HarnessNames()), nil)
	}
	results := []SearchResult{}
	for match := range service.SearchTranscripts(cfg, sessions, query, service.TranscriptSearch{PerFile: searchHitCap}) {
		s := match.Row
		res := SearchResult{
			ID:        s.ID,
			Harness:   s.Harness,
			Name:      s.Name,
			Title:     s.Title,
			Project:   session.LabelValue(s.Labels, "project"),
			Group:     s.Group,
			Labels:    s.Labels,
			Dir:       s.Dir,
			Model:     s.Model,
			CtxTok:    s.CtxTok,
			CtxWindow: s.CtxWindow,
			Last:      s.Last,
			Cost:      s.Cost,
			HasCost:   s.HasCost,
			Hits:      len(match.Lines),
		}
		if withDetails {
			res.State = flatState(*s, rt[s.ID])
			res.Snippets = snippetLines(match.File, match.Lines, searchSnippetCap)
		}
		results = append(results, res)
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
	out := service.ReadSnippetLines(file, lines, limit)
	for i, line := range out {
		out[i] = view.Fit(line, 200)
	}
	return out
}

func (a App) remoteSearch(hostByName map[string]config.Host, hosts []view.HostStatus, query string) map[string]bool {
	hits, err := service.SearchPeerTranscripts(context.Background(), hostByName, hosts, query)
	if err != nil {
		axlog.Printf("remote search: %v", err)
	}
	out := make(map[string]bool, len(hits))
	for _, hit := range hits {
		out[hit.Host+"/"+hit.ID] = true
	}
	return out
}

func (a App) listView(group string, arch retention.ArchiveFilter, federated bool) finder.View {
	cfg := loadConfig()
	m := mux.ProbeForInventory(a.mux, cfg)
	var remote []session.Session
	var remoteState map[string]state.Runtime
	var wg sync.WaitGroup
	if federated {
		wg.Go(func() {
			remote, remoteState = federatedHostsWithFilter(hostreg.Merge(cfg.Hosts), retention.All)
		})
	}
	index := service.IndexCatalog(cfg, m)
	wg.Wait()
	local := finder.HostUpdate{Config: cfg, Sessions: append(index.Sessions, remote...), RemoteState: remoteState}
	local.DiscoverLocal(m, index.Inventory, index.InventoryErr, false)
	sessions := retention.FilterSessions(local.Sessions, arch)
	if group != "" {
		sessions = filterGroup(sessions, group)
	}
	return finder.View{Config: composeCols(cfg, len(remoteState) > 0), Sessions: sessions,
		Inventory: local.Inventory, InventoryErr: local.InventoryErr, Meta: local.Meta, OMPViews: local.OMPViews, Targets: local.Targets}
}

func listReport(v finder.View) wire.Report {
	host, _ := os.Hostname()
	rep := wire.Report{
		SchemaVersion: wire.SchemaVersion, NodeID: axdir.LoadOrCreateNodeID(v.Config.NodeID), Hostname: host, GeneratedAt: time.Now(),
		Sessions: make([]wire.Session, len(v.Sessions)), Capability: capabilityReport(v.Config),
	}
	var nativeByLoc map[string][]string
	addNative := func(loc, id string) {
		if nativeByLoc == nil {
			nativeByLoc = make(map[string][]string)
		}
		nativeByLoc[loc] = append(nativeByLoc[loc], id)
	}
	if v.InventoryErr != nil {
		v.Inventory = nil
	}
	var targets service.CatalogTargets
	if v.Targets != nil && v.Inventory != nil {
		targets = *v.Targets
	} else {
		targets.Keys = adopt.LiveTargetKeys(v.Inventory)
	}
	for i, s := range v.Sessions {
		key := session.Key(s)
		m := v.Meta[key]
		s.Last = view.LastEvent(s, m)
		rep.Sessions[i] = toWire(s, m.Runtime)
		rep.Sessions[i].ID = key
		if s.Host == "" {
			rep.Sessions[i].LocationKeys = targets.Keys[key]
			rep.Sessions[i].PreferredLocationKey = targets.Preferred[key]
			slices.Sort(rep.Sessions[i].LocationKeys)
			if s.Managed {
				for _, loc := range targets.Keys[key] {
					addNative(loc, key)
				}
			}
		}
		native := v.OMPViews[key].NativeID
		if (s.LivePane != "" || native != "") && s.Host == "" && v.Inventory != nil {
			rep.Sessions[i].ViewPaneID = native
			p := v.Inventory.LiveSessions[cmp.Or(native, key)]
			if id := targets.PreSave[key]; id != "" {
				rep.Sessions[i].ID = id
				rep.Sessions[i].Format = s.Harness
			}
			// Ephemeral pane handles aren't stored in Location history.
			if p.Location.IsTarget() {
				addNative(p.Location.Key(), rep.Sessions[i].ID)
			}
		}
	}
	// Only export live local mux Locations belonging to this node (never
	// transitively re-broadcasting peer Locations from other hosts).
	if v.Inventory != nil && v.Inventory.Scope != "" {
		rep.ActiveMuxes = reportActiveMuxes(v.Inventory)
		rep.Locations = reportLocalLocations(v.Inventory, nativeByLoc)
	}
	return rep
}

func reportActiveMuxes(inv *mux.Inventory) []string {
	if inv == nil || inv.Scope == "" {
		return nil
	}
	backend, _, _ := strings.Cut(inv.Scope, ":")
	if backend != "composite" {
		if backend == "" || backend == "none" {
			return nil
		}
		return []string{backend}
	}
	seen := map[string]bool{}
	var out []string
	addInst := func(inst string) {
		if owner, _, ok := strings.Cut(inst, "::"); ok && owner != "" && !seen[owner] {
			seen[owner] = true
			out = append(out, owner)
		}
	}
	for _, rec := range inv.Windows {
		addInst(rec.Instance)
	}
	for _, p := range inv.Panes {
		addInst(p.Location.Instance)
	}
	slices.Sort(out)
	return out
}

func reportLocalLocations(inv *mux.Inventory, nativeByLoc map[string][]string) []wire.Location {
	if inv == nil || len(inv.Windows) == 0 {
		return nil
	}
	panesByLoc := map[string][]mux.Pane{}
	for _, p := range inv.Panes {
		if p.Location.IsTarget() {
			k := p.Location.Key()
			panesByLoc[k] = append(panesByLoc[k], p)
		}
	}
	keys := make([]string, 0, len(inv.Windows))
	for k := range inv.Windows {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]wire.Location, 0, len(keys))
	backend, _, _ := strings.Cut(inv.Scope, ":")
	for _, k := range keys {
		rec := inv.Windows[k]
		shellOnly := false
		if rec.IsTarget() {
			ps := panesByLoc[k]
			if len(ps) > 0 {
				shellOnly = true
				for _, p := range ps {
					if !p.Shell() || p.SessionID != "" {
						shellOnly = false
						break
					}
				}
			}
		}
		var localAgents []string
		for _, id := range rec.Agents {
			if inv.LiveSessions != nil && inv.LiveSessions[id].Location.Key() != k {
				continue
			}
			if id != "" && !strings.Contains(id, "/") {
				localAgents = append(localAgents, id)
			}
		}
		for _, id := range nativeByLoc[k] {
			if id != "" && !strings.Contains(id, "/") && !slices.Contains(localAgents, id) {
				localAgents = append(localAgents, id)
			}
		}
		owner := backend
		if backend == "composite" {
			owner, _, _ = mux.UnwrapValue(rec.Instance)
		}
		out = append(out, wire.Location{
			Mux:         owner,
			Instance:    rec.Instance,
			SessionID:   rec.SessionID,
			Session:     rec.Session,
			WindowID:    rec.WindowID,
			Window:      rec.Window,
			DisplayName: rec.DisplayName(),
			DisplayPath: rec.DisplayPath(),
			ShellOnly:   shellOnly,
			Agents:      localAgents,
			Dirs:        slices.Clone(rec.Dirs),
		})
	}
	return out
}

func encodeReport(rep any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	exitOnError(enc.Encode(rep), 1, "ax:")
}

func toWire(s session.Session, r state.Runtime) wire.Session {
	if s.Host == "" && s.ManagedRun != nil {
		r.ManagedRunID = s.ManagedRun.RunID
	}
	return wire.Session{Details: s.Details, Runtime: r, Managed: s.Managed, ManagedLaunchID: adopt.ManagedLaunchID(s), ObservedOnly: s.ObservedOnly, Format: s.Format, Lifecycle: state.Lifecycle(r), Ephemeral: state.Ephemeral(s.Parent), IdleSince: s.Last, LastOpened: s.LastOpened}
}

const (
	fanoutTimeout         = 3 * time.Second
	remoteRefreshInterval = 5 * time.Second
	remoteMaxBackoff      = 60 * time.Second
)

func remoteBackoff(fails int) time.Duration {
	if fails <= 0 {
		return remoteRefreshInterval
	}
	return min(remoteRefreshInterval<<min(fails, 4), remoteMaxBackoff)
}

type federation struct {
	mu    sync.Mutex
	hosts []config.Host
	got   map[string]hostResult
}

type hostResult struct {
	source      config.Host
	nodeID      string
	report      wire.Report
	sessions    []session.Session
	rt          map[string]state.Runtime
	locations   []finder.RemoteLocation
	state       string
	refreshing  bool
	done        chan struct{}
	failCount   int
	nextRefresh time.Time
	recordedAt  time.Time
}

func newFederation(hosts []config.Host) *federation {
	return &federation{hosts: slices.Clone(hosts), got: map[string]hostResult{}}
}

func (f *federation) updateHosts(hosts []config.Host) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts = slices.Clone(hosts)
	keep := hostsByName(hosts)
	for name, r := range f.got {
		if h, ok := keep[name]; !ok || (r.source.Name != "" && r.source != h) {
			delete(f.got, name)
		}
	}
}

func (f *federation) hostMap() map[string]config.Host {
	f.mu.Lock()
	defer f.mu.Unlock()
	return hostsByName(f.hosts)
}

func (f *federation) record(name string, r hostResult) {
	f.mu.Lock()
	// A slow reply from the previous endpoint must not populate the new one.
	if r.source.Name != "" && !slices.Contains(f.hosts, r.source) {
		f.mu.Unlock()
		return
	}
	// Pin the node for this picker's lifetime. A refresh can finish while a
	// selection from the previous frame is still being handed off.
	if pinned := f.got[name].nodeID; pinned != "" {
		if r.state == view.HostOnline && r.nodeID != pinned {
			r = hostResult{source: r.source, state: view.HostStale}
		}
		r.nodeID = pinned
	}
	now := time.Now()
	record := false
	if r.state == view.HostOnline {
		r.failCount = 0
		r.recordedAt = f.got[name].recordedAt
		if now.Sub(r.recordedAt) >= 30*time.Second && axdir.ValidNodeID(r.nodeID) && r.nodeID == strings.TrimSpace(r.report.NodeID) {
			record, r.recordedAt = true, now
		}
	} else {
		r.failCount = f.got[name].failCount + 1
	}
	r.nextRefresh = now.Add(remoteBackoff(r.failCount))
	f.got[name] = r
	f.mu.Unlock()
	if record {
		recordHostReport(r.source, r.report, now)
	}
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
	for i := range r.report.Sessions {
		if r.report.Sessions[i].ID != id {
			continue
		}
		r.report.Sessions[i].Archived = archived
		if archived {
			r.report.Sessions[i].ArchivedAt = now
		} else {
			r.report.Sessions[i].ArchivedAt = time.Time{}
		}
	}
	f.got[host] = r
}

func (f *federation) refresh(now time.Time, updated func(config.Host, hostResult)) *sync.WaitGroup {
	return f.refreshHost(now, config.Host{}, updated)
}

func (f *federation) refreshHost(now time.Time, only config.Host, updated func(config.Host, hostResult)) *sync.WaitGroup {
	var wg sync.WaitGroup
	f.mu.Lock()
	defer f.mu.Unlock()
	fetch := fetchHostFn
	for _, h := range f.hosts {
		r := f.got[h.Name]
		if (only.Name != "" && h != only) || r.refreshing || now.Before(r.nextRefresh) {
			continue
		}
		done := make(chan struct{})
		r.refreshing = true
		r.done = done
		r.source = h
		f.got[h.Name] = r
		wg.Go(func() {
			defer close(done)
			var r hostResult
			if fetch != nil {
				ss, rt, st := fetch(h)
				r = hostResult{sessions: ss, rt: rt, state: st, report: hostReportFromSessions(h.Name, ss, rt)}
			} else {
				r = fetchHostResult(h)
			}
			r.source = h
			f.record(h.Name, r)
			if updated != nil {
				updated(h, r)
			}
		})
	}
	return &wg
}

func hostReportFromSessions(host string, ss []session.Session, rt map[string]state.Runtime) wire.Report {
	rep := wire.Report{
		SchemaVersion: wire.SchemaVersion,
		Hostname:      host,
		Sessions:      make([]wire.Session, 0, len(ss)),
	}
	for _, s := range ss {
		ws := wire.Session{Details: s.Details, Format: s.Format, Managed: s.Managed}
		if r, ok := rt[session.Key(s)]; ok {
			ws.Runtime = r
		}
		rep.Sessions = append(rep.Sessions, ws)
	}
	return rep
}

// peerReportFetcher serves peer reports from the picker's shared federation
// cache (waiting on any already in-flight refresh) so AXQL queries reuse peer
// Sessions, Locations, and NodeIDs without firing duplicate SSH polls.
func (f *federation) peerReportFetcher() service.PeerReportFetcher {
	if f == nil {
		return appPeerReportFetcher()
	}
	return func(ctx context.Context, h config.Host) (wire.Report, error) {
		// While the modal is open periodic picker refreshes can be paused.
		// Refresh only this requested host, respecting the shared backoff.
		f.refreshHost(time.Now(), h, nil)
		for range 2 {
			f.mu.Lock()
			r, ok := f.got[h.Name]
			if ok && r.source == h && r.refreshing && r.done != nil {
				wait := r.done
				f.mu.Unlock()
				select {
				case <-wait:
					continue
				case <-ctx.Done():
					return wire.Report{}, ctx.Err()
				}
			}
			if ok && r.source == h && r.state != "" && r.state != view.HostPending {
				rep, st := r.report, r.state
				f.mu.Unlock()
				if st != view.HostOnline {
					return wire.Report{}, fmt.Errorf("host %s: %s", h.Name, st)
				}
				return rep, nil
			}
			f.mu.Unlock()
			return wire.Report{}, fmt.Errorf("host %s: %s", h.Name, view.HostPending)
		}
		return wire.Report{}, fmt.Errorf("host %s: %s", h.Name, view.HostPending)
	}
}

func (f *federation) nodeID(host config.Host) string {
	if f == nil {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.got[host.Name]
	if r.source != host || r.state != view.HostOnline {
		return ""
	}
	return r.nodeID
}

func (f *federation) snapshot(localCount int) ([]session.Session, map[string]state.Runtime, []view.HostStatus) {
	ss, rt, hosts, _ := f.snapshotWithLocations(localCount)
	return ss, rt, hosts
}

func (f *federation) snapshotWithLocations(localCount int) ([]session.Session, map[string]state.Runtime, []view.HostStatus, []finder.RemoteLocation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hosts) == 0 {
		return nil, map[string]state.Runtime{}, nil, nil
	}
	var sessions []session.Session
	var locations []finder.RemoteLocation
	rt := map[string]state.Runtime{}
	hosts := []view.HostStatus{{Name: "local", State: view.HostLocal, Sessions: localCount}}
	localNodeID := axdir.LoadOrCreateNodeID(loadConfig().NodeID)
	suppressed := service.ClassifyPeerNodeIDs(f.hosts, localNodeID, func(name string) (string, bool) {
		return f.got[name].nodeID, f.got[name].state == view.HostOnline
	})
	for _, h := range f.hosts {
		if suppressed[h.Name] != "" {
			continue
		}
		r := f.got[h.Name]
		status := view.HostStatus{Name: h.Name, State: cmp.Or(r.state, view.HostPending), Sessions: len(r.sessions)}
		if r.state == view.HostOnline {
			status.AXQLKey = service.VerifiedAXQLHostKey(r.nodeID)
			sessions = append(sessions, r.sessions...)
			locations = append(locations, r.locations...)
			maps.Copy(rt, r.rt)
		}
		hosts = append(hosts, status)
	}
	return sessions, rt, hosts, locations
}

func (a App) fedSnapshot(fed *federation) finder.HostUpdate {
	return a.pickIndex(fed, true)
}

func (a App) pickIndex(fed *federation, refreshPeers bool) finder.HostUpdate {
	ncfg, err := config.Load()
	if err != nil {
		return finder.HostUpdate{Err: err}
	}
	ncfg.Hosts = hostreg.Merge(ncfg.Hosts)
	if fed != nil {
		fed.updateHosts(ncfg.Hosts)
		if refreshPeers {
			fed.refresh(time.Now(), nil)
		}
	}
	index := service.IndexCatalog(ncfg, a.mux)
	update := pickSnapshot(ncfg, index.Sessions, fed)
	update.Inventory, update.InventoryErr = index.Inventory, index.InventoryErr
	return update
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
	var remoteLocs []finder.RemoteLocation
	if fed != nil {
		var remote []session.Session
		remote, rt, roster, remoteLocs = fed.snapshotWithLocations(len(local))
		all = append(all, remote...)
	}
	return finder.HostUpdate{
		Sessions:        pickerSessions(all),
		Config:          composeCols(cfg, len(rt) > 0),
		RemoteState:     rt,
		RemoteLocations: remoteLocs,
		Hosts:           roster,
	}
}

var fetchHostFn func(config.Host) ([]session.Session, map[string]state.Runtime, string)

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

func fetchHostResult(h config.Host) hostResult {
	rep, status, _ := fetchReport(h, "list", "--json", "--all")
	if status != view.HostOnline {
		return hostResult{state: status}
	}
	if !service.ValidPeerReportVersion(rep) {
		return hostResult{state: view.HostStale}
	}
	sessions, rt := service.UnpackPeerSessions(h.Name, rep)
	locs := remoteLocationsFromWire(h.Name, rep.Locations)
	if rep.Capability != nil {
		backend := strings.ToLower(strings.TrimSpace(rep.Capability.Mux))
		if backend != "" && backend != "composite" && backend != "none" && len(rep.ActiveMuxes) <= 1 {
			for i := range locs {
				if locs[i].Mux == "" {
					locs[i].Mux = backend
				}
			}
		}
	}
	return hostResult{
		nodeID:    strings.TrimSpace(rep.NodeID),
		report:    rep,
		sessions:  sessions,
		rt:        rt,
		locations: locs,
		state:     view.HostOnline,
	}
}

func remoteLocationsFromWire(host string, locs []wire.Location) []finder.RemoteLocation {
	if len(locs) == 0 {
		return nil
	}
	out := make([]finder.RemoteLocation, 0, len(locs))
	for _, wl := range locs {
		ml, agents, ok := service.UnpackPeerLocation(host, wl)
		if !ok {
			continue
		}
		out = append(out, finder.RemoteLocation{
			LocationRecord: mux.LocationRecord{
				Location: ml,
				Agents:   agents,
				Latest:   slices.Clone(agents),
				Dirs:     slices.Clone(wl.Dirs),
			},
			Host:      host,
			Mux:       strings.ToLower(strings.TrimSpace(wl.Mux)),
			ShellOnly: wl.ShellOnly,
		})
	}
	return out
}

func fromWire(ws wire.Session, host string) session.Session {
	return service.PeerSession(ws, host)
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

func externalShellCommand(plan nativeCommand) string {
	cmd := nativeShellCommand(plan.Argv)
	if len(plan.Env) > 0 {
		ops := make([]shell.Op, 0, len(plan.Env))
		for _, kv := range plan.Env {
			if k, v, ok := strings.Cut(kv, "="); ok {
				ops = append(ops, shell.SetLiteral(k, v))
			}
		}
		if len(ops) > 0 {
			cmd = shell.InheritEnv(ops, cmd)
		}
	}
	if plan.Dir != "" {
		cmd = "cd " + shell.Quote(plan.Dir) + " && " + cmd
	}
	return cmd
}

func resumeCmd(h config.Harness, s session.Session, override *string) string {
	if strings.HasPrefix(h.Format, "adapter:") {
		if plan, err := resumePlan(h, s, override); err == nil && len(plan.Argv) > 0 {
			return externalShellCommand(plan)
		}
	}
	if len(h.ResumeArgv) > 0 {
		cmd := nativeShellCommand(resumeArgv(h, s, override))
		if s.Dir != "" {
			cmd = "cd " + shell.Quote(s.Dir) + " && " + cmd
		}
		return transcriptCommand(h, cmp.Or(s.Database, s.File), cmd)
	}

	return legacyResumeCmd(h, s, override)
}

func legacyResumeCmd(h config.Harness, s session.Session, override *string) string {
	values := harness.ResumeTemplateValues(h, s)
	if strings.HasPrefix(values["model"], "<") {
		values["model"] = ""
	}
	values["args"] = argsFor(h, override)
	cmd := fillTemplate(h.Resume, values)
	return transcriptCommand(h, cmp.Or(s.Database, s.File), cmd)
}

func launchCmd(h config.Harness, override *string, newid, dir string) string {
	if strings.HasPrefix(h.Format, "adapter:") {
		if plan, err := launchPlan(h, dir, newid, argsFor(h, override)); err == nil && len(plan.Argv) > 0 {
			return externalShellCommand(plan)
		}
	}
	return legacyLaunchCmd(h, override, newid, dir)
}

func legacyLaunchCmd(h config.Harness, override *string, newid, dir string) string {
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
