package app

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/dirs"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/harness"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/remap"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/search"
	"github.com/agentswitch-org/ax/internal/service"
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
	var windowInv mux.Inventory
	failed := false
	fail := func(id, action string, err error) {
		reportAttachError(id, action, err)
		failed = true
	}
	var opened []string
	for _, s := range choice.Picked {
		if s.NonAgent {
			if single {
				if err := adopt.FocusNonAgent(a.mux, s.ID, cfg.HarnessNames()); err != nil {
					fail(s.ID, "focus pane", err)
				}
			}
			continue
		}
		if observation, ok := choice.OMPViews[session.Key(s)]; ok {
			if single {
				if err := a.focusObservedOMP(cfg, s, observation.NativeID); err != nil {
					fail(s.ID, "focus terminal", err)
				}
			}
			continue
		}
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
			windowFor, windowInv, err = a.sessionWindowsWithInventory(cfg, choice.Sessions)
			if err != nil {
				fail(key, "read mux inventory", err)
				break
			}
		}
		if s.Host != "" {
			if epErr := checkChoiceRemoteEndpoint(hostByName, s, windowInv); epErr != nil {
				fail(key, "open window", epErr)
				continue
			}
		}
		if !hasExactLivePane(windowInv, key, "") {
			if uErr := windowInv.UnverifiedSessionError(key, s.Harness, cfg.Harnesses); uErr != nil {
				fail(key, "open window", uErr)
				continue
			}
		}
		if win := windowFor(s, ""); win != "" {
			if single {
				if err := a.focusSession(s, win, &windowInv); err != nil {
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
			var host config.Host
			if s.Host != "" {
				var ok bool
				host, ok = hostByName[s.Host]
				if !ok {
					fail(key, "open window", fmt.Errorf("unknown host %q", s.Host))
					continue
				}
			}
			if err := a.openSessionWindow(cfg, byName[s.Harness], host, s, key, override, single, choice.ResumeLocations[key]); err != nil {
				fail(key, "open window", err)
			} else {
				opened = append(opened, key)
			}
			continue
		}
		if s.Host != "" {
			host, ok := hostByName[s.Host]
			if !ok {
				fail(key, "transport", fmt.Errorf("unknown host %q", s.Host))
				continue
			}
			cmd, err := remoteInteractiveCommand(host, attachArgs(s.ID, override)...)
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
	if err := harness.CheckAttachBusy(h, s); err != nil {
		return err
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
	return harness.ResumeSupported(h, s)
}

func reportAttachError(id, action string, err error) {
	fmt.Fprintf(os.Stderr, "ax: attach %s: %s: %v\n", id, action, err)
}

// A display-only match may visit the same native terminal, never launch a
// replacement. Recheck the journal as well as the handle: /new keeps the PID.
func (a App) focusObservedOMP(cfg config.Config, s session.Session, native string) error {
	ctx := context.Background()
	indexed := session.Index(cfg)
	_, _, inv, err := service.DiscoverForView(ctx, a.mux, mux.BackendName(a.mux, cfg), indexed, cfg.HarnessNames(), nil, nil)
	if err != nil {
		return err
	}
	if service.ObserveOMPViews(ctx, a.mux, inv, indexed)[s.ID].NativeID != native {
		return errors.New("Session changed; refresh and select it again")
	}
	return a.focusSession(s, inv.LiveSessions[native].Target(), inv)
}

func (a App) loadPickView() finder.View {
	cfg, err := config.Load()
	if err != nil {
		return finder.View{Err: err}
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	db := models.Load()
	base := cfg
	var sessions []session.Session
	var preInv *mux.Inventory
	var preInvErr error
	inspector, hasLocations := a.mux.(mux.Inspector)
	var initWG sync.WaitGroup
	initWG.Go(func() {
		sessions = pickerSessions(session.Index(cfg))
	})
	if hasLocations && a.mux.Active() {
		initWG.Go(func() {
			inv, err := inspector.Inventory()
			preInv, preInvErr = &inv, err
		})
	}
	initWG.Wait()
	remoteState := map[string]state.Runtime{}
	fed := newFederation(cfg.Hosts)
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
	if len(sessions) == 0 && !hasHosts && !(hasLocations && a.mux.Active()) {
		return finder.View{}
	}
	cfg = composeCols(cfg, false)

	local := finder.HostUpdate{Config: cfg, Sessions: sessions, RemoteState: remoteState}
	agents, loc := local.DiscoverLocal(a.mux, preInv, preInvErr, true)
	sessions, meta := local.Sessions, local.Meta

	remoteSearch := func(q string) map[string]bool {
		_, _, hosts := fed.snapshot(0)
		if len(hosts) == 0 {
			return nil
		}
		return a.remoteSearch(fed.hostMap(), hosts, q)
	}

	v := finder.View{
		Inventory: local.Inventory, InventoryErr: local.InventoryErr, OMPViews: local.OMPViews,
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
		Reindex:       func() finder.HostUpdate { return a.fedSnapshot(fed) },
	}
	if _, ok := a.mux.(mux.AgentPlacer); ok && a.mux.Active() {
		v.OnPlace = a.placeSessions
	}
	if muxHasWindows(a.mux) {
		v.OnOpenWindows = a.openWindows
	}
	if a.mux != nil && a.mux.Active() {
		v.RestorePlan = local.WithRestorePlan(a.restoreSummaryFromFed(fed, cfg, agents, loc, local.Inventory)).RestorePlan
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
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	// A name prompt can outlive the host configuration that supplied the row.
	if host.Name == "" || hostsByName(cfg.Hosts)[host.Name] != host {
		return errors.New("host changed; refresh Sessions and try again")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err = service.UpdatePeerMeta(ctx, cfg, host.Name, id, service.MetaPatch{Name: &name})
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (a App) applyArchiveChanges(hostByName map[string]config.Host, fed *federation, changes []finder.ArchiveChange) map[string]error {
	errs := map[string]error{}
	type hostBatchKey struct {
		host     string
		archived bool
	}
	remoteBatches := map[hostBatchKey][]finder.ArchiveChange{}
	for _, ch := range changes {
		s := ch.Session
		key := session.Key(s)
		if s.NonAgent || adopt.IsNonAgentID(s.ID) {
			errs[key] = errors.New("not an agent Session")
			continue
		}
		if s.Host == "" {
			// Persist the selected row, never the current occupant of its pane.
			if s.LivePane != "" && !adopt.IsNativeID(s.ID) {
				errs[key] = errors.New("pane identity changed; refresh Sessions")
			} else if err := meta.SetArchived(s.ID, ch.Archived, s.ArchiveOwner); err != nil {
				errs[key] = err
			}
			continue
		}
		if _, ok := hostByName[s.Host]; !ok {
			errs[key] = fmt.Errorf("unknown host %q", s.Host)
			continue
		}
		bk := hostBatchKey{host: s.Host, archived: ch.Archived}
		remoteBatches[bk] = append(remoteBatches[bk], ch)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for bk, batch := range remoteBatches {
		h := hostByName[bk.host]
		wg.Go(func() {
			var args []string
			if bk.archived {
				args = append(args, "archive", "--force")
			} else {
				args = append(args, "unarchive")
			}
			for _, ch := range batch {
				args = append(args, ch.Session.ID)
			}
			if _, err := remoteOutput(h, remoteVerbTimeout, args...); err == nil {
				if fed != nil {
					for _, ch := range batch {
						fed.setArchived(bk.host, ch.Session.ID, bk.archived)
					}
				}
				return
			} else if len(batch) == 1 {
				mu.Lock()
				errs[session.Key(batch[0].Session)] = err
				mu.Unlock()
				return
			}
			// Batch call failed (e.g. one invalid ID or older remote ax); fall back per ID.
			for _, ch := range batch {
				var err error
				if bk.archived {
					_, err = remoteOutput(h, remoteVerbTimeout, "archive", "--force", ch.Session.ID)
				} else {
					_, err = remoteOutput(h, remoteVerbTimeout, "unarchive", ch.Session.ID)
				}
				if err != nil {
					mu.Lock()
					errs[session.Key(ch.Session)] = err
					mu.Unlock()
				} else if fed != nil {
					fed.setArchived(bk.host, ch.Session.ID, bk.archived)
				}
			}
		})
	}
	wg.Wait()
	return errs
}

func hasExactLivePane(inv mux.Inventory, id, exclude string) bool {
	if id == "" {
		return false
	}
	for _, p := range inv.Panes {
		if p.SessionID == id && p.Target() != exclude {
			return true
		}
	}
	return false
}

func checkChoiceRemoteEndpoint(hostByName map[string]config.Host, s session.Session, inv mux.Inventory) error {
	if s.Host == "" {
		return nil
	}
	choiceHost, ok := hostByName[s.Host]
	if !ok {
		return fmt.Errorf("unknown host %q", s.Host)
	}
	key := session.Key(s)
	if p, found := mux.SessionPane(inv.Panes, key); found && p.Endpoint != "" {
		if !mux.RemoteEndpointTagMatches(choiceHost, p.Endpoint, p.Cwd) {
			return fmt.Errorf("remote host endpoint for %q changed before focus", key)
		}
	}
	freshCfg, err := config.Load()
	if err != nil {
		return err
	}
	freshHost, ok := hostsByName(hostreg.Merge(freshCfg.Hosts))[s.Host]
	if !ok {
		return fmt.Errorf("host %q was removed from configuration", s.Host)
	}
	if ep := mux.RemoteEndpointTag(choiceHost); ep != "" && !mux.RemoteEndpointTagMatches(freshHost, ep) {
		return fmt.Errorf("remote host endpoint for %q changed before focus", key)
	}
	return nil
}

func (a App) sessionWindows(cfg config.Config, sessions []session.Session) (func(session.Session, string) string, error) {
	fn, _, err := a.sessionWindowsWithInventory(cfg, sessions)
	return fn, err
}

func (a App) sessionWindowsWithInventory(cfg config.Config, sessions []session.Session) (func(session.Session, string) string, mux.Inventory, error) {
	var inv mux.Inventory
	var panes []mux.Pane
	if muxHasWindows(a.mux) {
		if inspector, ok := a.mux.(mux.Inspector); ok {
			var err error
			inv, err = inspector.Inventory()
			if err != nil {
				return nil, inv, err
			}
			_, _, reconciled, err := adopt.DiscoverWithInventory(a.mux, sessions, cfg.HarnessNames(), &inv, nil)
			if err != nil {
				return nil, inv, err
			}
			if reconciled != nil {
				inv = *reconciled
			}
			panes = inv.Panes
		} else {
			panes = a.mux.Panes()
		}
	}
	var matched map[string]mux.Pane
	return func(s session.Session, exclude string) string {
		if s.Host == "" && cmp.Or(s.Format, s.Harness) == "omp" {
			if p, ok := mux.OMPPane(panes, s.ID); ok && p.Target() != exclude && (exclude == "" || p.Locator != exclude) {
				return p.Target()
			}
			return ""
		}
		if p, ok := inv.LiveSessions[session.Key(s)]; ok && p.Target() != exclude && (exclude == "" || p.Locator != exclude) {
			return p.Target()
		}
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
	}, inv, nil
}

func (a App) focusSession(s session.Session, window string, inv *mux.Inventory) error {
	if err := mux.FocusSession(a.mux, inv, window); err != nil {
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
	remoteByHost := map[string][]session.Session{}
	for _, s := range picked {
		if s.Host == "" {
			if err := a.killLocal(s.ID); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", session.Key(s), err))
			}
			continue
		}
		if _, ok := hostByName[s.Host]; !ok {
			errs = append(errs, fmt.Errorf("%s: unknown host %q", session.Key(s), s.Host))
			continue
		}
		remoteByHost[s.Host] = append(remoteByHost[s.Host], s)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for host, batch := range remoteByHost {
		h := hostByName[host]
		wg.Go(func() {
			args := make([]string, 0, 1+len(batch))
			args = append(args, "kill")
			for _, s := range batch {
				args = append(args, s.ID)
			}
			if _, err := remoteOutput(h, remoteVerbTimeout, args...); err == nil {
				return
			} else if len(batch) == 1 {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", session.Key(batch[0]), err))
				mu.Unlock()
				return
			}
			for _, s := range batch {
				if _, err := remoteOutput(h, remoteVerbTimeout, "kill", s.ID); err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("%s: %w", session.Key(s), err))
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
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
	windowFor, windowInv, err := a.sessionWindowsWithInventory(cfg, sessions)
	if err != nil {
		return 0, fmt.Errorf("read mux inventory: %w", err)
	}
	for _, s := range picked {
		if s.Host == "" {
			s.ID = resolveIDFromSessions(s.ID, sessions)
		}
		key := session.Key(s)
		if slices.Contains(openedKeys, key) {
			continue
		}
		if s.Host != "" {
			if epErr := checkChoiceRemoteEndpoint(hostByName, s, windowInv); epErr != nil {
				axlog.Printf("open window %s: %v", key, epErr)
				errs = append(errs, fmt.Errorf("%s: %w", key, epErr))
				continue
			}
		}
		if !hasExactLivePane(windowInv, key, "") {
			if uErr := windowInv.UnverifiedSessionError(key, s.Harness, cfg.Harnesses); uErr != nil {
				axlog.Printf("open window %s: %v", key, uErr)
				errs = append(errs, fmt.Errorf("%s: %w", key, uErr))
				continue
			}
		}
		if windowFor(s, "") != "" {
			continue
		}
		var err error
		if s.Host == "" && s.Dir != "" && !config.DirExists(s.Dir) {
			err = fmt.Errorf("directory does not exist: %s", s.Dir)
		} else if s.Host != "" {
			h, ok := hostByName[s.Host]
			if !ok {
				err = fmt.Errorf("unknown host %q", s.Host)
			} else {
				err = a.openSessionWindow(cfg, byName[s.Harness], h, s, key, &empty, false, locations[key])
			}
		} else {
			err = a.openSessionWindow(cfg, byName[s.Harness], config.Host{}, s, key, &empty, false, locations[key])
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
	var dir, cmd, endpoint string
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
		dir, cmd, endpoint, err = sessionWindowCommand(h, host, s, override)
	}
	if err != nil {
		return err
	}
	// Enter visits the remote Session, even if the picker remembers a
	// Location. A local Tern viewer must never restore or split that Target.
	if focus && s.Host != "" {
		if host.Name != s.Host || key != session.Key(s) {
			return errors.New("remote Session changed; refresh and select it again")
		}
		if handled, err := mux.VisitTernSSH(a.mux, key, ternSSHViewerTitle(s), dir, cmd, endpoint); handled {
			if err == nil {
				recordOpened(s)
			}
			return err
		}
	}
	if location.WindowID != "" {
		restorer, ok := a.mux.(mux.WindowRestorer)
		if !ok {
			return errors.New("this multiplexer cannot restore a location")
		}
		err = restorer.RestoreWindow(location, mux.AgentPlacement{Agent: key, Dir: dir, Command: cmd, Title: location.Window, Harness: s.Harness, Endpoint: endpoint}, focus)
	} else {
		title := view.WindowTitle(s, mux.EffectiveMuxName(cfg))
		if endpoint != "" {
			if eo, ok := a.mux.(mux.EndpointOpener); ok {
				err = eo.OpenWithEndpoint(dir, title, cmd, key, muxTargetFor(s.Labels, cfg.MuxGroup), endpoint, focus)
			} else {
				err = a.mux.Open(dir, title, cmd, key, muxTargetFor(s.Labels, cfg.MuxGroup), focus)
			}
		} else {
			err = a.mux.Open(dir, title, cmd, key, muxTargetFor(s.Labels, cfg.MuxGroup), focus)
		}
	}
	if err == nil && focus && (s.Host != "" || len(client) != 0) {
		recordOpened(s)
	}
	return err
}

func ternSSHViewerTitle(s session.Session) string {
	clean := func(text string) string {
		return strings.TrimSpace(strings.Join(strings.FieldsFunc(text, unicode.IsControl), " "))
	}
	label := cmp.Or(clean(s.Name), clean(s.Title), clean(s.ID))
	title := clean(view.WindowTitle(s, "tern")) + " · " + view.Clip(label, 48)
	if strings.HasPrefix(title, "-") {
		title = "ssh " + title
	}
	return title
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

func sessionWindowCommand(h config.Harness, host config.Host, s session.Session, override *string) (string, string, string, error) {
	var cmd, endpoint string
	var err error
	dir := s.Dir
	if s.Host != "" {
		dir = ""
		if mux.HostTransportUsesRelativePaths(host) {
			wd, wdErr := os.Getwd()
			if wdErr != nil || wd == "" {
				return "", "", "", fmt.Errorf("resolve working directory for remote host %q: %w", s.Host, wdErr)
			}
			dir = wd
		}
		fields, ep, ok := mux.ResolveHostTransport(host, dir)
		if !ok {
			if _, _, tErr := host.TransportFields(true); tErr != nil {
				return "", "", "", tErr
			}
			return "", "", "", fmt.Errorf("invalid transport for remote host %q", s.Host)
		}
		endpoint = ep
		cmd, err = remoteInteractiveCommandWithFields(host, fields, attachArgs(s.ID, override)...)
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
	failed := map[string]error{}
	placer := a.mux.(mux.AgentPlacer)
	harnesses, hosts := harnessByName(cfg.Harnesses), hostsByName(cfg.Hosts)
	running := live.Snapshot()
	wasSession := dst.WindowID == ""
	backend := mux.EffectiveMuxName(cfg)
	var placed mux.Location
	empty := ""
	for _, s := range picked {
		key := session.Key(s)
		_, locators, inventory, err := adopt.Discover(a.mux, all, cfg.HarnessNames())
		if err != nil {
			failed[key] = err
			continue
		}
		if inventory == nil {
			failed[key] = errors.New("multiplexer inventory unavailable")
			continue
		}
		if s.Host != "" {
			if epErr := checkChoiceRemoteEndpoint(hosts, s, *inventory); epErr != nil {
				failed[key] = epErr
				continue
			}
		}
		pane, identified := mux.SessionPane(inventory.Panes, key)
		omp := s.Host == "" && cmp.Or(s.Format, s.Harness) == "omp"
		if omp {
			pane, identified = mux.OMPPane(inventory.Panes, s.ID)
		}
		if identified && s.LivePane == "" && s.Host == "" && !pane.SessionVerified {
			if (pane.ScreenObserved && pane.ScreenThreadID != "" && pane.ScreenThreadID != key) ||
				(s.Harness != "" && !mux.PaneCmdMayOwnHarnessForConfig(pane, s.Harness, cfg.HarnessNames(), cfg.Harnesses)) {
				pane, identified = mux.Pane{}, false
			}
		}
		if s.LivePane != "" {
			pane, err = adopt.NativePane(inventory, key, cfg.HarnessNames())
			if err != nil {
				failed[key] = err
				continue
			}
			identified = true
		}
		if !identified {
			if uErr := inventory.UnverifiedSessionError(key, s.Harness, cfg.Harnesses); uErr != nil {
				failed[key] = uErr
				continue
			}
			entry := running[key]
			if locators[key] != "" {
				for _, candidate := range inventory.Panes {
					if !omp && candidate.Locator == locators[key] && mux.PaneMatchesRegisteredEntry(candidate, entry, s.Harness, cfg.HarnessNames(), cfg.Harnesses) {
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
		spec := mux.AgentPlacement{Agent: key, Pane: pane.ID, Title: title, Harness: s.Harness}
		if identified && s.Host != "" {
			if h, ok := hosts[s.Host]; ok {
				spec.Endpoint = cmp.Or(pane.Endpoint, mux.RemoteEndpointTagInDir(h, pane.Cwd))
				spec.RequireEndpoint = pane.Endpoint != ""
			}
			spec.NativePID = pane.PID
		} else if identified && s.Host == "" {
			spec.NativePID = pane.PID
			if pane.ScreenObserved && pane.ScreenThreadID == key {
				wantKey, fallbackCwd := key, pane.Cwd
				spec.VerifyScreen = func(text, cwd string) bool {
					return adopt.VerifyCodexScreenText(text, cmp.Or(cwd, fallbackCwd), wantKey)
				}
			}
		}
		if s.LivePane != "" {
			spec.Agent = pane.SessionID
			spec.NativePID = pane.PID
		}
		if !identified {
			if s.Host == "" && s.LivePane == "" && (cmp.Or(s.Format, s.Harness) == "codex" || mux.IsCodexHarnessName(s.Harness)) {
				wantKey, fallbackCwd := key, s.Dir
				spec.VerifyScreen = func(text, cwd string) bool {
					return adopt.VerifyCodexScreenText(text, cmp.Or(cwd, fallbackCwd), wantKey)
				}
			}
			if s.Host == "" && s.Dir != "" && !config.DirExists(s.Dir) {
				err = fmt.Errorf("directory does not exist: %s", s.Dir)
			} else if s.Host != "" {
				h, ok := hosts[s.Host]
				if !ok {
					err = fmt.Errorf("unknown host %q", s.Host)
				} else {
					spec.Dir, spec.Command, spec.Endpoint, err = sessionWindowCommand(harnesses[s.Harness], h, s, &empty)
				}
			} else {
				spec.Dir, spec.Command, spec.Endpoint, err = sessionWindowCommand(harnesses[s.Harness], config.Host{}, s, &empty)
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

func (a App) Attach(args []string) {
	host, rest, _, routeErr := routeHostErr(args, func(arg string) bool { return arg == "--args" }, false)
	if routeErr != nil {
		exitf(2, "ax attach: %v", routeErr)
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

	id, override, yolo, parseErr := parseAttachArgs(rest)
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
		if argv, err := a.sshAttachNativePane(cfg, id); err != nil {
			reportAttachError(id, "attach over SSH", err)
			exitFn(1)
			return
		} else if len(argv) != 0 {
			recordOpened(session.Session{Details: session.Details{ID: id}})
			if err := execReplaceFn(argv[0], argv, os.Environ()); err != nil {
				reportAttachError(id, "attach over SSH", err)
				exitFn(1)
			}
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
	if file := os.Getenv("AX_OMP_RESUME_FILE"); file != "" && os.Getenv("AX_SESSION_ID") == id {
		if i < 0 || cmp.Or(sessions[i].Format, sessions[i].Harness) != "omp" || sessions[i].File != file {
			exitf(1, "ax: omp transcript for %q changed before resume", id)
			return
		}
	}
	if i < 0 {
		if !yolo && override == nil {
			if argv, err := a.sshAttachLivePane(cfg, id); err != nil {
				reportAttachError(id, "attach over SSH", err)
				exitFn(1)
				return
			} else if len(argv) != 0 {
				if err := execReplaceFn(argv[0], argv, os.Environ()); err != nil {
					reportAttachError(id, "attach over SSH", err)
					exitFn(1)
				}
				return
			}
			// Before the first save the UUID is known only to the route.
			if live.OMPOwners()[id].PID > 0 {
				fresh := session.Session{Details: session.Details{ID: id, Harness: "omp"}}
				windowFor, windowInv, err := a.sessionWindowsWithInventory(cfg, sessions)
				if err == nil {
					if target := windowFor(fresh, mux.CurrentPane(cfg.Mux)); target != "" {
						exitOnError(a.focusSession(fresh, target, &windowInv), 1, "ax: focus omp:")
						return
					}
				}
			}
		}
		exitf(1, "ax: no session %q", id)
		return
	}
	s := sessions[i]
	h := byName[s.Harness]
	if err := resumeSupported(h, s); err != nil {
		reportAttachError(s.ID, "resume", err)
		exitFn(1)
		return
	}
	if !yolo {
		argv, err := a.sshTmuxCommand(cfg.Mux, cfg.Harnesses, h, s, override)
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
		windowFor, windowInv, err := a.sessionWindowsWithInventory(cfg, sessions)
		if err != nil {
			exitf(1, "ax: read mux inventory: %v", err)
			return
		}
		exclude := mux.CurrentPane(cfg.Mux)
		if !hasExactLivePane(windowInv, session.Key(s), exclude) {
			if uErr := windowInv.UnverifiedSessionError(session.Key(s), s.Harness, cfg.Harnesses); uErr != nil {
				reportAttachError(s.ID, "attach", uErr)
				exitFn(1)
				return
			}
		}
		if win := windowFor(s, exclude); win != "" {
			if err := a.focusSession(s, win, &windowInv); err != nil {
				reportAttachError(s.ID, "focus pane", err)
				exitFn(1)
			}
			return
		}
	}

	if yolo {
		if h.SkipPermissions == "" {
			exitf(2, "ax: %s has no configured permission-bypass flag; Session unchanged", s.Harness)
			return
		}
		override = yoloOverride(h, override)
		if strings.TrimSpace(resumeCmd(h, s, override)) == "" {
			reportAttachError(s.ID, "attach", fmt.Errorf("harness has no resume command"))
			exitFn(1)
			return
		}
		if s.Dir != "" && !config.DirExists(s.Dir) {
			reportAttachError(s.ID, "attach", fmt.Errorf("directory does not exist: %s", s.Dir))
			exitFn(1)
			return
		}
		if err := stopForRelaunch(s.ID); err != nil {
			reportAttachError(s.ID, "stop for relaunch", err)
			exitFn(1)
			return
		}
	}
	cmd := resumeCmd(h, s, override)
	if err := localAttachPreflight(h, s, cmd); err != nil {
		reportAttachError(s.ID, "attach", err)
		exitFn(1)
		return
	}
	if err := execSessionFn(h, s, override); err != nil {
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
	if bp != "" && !strings.Contains(" "+base+" ", " "+bp+" ") {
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
	for _, id := range rest {
		id = resolveIDFromSessions(id, sessions)
		if err := a.killLocalWithMux(cfg, m, sessions, id); err != nil {
			fmt.Fprintf(os.Stderr, "ax: kill %s: %v\n", id, err)
			failed = true
		}
	}
	if failed {
		exitFn(1)
	}
}

func (a App) killLocal(id string) error {
	cfg := loadConfig()
	return a.killLocalWithMux(cfg, mux.ProbeForInventory(a.mux, cfg), nil, id)
}

func (a App) killLocalWithMux(cfg config.Config, m mux.Multiplexer, sessions []session.Session, id string) error {
	var err error
	if e, ok := live.Snapshot()[id]; ok && live.Running(e) {
		err = live.Kill(id)
	} else if muxHasWindows(m) {
		var target mux.Pane
		if sessions == nil {
			sessions = session.Index(cfg)
		}
		// An omp owner is reported directly above. A launch tag can survive
		// both /new and replacement of the foreground process.
		i := slices.IndexFunc(sessions, func(s session.Session) bool { return s.Host == "" && s.ID == id })
		if i >= 0 && cmp.Or(sessions[i].Format, sessions[i].Harness) == "omp" {
			return fmt.Errorf("omp has not confirmed Session %q", id)
		}
		unsaved := i < 0 && uuid.Validate(id) == nil
		if _, _, inv, discoverErr := adopt.Discover(m, sessions, cfg.HarnessNames()); discoverErr == nil && inv != nil {
			if p, ok := inv.LiveSessions[id]; ok && !unsaved && p.ID != "" && !p.Shell() {
				target = p
			} else {
				for _, p := range inv.Panes {
					if p.ID == "" || p.Shell() || p.SessionID != id || (unsaved && !p.SessionVerified) {
						continue
					}
					if target.ID != "" && target.ID != p.ID {
						return fmt.Errorf("multiple live panes match session %q; refusing to close ambiguously", id)
					}
					target = p
				}
			}
		} else if _, inspectable := m.(mux.Inspector); !inspectable && !unsaved && !strings.HasPrefix(id, "%") {
			target.ID = id
		}
		if target.ID == "" {
			err = fmt.Errorf("session %q is not running in a known process or pane", id)
		} else {
			err = adopt.CloseSessionPane(m, target, id, cfg.HarnessNames())
		}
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

	newid := ""
	if strings.Contains(h.Launch, "{newid}") || strings.Contains(strings.Join(h.LaunchArgv, " "), "{newid}") {
		newid = uuid.NewString()
	}
	plan, err := harness.PlanLaunch(cfg, h, harness.LaunchPlanOptions{
		Dir: dir, NewID: newid, Args: explicit, RawArgs: args, LegacyCmd: legacyLaunchCmd,
	})
	if err != nil {
		return err
	}
	prepareOpenCode(h, &plan)
	prepareCodexIdentity(h, &plan)
	if muxHasWindows(a.mux) {
		if harness.StockOMPLaunch(h) {
			if err := harness.WrapRoutedLaunch(&plan); err != nil {
				return err
			}
		}
		argv, err := configuredNativeArgv(plan.Argv, cfg.Shell)
		if err != nil {
			return err
		}
		extraOps := make([]shell.Op, 0, len(plan.UnsetEnv)+len(plan.Env))
		for _, key := range plan.UnsetEnv {
			extraOps = append(extraOps, shell.Unset(key))
		}
		for _, entry := range plan.Env {
			key, value, _ := strings.Cut(entry, "=")
			extraOps = append(extraOps, shell.SetLiteral(key, value))
		}
		cmd, err := nativeWindowCommand(argv, newid, extraOps...)
		if err != nil {
			return err
		}
		target := muxTargetFor(seedProjectLabel(nil, plan.Dir), cfg.MuxGroup)
		title := view.NewWindowTitle(plan.Dir, h.Name, mux.EffectiveMuxName(cfg))
		if dst.specified() {
			return a.openNewAt(dst, mux.AgentPlacement{Title: title, Command: cmd, Dir: plan.Dir, Agent: newid})
		}
		return a.mux.Open(plan.Dir, title, cmd, newid, target, true)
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
	if launch.Command != "" || dst.SessionID == "" {
		if handled, err := mux.LaunchInParent(a.mux, dst.Location, launch); handled {
			return err
		}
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
	if owner, _, wrapped := mux.UnwrapLocation(loc); wrapped && owner == "tmux" && mux.DetectedName() == "tern" {
		if insp, ok := a.mux.(mux.Inspector); ok {
			if inv, invErr := insp.Inventory(); invErr == nil {
				_, err = mux.FocusLocation(a.mux, &inv, loc)
				return err
			}
		}
	}
	_, err = windows.FocusLocation(loc)
	return err
}

func (a App) newSession(cfg config.Config, choice finder.Choice) error {
	dst := sessionDestination{Location: choice.NewLocation, owners: choice.TargetOwners, controls: mux.Controls(mux.EffectiveMuxName(cfg))}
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
	stateByName := map[string]string{}
	for _, h := range choice.Hosts {
		stateByName[h.Name] = h.State
		if h.State == view.HostLocal || h.State == view.HostOnline || h.State == view.HostPending {
			names = append(names, h.Name)
		}
	}
	// If the chosen Location's parent/window name references a configured host
	// (e.g. tmux session "Lab worker-a"), put that host first as the default.
	if inferred := inferHostFromLocation(dst.Location, names); inferred != "" {
		names = slices.DeleteFunc(names, func(n string) bool { return n == inferred })
		names = append([]string{inferred}, names...)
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
		dir := ""
		if mux.HostTransportUsesRelativePaths(h) {
			wd, wdErr := os.Getwd()
			if wdErr != nil || wd == "" {
				return fmt.Errorf("resolve working directory for remote host %q: %w", host, wdErr)
			}
			dir = wd
		}
		title := host + "·new"
		if mux.EffectiveName(cfg.Mux) == "tmux" {
			title = host + "-new"
		}
		if dst.specified() {
			return a.openNewAt(dst, mux.AgentPlacement{Dir: dir, Title: title, Command: cmd})
		}
		return a.mux.Open(dir, title, cmd, "", "", true)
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
		p, screen, err := adopt.ReadNativeScreen(a.mux, nil, rest[0], cfg.HarnessNames())
		exitOnError(err, 1, "ax preview:")
		id := view.ScreenText(cmp.Or(p.SessionID, "not linked"))
		fmt.Printf("Target: %s\nSession: %s\n\n%s\n", p.Location.DisplayPath(), view.Clip(id, 256), view.ScreenText(screen))
		return
	}
	db := models.Load()
	sessions := session.Index(cfg)
	id := resolveIDFromSessions(rest[0], sessions)
	for _, s := range sessions {
		if s.ID == id {
			fmt.Print(view.Preview(cfg, db, s))
			return
		}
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
	var rt map[string]state.Runtime
	if withDetails {
		rt = state.ComputeAll(sessions, adopt.Locators(a.mux, sessions, cfg.HarnessNames()))
	}
	matches := search.New(cfg).Matches(query, files, searchHitCap)
	results := make([]SearchResult, 0, len(matches))
	for f, lines := range matches {
		s, ok := fileSess[f]
		if !ok {
			continue
		}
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
			Hits:      len(lines),
		}
		if withDetails {
			res.State = flatState(s, rt[s.ID])
			res.Snippets = snippetLines(f, lines, searchSnippetCap)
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
	if len(lines) == 0 || limit <= 0 {
		return nil
	}
	wanted := make(map[int]string, len(lines))
	maxLine := 0
	for _, n := range lines {
		if n >= 1 {
			wanted[n] = ""
			if n > maxLine {
				maxLine = n
			}
		}
	}
	if maxLine == 0 {
		return nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 32*1024)
	for lineNo := 1; lineNo <= maxLine; lineNo++ {
		text, err := r.ReadString('\n')
		if _, need := wanted[lineNo]; need && (err == nil || len(text) > 0) {
			wanted[lineNo] = strings.TrimSpace(text)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
	}
	out := make([]string, 0, limit)
	for _, n := range lines {
		s := wanted[n]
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
	m := mux.ProbeForInventory(a.mux, cfg)
	var sessions []session.Session
	var remote []session.Session
	var remoteState map[string]state.Runtime
	var preInv *mux.Inventory
	var preInvErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		sessions = session.Index(cfg)
	})
	if inspector, ok := m.(mux.Inspector); ok && m.Active() {
		wg.Go(func() {
			inv, err := inspector.Inventory()
			preInv, preInvErr = &inv, err
		})
	}
	if federated {
		wg.Go(func() {
			remote, remoteState = federatedHostsWithFilter(hostreg.Merge(cfg.Hosts), retention.All)
		})
	}
	wg.Wait()
	if len(remote) > 0 {
		sessions = append(sessions, remote...)
	}
	local := finder.HostUpdate{Config: cfg, Sessions: sessions, RemoteState: remoteState}
	local.DiscoverLocal(m, preInv, preInvErr, false)
	sessions = retention.FilterSessions(local.Sessions, arch)
	if group != "" {
		sessions = filterGroup(sessions, group)
	}
	return finder.View{Config: composeCols(cfg, len(remoteState) > 0), Sessions: sessions,
		Inventory: local.Inventory, InventoryErr: local.InventoryErr, Meta: local.Meta, OMPViews: local.OMPViews}
}

func listReport(v finder.View) wire.Report {
	host, _ := os.Hostname()
	rep := wire.Report{
		SchemaVersion: wire.SchemaVersion, NodeID: axdir.LoadOrCreateNodeID(v.Config.NodeID), Hostname: host, GeneratedAt: time.Now(),
		Sessions: make([]wire.Session, len(v.Sessions)), Capability: capabilityReport(v.Config),
	}
	var nativeByLoc map[string][]string
	for i, s := range v.Sessions {
		key := session.Key(s)
		m := v.Meta[key]
		s.Last = view.LastEvent(s, m)
		rep.Sessions[i] = toWire(s, m.Runtime)
		rep.Sessions[i].ID = key
		native := v.OMPViews[key].NativeID
		if (s.LivePane != "" || native != "") && s.Host == "" && v.Inventory != nil {
			rep.Sessions[i].ViewPaneID = native
			p := v.Inventory.LiveSessions[cmp.Or(native, key)]
			if native == "" && s.Harness == "omp" && mux.VerifiedOMP(p, p.SessionID) {
				rep.Sessions[i].ID = p.SessionID
			}
			// Ephemeral pane handles aren't stored in Location history.
			if p.Location.IsTarget() {
				if nativeByLoc == nil {
					nativeByLoc = make(map[string][]string)
				}
				key := p.Location.Key()
				nativeByLoc[key] = append(nativeByLoc[key], rep.Sessions[i].ID)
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
	return wire.Session{Details: s.Details, Runtime: r, Format: s.Format, Lifecycle: state.Lifecycle(r), Ephemeral: state.Ephemeral(s.Parent), IdleSince: s.Last, LastOpened: s.LastOpened}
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
	sessions    []session.Session
	rt          map[string]state.Runtime
	locations   []finder.RemoteLocation
	state       string
	refreshing  bool
	failCount   int
	nextRefresh time.Time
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
	defer f.mu.Unlock()
	// A slow reply from the previous endpoint must not populate the new one.
	if r.source.Name != "" && !slices.Contains(f.hosts, r.source) {
		return
	}
	if r.state == view.HostOnline {
		r.failCount = 0
	} else {
		r.failCount = f.got[name].failCount + 1
	}
	r.nextRefresh = time.Now().Add(remoteBackoff(r.failCount))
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
		r.source = h
		f.got[h.Name] = r
		wg.Go(func() {
			var r hostResult
			if fetch != nil {
				ss, rt, st := fetch(h)
				r = hostResult{sessions: ss, rt: rt, state: st}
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

var (
	peerNodeIDMu  sync.RWMutex
	peerNodeIDMap = map[string]string{}
)

func recordPeerNodeID(host, nodeID string) {
	peerNodeIDMu.Lock()
	if nodeID == "" {
		delete(peerNodeIDMap, host)
	} else {
		peerNodeIDMap[host] = nodeID
	}
	peerNodeIDMu.Unlock()
}

func peerNodeID(host string) string {
	peerNodeIDMu.RLock()
	id := peerNodeIDMap[host]
	peerNodeIDMu.RUnlock()
	return id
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
	seenNodeIDs := map[string]string{}
	for _, h := range f.hosts {
		r := f.got[h.Name]
		if r.state != view.HostOnline {
			continue
		}
		if nid := peerNodeID(h.Name); nid != "" && nid != localNodeID {
			if _, exists := seenNodeIDs[nid]; !exists {
				seenNodeIDs[nid] = h.Name
			}
		}
	}
	for _, h := range f.hosts {
		r := f.got[h.Name]
		nid := peerNodeID(h.Name)
		if nid != "" {
			if nid == localNodeID {
				continue
			}
			if prev, dup := seenNodeIDs[nid]; dup && prev != h.Name {
				continue
			}
			if _, exists := seenNodeIDs[nid]; !exists {
				seenNodeIDs[nid] = h.Name
			}
		}
		hosts = append(hosts, view.HostStatus{Name: h.Name, State: cmp.Or(r.state, view.HostPending), Sessions: len(r.sessions)})
		if r.state == view.HostOnline {
			sessions = append(sessions, r.sessions...)
			locations = append(locations, r.locations...)
			maps.Copy(rt, r.rt)
		}
	}
	return sessions, rt, hosts, locations
}

func (a App) fedSnapshot(fed *federation) finder.HostUpdate {
	ncfg, err := config.Load()
	if err != nil {
		return finder.HostUpdate{Err: err}
	}
	ncfg.Hosts = hostreg.Merge(ncfg.Hosts)
	if fed != nil {
		fed.updateHosts(ncfg.Hosts)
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

func fetchHost(h config.Host) ([]session.Session, map[string]state.Runtime, string) {
	r := fetchHostResult(h)
	return r.sessions, r.rt, r.state
}

func fetchHostResult(h config.Host) hostResult {
	rep, status, _ := fetchReport(h, "list", "--json", "--all")
	if status != view.HostOnline {
		recordPeerNodeID(h.Name, "")
		return hostResult{state: status}
	}
	if rep.SchemaVersion < wire.MinSchemaVersion || rep.SchemaVersion > wire.SchemaVersion {
		recordPeerNodeID(h.Name, "")
		return hostResult{state: view.HostStale}
	}
	recordPeerNodeID(h.Name, strings.TrimSpace(rep.NodeID))
	sessions := make([]session.Session, 0, len(rep.Sessions))
	rt := make(map[string]state.Runtime, len(rep.Sessions))
	for _, ws := range rep.Sessions {
		if ws.ID == "" || strings.Contains(ws.ID, "/") {
			continue
		}
		s := fromWire(ws, h.Name)
		sessions = append(sessions, s)
		rt[session.Key(s)] = ws.Runtime
	}
	return hostResult{
		sessions:  sessions,
		rt:        rt,
		locations: remoteLocationsFromWire(h.Name, rep.Locations),
		state:     view.HostOnline,
	}
}

func remoteLocationsFromWire(host string, locs []wire.Location) []finder.RemoteLocation {
	if len(locs) == 0 {
		return nil
	}
	out := make([]finder.RemoteLocation, 0, len(locs))
	for _, wl := range locs {
		if wl.SessionID == "" && wl.Session == "" {
			continue
		}
		ml := mux.Location{
			Instance:  host + "::" + cmp.Or(wl.Instance, "mux"),
			SessionID: cmp.Or(wl.SessionID, wl.Session),
			Session:   wl.Session,
			WindowID:  wl.WindowID,
			Window:    wl.Window,
		}
		var agents []string
		for _, id := range wl.Agents {
			if id == "" || strings.Contains(id, "/") {
				continue
			}
			agents = append(agents, host+"/"+id)
		}
		out = append(out, finder.RemoteLocation{
			LocationRecord: mux.LocationRecord{
				Location: ml,
				Agents:   agents,
				Latest:   slices.Clone(agents),
				Dirs:     slices.Clone(wl.Dirs),
			},
			Host:      host,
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
