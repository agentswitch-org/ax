package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/follow"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/metrics"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func exitf(code int, format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	exitFn(code)
}

func exitOnError(err error, code int, prefix string) {
	if err != nil {
		fmt.Fprintln(os.Stderr, prefix, err)
		os.Exit(code)
	}
}

func tagValueFlag(arg string) bool {
	return slices.Contains([]string{"--name", "--run", "--group", "--add-label", "--rm-label", "--task", "--outcome"}, arg)
}

func tagRoute(args []string) (host string, rest []string) {
	host, rest, _, _ = routeHostErr(args, tagValueFlag, false)
	return host, rest
}

func (a App) Tag(args []string) {
	host, rest, _, err := routeHostErr(args, tagValueFlag, false)
	exitOnError(err, 2, "ax tag:")
	if host != "" {
		a.remoteVerb("tag", host, rest, false)
		return
	}
	id := ""
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		id, rest = rest[0], rest[1:]
	} else {
		id = os.Getenv("AX_SESSION_ID")
	}
	if id == "" {
		exitf(2, "ax: tag needs a session id (pass one, or run inside a session)")
		return
	}
	id = resolveID(id)
	var name, group *string
	var add, rm []string
	pos, err := parseFlags(rest, map[string]any{"--name": &name, "--run": &group, "--group": &group, "--add-label": &add, "--rm-label": &rm}, true)
	exitOnError(err, 2, "ax tag:")
	if len(pos) != 0 {
		exitOnError(fmt.Errorf("unexpected argument %q", pos[0]), 2, "ax tag:")
	}

	exitOnError(meta.Update(id, func(m *meta.Meta) {
		if name != nil {
			m.Name = *name
		}
		if group != nil {
			m.Group = *group
		}

		for _, l := range add {
			m.Labels = session.EditLabels(m.Labels, l)
		}
		for _, l := range rm {
			m.Labels = session.EditLabels(m.Labels, "-"+l)
		}
	}), 1, "ax:")
}

func parseSendArgs(args []string) (id, text string, stdin, noEnter, interrupt, hasText bool, err error) {
	var pos []string
	afterDashDash := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		// Once <id> and at least one message token have been seen, treat all
		// remaining arguments as literal message text so flags inside a prompt
		// (like "--interrupt" or "--stdin") are never interpreted.
		if !afterDashDash && len(pos) <= 1 {
			switch arg {
			case "--":
				afterDashDash = true
				continue
			case "--stdin":
				stdin = true
				continue
			case "--no-enter":
				noEnter = true
				continue
			case "--interrupt":
				interrupt = true
				continue
			}
			if strings.HasPrefix(arg, "-") {
				if len(pos) == 0 {
					return "", "", false, false, false, false, fmt.Errorf("unknown flag %q", arg)
				}
				// After <id>, an unrecognized leading "-" token begins message text.
			}
		}
		pos = append(pos, arg)
	}
	if len(pos) == 0 {
		return "", "", false, false, false, false, fmt.Errorf("needs a session id")
	}
	id = pos[0]
	if len(pos) > 1 {
		if stdin {
			return "", "", false, false, false, false, fmt.Errorf("cannot combine positional text with --stdin")
		}
		text = strings.Join(pos[1:], " ")
		hasText = true
	}
	return id, text, stdin, noEnter, interrupt, hasText, nil
}

func (a App) Send(args []string) {
	host, rest, err := dehostErr(args, false)
	exitOnError(err, 2, "ax send:")
	if host != "" {
		a.remoteVerb("send", host, rest, false)
		return
	}
	id, text, stdin, noEnter, interrupt, hasText, err := parseSendArgs(rest)
	exitOnError(err, 2, "ax send:")
	if adopt.IsNativeID(id) {
		exitf(1, "ax send: use `ax preview %s` to check the linked Session, then send to its Session ID", id)
		return
	}
	if stdin {
		b, err := io.ReadAll(os.Stdin)
		exitOnError(err, 1, "ax send:")
		text = strings.TrimRight(string(b), "\n")
		hasText = true
	}
	cfg := loadConfig()
	sessions := session.Index(cfg)
	id = resolveIDFromSessions(id, sessions)

	if e, ok := live.Snapshot()[id]; ok && !live.Running(e) {
		exitf(1, "ax: %s", notRunningHint(id))
		return
	}
	m := mux.ProbeForInventory(a.mux, cfg)
	names := cfg.HarnessNames()
	target := id
	expectedID := ""
	if _, inspectable := m.(mux.Inspector); inspectable {
		if strings.HasPrefix(id, "%") {
			exitf(1, "ax send: refusing raw pane target %q; pass a verified Session ID", id)
			return
		}
		_, _, dInv, dErr := adopt.Discover(m, sessions, names)
		if dErr != nil || dInv == nil {
			exitOnError(dErr, 1, "ax send:")
			exitf(1, "ax send: session %q is not running in a verified agent pane", id)
			return
		}
		var matched mux.Pane
		if p, ok := dInv.LiveSessions[id]; ok && p.ID != "" && !p.Shell() {
			matched = p
		} else {
			for _, p := range dInv.Panes {
				if p.Tag == id && p.SessionID != id {
					exitf(1, "ax send: pane no longer belongs to Session %q", id)
					return
				}
			}
			for _, p := range dInv.Panes {
				if p.SessionID == id && p.ID != "" && !p.Shell() {
					matched = p
					break
				}
			}
		}
		if matched.ID == "" {
			if state.Terminal(id) {
				exitf(1, "ax: session %q is not running in a verified agent pane (%s)", id, notRunningHint(id))
			} else {
				exitf(1, "ax send: session %q is not running in a verified agent pane", id)
			}
			return
		}
		target = matched.ID
		if !adopt.IsNativeID(id) {
			expectedID = id
		}
	} else if strings.HasPrefix(id, "%") {
		exitf(1, "ax send: refusing raw pane target %q; pass a verified Session ID", id)
		return
	}
	var verify mux.PaneVerifier
	if expectedID != "" {
		verify = func(p mux.Pane) error {
			return adopt.VerifyPaneSession(m, p, expectedID, names)
		}
	}
	if interrupt {
		exitOnError(mux.InterruptCheckedOrVerified(m, target, expectedID, verify), 1, "ax send:")
		if !hasText {
			return
		}
	}
	sendErr := mux.SendCheckedOrVerified(m, target, expectedID, text, !noEnter, verify)
	if sendErr != nil {
		if state.Terminal(id) {
			fmt.Fprintf(os.Stderr, "ax: %v (%s)\n", sendErr, notRunningHint(id))
		} else {
			fmt.Fprintln(os.Stderr, "ax:", sendErr)
		}
		exitFn(1)
	}
}

func (a App) Host(args []string) {
	if len(args) == 0 {
		exitf(2, "usage: ax host register --name N --transport T [--ax PATH] [--shell posix|pwsh] | ax host deregister --name N")
		return
	}
	sub, args := args[0], args[1:]
	var r hosts.Record
	pos, err := parseFlags(args, map[string]any{"--name": &r.Name, "--transport": &r.Transport, "--ax": &r.Ax, "--shell": &r.Shell}, true)
	exitOnError(err, 2, "ax host:")
	if len(pos) > 0 {
		exitf(2, "ax host: unexpected argument %q", pos[0])
		return
	}
	switch sub {
	case "register":
		if r.Name == "" || r.Transport == "" {
			exitf(2, "ax: host register needs --name and --transport")
			return
		}
		exitOnError(hosts.Register(r), 1, "ax:")
	case "deregister":
		if r.Name == "" {
			exitf(2, "ax: host deregister needs --name")
			return
		}
		if err := hosts.ValidateName(r.Name); err != nil {
			exitf(2, "ax: %v", err)
			return
		}
		hosts.Deregister(r.Name)
	default:
		exitf(2, "ax: unknown host subcommand %q", sub)
	}
}

func (a App) Metrics(args []string) {
	jsonOut, promOut := false, false
	_, err := parseFlags(args, map[string]any{"--json": &jsonOut, "--prom": &promOut}, true)
	exitOnError(err, 2, "ax metrics:")
	cfg := loadConfig()
	snap := metrics.Build(cfg, models.Load())
	switch {
	case jsonOut:
		exitOnError(json.NewEncoder(os.Stdout).Encode(snap), 1, "ax metrics:")
	case promOut:
		fmt.Print(metrics.RenderProm(snap))
	default:
		fmt.Print(metrics.RenderTable(snap))
	}
}

func (a App) Move(args []string) {
	var tag, group, to string
	ids, err := parseFlags(args, map[string]any{"--tag": &tag, "--run": &group, "--group": &group, "--to": &to}, true)
	exitOnError(err, 2, "ax move:")
	if tag == "" && group == "" && len(ids) == 0 {
		exitf(2, "ax move: need --tag k=v, --run R, or session ids")
		return
	}
	if to == "" {
		switch {
		case tag != "":
			if _, v, ok := strings.Cut(tag, "="); ok && v != "" {
				to = v
			} else {
				to = tag
			}
		case group != "":
			to = group
		default:
			exitf(2, "ax move: --to NAME required with explicit ids")
			return
		}
	}
	cfg := loadConfig()
	sessions := session.Index(cfg)
	var picked []session.Session
	switch {
	case len(ids) > 0:
		for _, id := range ids {
			resolved := resolveIDFromSessions(id, sessions)
			picked = append(picked, session.Session{Details: session.Details{ID: resolved}})
		}
	default:
		for _, s := range sessions {
			if group != "" && s.Group != group {
				continue
			}
			if tag != "" && !session.HasLabel(s.Labels, tag) {
				continue
			}
			picked = append(picked, s)
		}
	}
	moved, failed := 0, 0
	for _, s := range picked {
		if err := a.mux.MoveWindow(s.ID, to); err != nil {
			fmt.Fprintf(os.Stderr, "skip %s: %v\n", short(s), err)
			failed++
			continue
		}
		fmt.Printf("moved %s -> %s\n", short(s), to)
		moved++
	}
	if moved == 0 {
		exitf(1, "ax move: nothing moved (no live Sessions matched)")
		return
	}
	if failed > 0 {
		exitFn(1)
	}
}

func short(s session.Session) string {
	return cmp.Or(s.Name, s.ID[:min(8, len(s.ID))])
}

type readOpts struct {
	since       int
	limit       int
	follow      bool
	withContent bool
	active      bool
	fromNow     bool
	trace       bool
	format      string
	events      map[string]bool
	timeout     time.Duration
}

func (o readOpts) context() (context.Context, context.CancelFunc) {
	if o.timeout > 0 {
		return context.WithTimeout(context.Background(), o.timeout)
	}
	return context.WithCancel(context.Background())
}

func readValueFlag(arg string) bool {
	return slices.Contains([]string{"--since", "--limit", "--format", "--timeout", "--events"}, arg)
}

type readRow struct {
	ID         string              `json:"id"`
	ResolvedID string              `json:"resolved_id,omitempty"`
	Turns      []session.NormTurn  `json:"turns"`
	Cursor     int                 `json:"cursor"`
	LiveStatus *session.LiveStatus `json:"live_status,omitempty"`
}

var errReadNoMatch = errors.New("no matching session")

type errReadAmbiguous struct {
	id string
	n  int
}

func (e errReadAmbiguous) Error() string {
	return fmt.Sprintf("session id %q is ambiguous (%d sessions match); use more characters", e.id, e.n)
}

func readRoute(args []string) (host string, rest []string, streaming bool) {
	return routeHost(args, readValueFlag)
}

func (a App) Read(args []string) {
	for _, arg := range args {
		switch arg {
		case "--run", "--group", "--hosts", "--federated", "--exclude", "--exclude-self", "--identity":
			exitf(2, "ax: run/group reading is retired; use ax read [--host HOST] SESSION [--follow]")
			return
		}
	}

	host, rest, streaming, err := routeHostErr(args, readValueFlag, false)
	exitOnError(err, 2, "ax read:")
	if host != "" {
		a.remoteVerb("read", host, rest, streaming)
		return
	}
	o, id := parseReadArgs(rest)
	if id == "" {
		exitf(2, "usage: ax read [--host HOST] <id> [--since N] [--limit N] [--format json|text] [--follow]")
		return
	}
	cfg := loadConfig()
	sessions := session.Index(cfg)
	target, err := readTarget(cfg, sessions, id, o)
	if o.follow {
		if !errors.Is(err, errReadNoMatch) {
			exitOnError(err, 1, "ax:")
		}
		a.readFollow(cfg, id, target, o)
		return
	}
	if errors.Is(err, errReadNoMatch) && o.format == "json" {
		if !adopt.IsNativeID(id) {
			if adoptedID := a.resolveAdoptedPaneSession(cfg, sessions, id); adoptedID != "" {
				if realTarget, rErr := readTarget(cfg, sessions, adoptedID, o); rErr == nil {
					ls := a.computeReadLiveStatus(cfg, sessions, realTarget)
					readOnceWithID(id, realTarget.ID, realTarget, o, ls)
					return
				}
			}
		}
		if row, ok := a.readLivePaneFallback(cfg, id); ok {
			enc := json.NewEncoder(os.Stdout)
			enc.SetEscapeHTML(false)
			exitOnError(enc.Encode(row), 1, "ax:")
			return
		}
	}
	exitOnError(err, 1, "ax:")
	var ls *session.LiveStatus
	if o.format == "json" {
		ls = a.computeReadLiveStatus(cfg, sessions, target)
	}
	readOnce(target, o, ls)
}

func (a App) computeReadLiveStatus(cfg config.Config, sessions []session.Session, target follow.Target) *session.LiveStatus {
	var sess session.Session
	found := false
	for _, s := range sessions {
		if s.Host == "" && s.ID == target.ID {
			sess = s
			found = true
			break
		}
	}
	if !found {
		sess = session.Session{
			Details: session.Details{
				ID:      target.ID,
				Harness: target.Format,
			},
			Format:   target.Format,
			File:     target.File,
			Database: target.Database,
			Isolated: target.Isolated,
		}
	}
	tr := session.ReadLiveStatus(cmp.Or(target.Format, sess.Format, sess.Harness), target.ID, target.File, target.Database)
	m := mux.ProbeForInventory(a.mux, cfg)
	var locators map[string]string
	panePIDs := map[string]int{}
	var livePane mux.Pane
	if m != nil && m.Active() {
		_, locs, inv, _ := adopt.Discover(m, sessions, cfg.HarnessNames())
		locators = locs
		if inv != nil {
			if p, ok := inv.LiveSessions[sess.ID]; ok {
				livePane = p
			} else {
				for _, p := range inv.Panes {
					if p.SessionID == sess.ID && !p.Shell() {
						livePane = p
						break
					}
				}
			}
		}
		if livePane.PID > 0 {
			panePIDs[sess.ID] = livePane.PID
		}
	}
	rt := state.ComputeWithOwners([]session.Session{sess}, locators, panePIDs)[sess.ID]
	if livePane.ID != "" || sess.LivePane != "" {
		rt.State = state.Live
	}
	var sc session.LiveStatus
	if livePane.ID != "" && m != nil {
		if reader, ok := m.(mux.ScreenReader); ok {
			if screen, rErr := reader.ReadScreen(livePane.Target()); rErr == nil {
				sc = harness.ParseLiveScreenStatus(cmp.Or(sess.Harness, target.Format), screen)
			}
		}
	}
	ls := harness.MergeLiveStatus(tr, sc, rt.State, rt.Activity, rt.Waiting)
	if ls.Empty() {
		return nil
	}
	return &ls
}

func (a App) resolveAdoptedPaneSession(cfg config.Config, sessions []session.Session, id string) string {
	m := mux.ProbeForInventory(a.mux, cfg)
	if m == nil || !m.Active() {
		return ""
	}
	_, _, inv, err := adopt.Discover(m, sessions, cfg.HarnessNames())
	if err != nil || inv == nil {
		return ""
	}
	var paneID, paneLoc string
	for _, p := range inv.Panes {
		if p.Tag == id || p.SessionID == id {
			paneID, paneLoc = p.ID, p.Locator
			break
		}
	}
	if paneID == "" && paneLoc == "" {
		return ""
	}
	indexed := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		if s.Host == "" && s.LivePane == "" {
			indexed[s.ID] = true
		}
	}
	for sid, p := range inv.LiveSessions {
		if !indexed[sid] || sid == id {
			continue
		}
		if (paneID != "" && p.ID == paneID) || (paneLoc != "" && p.Locator == paneLoc) {
			return sid
		}
	}
	return ""
}

func (a App) readLivePaneFallback(cfg config.Config, id string) (readRow, bool) {
	m := mux.ProbeForInventory(a.mux, cfg)
	if m == nil || !m.Active() {
		return readRow{}, false
	}
	if adopt.IsNativeID(id) {
		p, screen, err := adopt.ReadNativeScreen(m, nil, id, cfg.HarnessNames())
		if err != nil {
			return readRow{}, false
		}
		turns := []session.NormTurn{}
		if text := strings.TrimSpace(view.ScreenText(screen)); text != "" {
			turns = append(turns, session.NormTurn{Role: "screen", Text: text})
		}
		var ls *session.LiveStatus
		if parsed := harness.MergeLiveStatus(session.LiveStatus{}, harness.ParseLiveScreenStatus(cmp.Or(p.Agent, p.Cmd), screen), state.Live, "", ""); !parsed.Empty() {
			ls = &parsed
		}
		return readRow{ID: id, Turns: turns, LiveStatus: ls}, true
	}
	var panes []mux.Pane
	if inspector, ok := m.(mux.Inspector); ok {
		if inv, err := inspector.Inventory(); err == nil {
			panes = inv.Panes
		}
	} else {
		panes = m.Panes()
	}
	for _, p := range panes {
		if p.SessionID != id && p.Tag != id {
			continue
		}
		turns := []session.NormTurn{}
		var ls *session.LiveStatus
		if reader, ok := m.(mux.ScreenReader); ok {
			if screen, rErr := reader.ReadScreen(p.Target()); rErr == nil {
				if text := strings.TrimSpace(view.ScreenText(screen)); text != "" {
					turns = append(turns, session.NormTurn{Role: "screen", Text: text})
				}
				if parsed := harness.MergeLiveStatus(session.LiveStatus{}, harness.ParseLiveScreenStatus(cmp.Or(p.Agent, p.Cmd), screen), state.Live, "", ""); !parsed.Empty() {
					ls = &parsed
				}
			}
		}
		return readRow{ID: id, Turns: turns, LiveStatus: ls}, true
	}
	return readRow{}, false
}

func parseReadArgs(args []string) (readOpts, string) {
	o := readOpts{format: "json"}
	var events, id string
	pos, err := parseFlags(args, map[string]any{
		"--since": &o.since, "--limit": &o.limit, "--follow": &o.follow, "--active": &o.active,
		"--from-now": &o.fromNow, "--with-content": &o.withContent, "--trace": &o.trace,
		"--format": &o.format, "--timeout": &o.timeout, "--events": &events,
	}, true)
	exitOnError(err, 2, "ax read:")
	if o.format != "json" && o.format != "text" {
		exitf(2, "ax read: --format must be json or text, got %q", o.format)
		return o, ""
	}
	if o.trace && (o.since > 0 || o.fromNow || o.follow) {
		exitf(2, "ax read: --trace cannot be combined with --since, --from-now, or --follow")
		return o, ""
	}
	if len(pos) > 1 {
		exitf(2, "ax read: unexpected argument %q", pos[1])
		return o, ""
	}
	if len(pos) > 0 {
		id = pos[0]
	}
	if events != "" {
		o.events = map[string]bool{}
		for _, event := range strings.Split(events, ",") {
			if event = strings.TrimSpace(event); event != "" {
				o.events[event] = true
			}
		}
	}
	return o, id
}

func readOnce(target follow.Target, o readOpts, ls *session.LiveStatus) {
	readOnceWithID(target.ID, "", target, o, ls)
}

func readOnceWithID(rowID, resolvedID string, target follow.Target, o readOpts, ls *session.LiveStatus) {
	if o.trace && o.format == "json" {
		limit := o.limit
		if limit <= 0 {
			limit = 200
		}
		cursor := target.Cursor()
		rawTurns := session.RecentTurnsWithTrace(target.Format, target.ID, target.File, target.Database, target.Isolated, limit)
		turns := make([]session.NormTurn, 0, len(rawTurns))
		for i, t := range rawTurns {
			nt := session.NormTurn{
				Seq:   i + 1,
				Role:  t.Role,
				Model: t.Model,
				Text:  t.Text,
				Trace: t.Trace,
			}
			if !t.Time.IsZero() {
				nt.Ts = t.Time.UTC().Format(time.RFC3339Nano)
			}
			if t.Tokens != nil {
				nt.Tokens = *t.Tokens
			}
			turns = append(turns, nt)
		}
		exitOnError(json.NewEncoder(os.Stdout).Encode(readRow{ID: rowID, ResolvedID: resolvedID, Turns: turns, Cursor: cursor, LiveStatus: ls}), 1, "ax:")
		return
	}
	since := o.since
	if o.fromNow {
		since = target.Cursor()
	}
	turns, cursor := target.Turns(since)
	if o.limit > 0 && len(turns) > o.limit {
		turns = turns[len(turns)-o.limit:]
	}
	if o.format == "text" {
		for _, turn := range turns {
			ts, _ := time.Parse(time.RFC3339, turn.Ts)
			fmt.Printf("[%s %s] %s\n", turn.Role, view.TurnTime(ts), strings.TrimSpace(turn.Text))
		}
		return
	}
	exitOnError(json.NewEncoder(os.Stdout).Encode(readRow{ID: rowID, ResolvedID: resolvedID, Turns: turns, Cursor: cursor, LiveStatus: ls}), 1, "ax:")
}

func readTarget(cfg config.Config, sessions []session.Session, id string, o readOpts) (follow.Target, error) {
	id = resolveIDFromSessions(id, sessions)
	targets := prefixMatches(sessions, id)
	if o.active {
		targets = filterActive(targets, live.Snapshot())
	}
	for _, s := range targets {
		if s.ID == id || len(targets) == 1 {
			h := harnessByName(cfg.Harnesses)[s.Harness]
			return follow.Target{ID: s.ID, Name: cmp.Or(s.Name, s.Title), Group: s.Group, Format: h.Format, File: s.File, WaitingRe: h.WaitingRe, Database: s.Database, Isolated: s.Isolated}, nil
		}
	}
	if len(targets) > 1 {
		return follow.Target{}, errReadAmbiguous{id: id, n: len(targets)}
	}
	return follow.Target{}, errReadNoMatch
}

func (a App) readFollow(cfg config.Config, id string, target follow.Target, o readOpts) {
	ctx, cancel := o.context()
	defer cancel()
	started := time.Now()
	fo := follow.Options{Since: o.since, WithContent: o.withContent, Events: o.events,
		PaneTail: func(sid string) string { return a.mux.PaneTail(sid, 40) }}
	if o.fromNow {
		fo.Since = target.Cursor()
	}
	for target.File == "" && !(target.Format == "opencode" && target.Database != "") {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
		sessions := session.Index(cfg)
		fresh, err := readTarget(cfg, sessions, id, o)
		if errors.Is(err, errReadNoMatch) {
			continue
		}
		exitOnError(err, 1, "ax:")
		if o.fromNow && target.ID != fresh.ID {
			fo.Since = 0
			for _, s := range sessions {
				if s.ID == fresh.ID && !sessionKnownAfter(s, started) {
					fo.Since = fresh.Cursor()
				}
			}
		}
		target = fresh
	}
	exitOnError(writeFollowEvents(os.Stdout, follow.Stream(ctx, target, fo), o.limit, o.format), 1, "ax read:")
}

func encodeFollowEvents(w io.Writer, events iter.Seq[follow.Event], limit int) error {
	return writeFollowEvents(w, events, limit, "json")
}

func writeFollowEvents(w io.Writer, events iter.Seq[follow.Event], limit int, format string) error {
	enc := json.NewEncoder(w)
	n := 0
	for ev := range events {
		var err error
		if format == "text" {
			ts, _ := time.Parse(time.RFC3339, ev.Ts)
			detail := cmp.Or(ev.Preview, ev.Hint, ev.Reason)
			if ev.Role != "" {
				_, err = fmt.Fprintf(w, "[%s %s %s] %s\n", ev.Event, ev.Role, view.TurnTime(ts), strings.TrimSpace(detail))
			} else if detail != "" {
				_, err = fmt.Fprintf(w, "[%s] %s\n", ev.Event, strings.TrimSpace(detail))
			} else {
				_, err = fmt.Fprintf(w, "[%s]\n", ev.Event)
			}
		} else {
			err = enc.Encode(ev)
		}
		if err != nil {
			return err
		}
		if n++; limit > 0 && n >= limit {
			break
		}
	}
	return nil
}

func prefixMatches(sessions []session.Session, id string) []session.Session {
	if id == "" {
		return nil
	}
	var m []session.Session
	for _, s := range sessions {
		if s.Host == "" && strings.HasPrefix(s.ID, id) {
			m = append(m, s)
		}
	}
	return m
}

func sessionKnownAfter(s session.Session, started time.Time) bool {
	if started.IsZero() {
		return false
	}
	if !s.Created.IsZero() {
		return s.Created.After(started)
	}
	if !s.Last.IsZero() {
		return s.Last.After(started)
	}
	return false
}

func filterActive(sessions []session.Session, snap map[string]live.Entry) []session.Session {
	var openCode map[string]bool
	return slices.DeleteFunc(sessions, func(s session.Session) bool {
		if s.Isolated {
			if openCode == nil {
				openCode = live.OpenCodeSessions()
			}
			if openCode[s.ID] {
				return false
			}
		}
		// New agy conversations get their ID after launch, so there may
		// be no AX process record even when the conversation is open.
		if cmp.Or(s.Format, s.Harness) == "antigravity" && live.AntigravityOpen(s.Database, s.ID) {
			return false
		}
		e, ok := snap[s.ID]
		return !ok || !live.Running(e)
	})
}

func filterGroup(sessions []session.Session, group string) []session.Session {
	return slices.DeleteFunc(sessions, func(s session.Session) bool { return s.Group != group })
}

func notRunningHint(id string) string {
	return fmt.Sprintf("session %s is not running; resume it with `ax attach %s` before sending input", id, id)
}
