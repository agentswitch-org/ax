package mux

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

// A Tern window has its own session namespace. The empty window key is a
// real key. Never let a command fall back to the first or focused window.
type ternMux struct {
	socket, window string
	exe            string // set only for daemon windows resolved by probedTern
}

func currentTern() ternMux {
	return ternMux{socket: os.Getenv("TERN_PANE_SOCKET"), window: os.Getenv("TERN_WINDOW_KEY")}
}

func ternCaller() bool {
	id, err := strconv.ParseUint(os.Getenv("TERN_PANE"), 10, 64)
	return err == nil && id != 0 && os.Getenv("TERM_PROGRAM") == "tern" && filepath.IsAbs(os.Getenv("TERN_PANE_SOCKET"))
}

func (t ternMux) Active() bool { return t.exe != "" || (ternCaller() && t == currentTern()) }

func (ternMux) HasWindows() bool { return true }

func (t ternMux) scope() string {
	return fmt.Sprintf("tern:%x", sha256.Sum256([]byte(t.socket+"\x00"+t.window)))
}

func (t ternMux) instance() (string, error) {
	info, err := os.Stat(t.socket)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSocket == 0 || !ownedByCurrentUser(info) {
		return "", errors.New("not a Tern daemon socket")
	}
	// A restarted daemon can reuse both its path and its numeric block IDs.
	return fmt.Sprintf("%s-%x", t.scope()[:21], info.ModTime().UnixNano()), nil
}

func (t ternMux) command(ctx context.Context, verb string, args ...string) (*exec.Cmd, error) {
	if !t.Active() {
		return nil, errors.New("open AgentSwitch inside a local Tern window")
	}
	argv := []string{verb}
	if verb != "inspect" {
		argv = append(argv, "--window", t.window)
	}
	if verb != "capture" {
		argv = append(argv, "--json")
	}
	exe := t.exe
	if exe == "" {
		exe = ternExecutable()
		if exe == "" {
			return nil, errors.New("cannot find the Tern executable")
		}
	}
	cmd := exec.CommandContext(ctx, exe, append(argv, args...)...)
	cmd.Env = append(os.Environ(), "TERN_DAEMON_SOCKET="+t.socket, "TERN_PANE_SOCKET="+t.socket)
	return cmd, nil
}

func (t ternMux) output(ctx context.Context, verb string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, muxCmdTimeout)
	defer cancel()
	cmd, err := t.command(ctx, verb, args...)
	if err != nil {
		return nil, err
	}
	data, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("tern %s: %w", verb, ctx.Err())
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return nil, errors.New(strings.TrimSpace(string(exit.Stderr)))
		}
	}
	return data, err
}

type ternBlock struct {
	ID                        uint64
	Title, Cwd, Command       string
	Focused, Live, Hibernated bool
	Exited                    *int
	PIP                       *ternPIP
}
type ternPIP struct {
	Owner   uint64
	Stashed *json.RawMessage
}
type ternTab struct {
	ID     uint64
	Name   string
	Number int
	Shown  bool
	Blocks []ternBlock
	origin string
}
type ternSession struct {
	ID    uint64
	Name  string
	Shown bool
	Tabs  []ternTab
}
type ternSnapshot struct {
	Sessions []ternSession
	Detached []json.RawMessage
	instance string
	ids      map[uint64]bool
	origin   string
}

func ternID(id uint64) string { return strconv.FormatUint(id, 10) }

func (s *ternSnapshot) location(parent ternSession, tab ternTab) Location {
	l := Location{Instance: s.instance, SessionID: ternID(parent.ID), Session: parent.Name}
	if tab.ID != 0 {
		l.WindowID = ternID(tab.ID)
		l.Window = tab.Name
		if l.Window == "" && tab.Number > 0 {
			l.Window = "Tab " + strconv.Itoa(tab.Number)
		}
	}
	return l
}

func (s *ternSnapshot) paneID(id uint64) string { return s.instance + "-" + ternID(id) }

func (b ternBlock) running() bool { return b.Live && b.Exited == nil && !b.Hibernated }

func (t ternMux) snapshot() (*ternSnapshot, error) {
	return t.snapshotContext(context.Background())
}

func (t ternMux) snapshotContext(ctx context.Context) (*ternSnapshot, error) {
	inst, err := t.instance()
	if err != nil {
		return nil, err
	}
	raw, err := t.output(ctx, "ls")
	if err != nil {
		return nil, err
	}
	s := &ternSnapshot{instance: inst}
	if err = json.Unmarshal(raw, s); err != nil || s.Sessions == nil {
		return nil, errors.New("invalid Tern session inventory")
	}
	ids := map[uint64]bool{0: true}
	s.ids = ids
	for _, p := range s.Sessions {
		if ids[p.ID] || p.Tabs == nil {
			return nil, errors.New("invalid Tern session ID or missing tabs")
		}
		ids[p.ID] = true
		for _, tab := range p.Tabs {
			if ids[tab.ID] || tab.Blocks == nil {
				return nil, errors.New("invalid Tern tab ID or missing blocks")
			}
			ids[tab.ID] = true
			for _, b := range tab.Blocks {
				if ids[b.ID] {
					return nil, errors.New("invalid Tern block ID")
				}
				ids[b.ID] = true
			}
		}
	}
	if t.exe == "" {
		caller := os.Getenv("TERN_PANE")
		if os.Getenv("AX_TERN_COPY") != "" {
			s.origin, err = s.copyOrigin(caller)
			if err != nil {
				return nil, err
			}
		} else {
			_, block, err := s.find(s.instance + "-" + caller)
			if err != nil {
				return nil, errors.New("the calling Tern block is no longer in this window; reopen AgentSwitch from its current window")
			}
			s.origin = s.launcherOrigin(block, os.Getenv("AX_ORIGIN_TERN_PANE"))
		}
	}
	if now, err := t.instance(); err != nil || now != inst {
		return nil, errors.New("Tern daemon changed during inventory")
	}
	return s, nil
}

// Copy runs in the window process, not a floating picker. The handle is
// opaque unless it names a known daemon object, in which case it must agree
// with the one focused live block of the shown session and tab.
func (s *ternSnapshot) copyOrigin(handle string) (string, error) {
	_, b := s.shownBlock()
	id, err := strconv.ParseUint(handle, 10, 64)
	if err != nil || id == 0 || !b.running() || b.PIP != nil || s.ids[id] && b.ID != id {
		return "", errors.New("cannot verify the focused Tern block")
	}
	return ternID(b.ID), nil
}

// TernCopySource rechecks the daemon, focus and foreground after indexing.
// Never accept another mux's origin or a stale shell as permission to use
// the last opened Session.
func TernCopySource(inv *Inventory) (Pane, error) {
	changed := errors.New("focused Tern block changed or unavailable")
	if _, ok := os.LookupEnv("TERN_WINDOW_KEY"); !ok || inv == nil || !ternCaller() || !inv.Origin.IsTarget() {
		return Pane{}, changed
	}
	t := currentTern()
	s, err := t.snapshot()
	if err != nil {
		return Pane{}, err
	}
	src, b := s.shownBlock()
	owner, loc, wrapped := unwrapCompositeLocation(inv.Origin)
	id := s.paneID(b.ID)
	if wrapped {
		if owner != "tern" {
			return Pane{}, changed
		}
		id = wrapComposite(owner, id)
	}
	if loc.Instance != s.instance || loc.SessionID != ternID(src.Session) || loc.WindowID != ternID(src.Tab) || inv.OriginPane != id || s.origin != ternID(b.ID) {
		return Pane{}, changed
	}
	for _, p := range inv.Panes {
		if p.ID == id && !p.Dead && p.Location.Key() == inv.Origin.Key() && p.PID > 1 && t.foregroundGroup(context.Background(), s.origin) == p.PID {
			return p, nil
		}
	}
	return Pane{}, changed
}

// Tern's window Lua can expose an opaque handle instead of the daemon's
// uint64 ID. Do not unpack it or look it up as a Target. Only the launch
// command of this exact floating block can identify it as a plugin hint.
// The daemon supplies the actual owner and both must be live in one tab.
func (s *ternSnapshot) launcherOrigin(block ternBlock, hint string) string {
	caller := ternID(block.ID)
	if hint == "" || hint == caller {
		return caller
	}
	if block.PIP == nil || block.PIP.Stashed != nil || block.PIP.Owner == block.ID {
		return hint
	}
	owner := ternID(block.PIP.Owner)
	if hint == owner {
		return owner
	}
	id, err := strconv.ParseUint(hint, 10, 64)
	if err != nil || id == 0 || s.ids[id] || !strings.HasPrefix(block.Command, "exec env AX_ORIGIN_TERN_PANE="+hint+" ") {
		return hint
	}
	for _, parent := range s.Sessions {
		for i := range parent.Tabs {
			tab := &parent.Tabs[i]
			if !slices.ContainsFunc(tab.Blocks, func(b ternBlock) bool { return b.ID == block.ID }) {
				continue
			}
			for _, b := range tab.Blocks {
				if b.ID == block.PIP.Owner && b.PIP == nil && b.running() {
					tab.origin = owner
					return owner
				}
			}
			return hint
		}
	}
	return hint
}

func (s *ternSnapshot) find(id string) (Location, ternBlock, error) {
	for _, parent := range s.Sessions {
		for _, tab := range parent.Tabs {
			for _, b := range tab.Blocks {
				if b.running() && s.paneID(b.ID) == id {
					return s.location(parent, tab), b, nil
				}
			}
		}
	}
	return Location{}, ternBlock{}, errors.New("Tern block is no longer live in this window")
}

func (s *ternSnapshot) lookup(dst Location) (ternSession, ternTab, error) {
	if dst.Instance == s.instance {
		for _, p := range s.Sessions {
			if ternID(p.ID) == dst.SessionID {
				if dst.WindowID == "" {
					return p, ternTab{}, nil
				}
				for _, tab := range p.Tabs {
					if ternID(tab.ID) == dst.WindowID {
						return p, tab, nil
					}
				}
			}
		}
	}
	return ternSession{}, ternTab{}, errors.New("Tern destination changed; select the live Location again")
}

func (s *ternSnapshot) named(name string) (Location, error) {
	var dst Location
	for _, p := range s.Sessions {
		if p.Name == name {
			if dst.SessionID != "" {
				return Location{}, fmt.Errorf("multiple Tern sessions named %q", name)
			}
			dst = s.location(p, ternTab{})
		}
	}
	dst.Session = name
	return dst, nil
}

func (tab ternTab) anchor() (string, error) {
	caller := os.Getenv("TERN_PANE")
	origin := cmp.Or(tab.origin, os.Getenv("AX_ORIGIN_TERN_PANE"))
	skipCaller := caller != "" && origin != "" && origin != caller
	var fallback string
	for _, b := range tab.Blocks {
		if !b.running() {
			continue
		}
		id := ternID(b.ID)
		if skipCaller && id == caller {
			continue
		}
		if b.Focused {
			return id, nil
		}
		if skipCaller && id == origin {
			fallback = id
		} else if fallback == "" {
			fallback = id
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", errors.New("no live focused block in this Tern tab")
}

type ternOwner struct {
	id    string
	entry live.Entry
}

func (t ternMux) foregroundGroup(ctx context.Context, id string) int {
	raw, err := t.output(ctx, "process", id)
	if err != nil {
		return 0
	}
	var proc struct {
		Pane  uint64
		Group int
	}
	if json.Unmarshal(raw, &proc) != nil || ternID(proc.Pane) != id || proc.Group <= 0 {
		return 0
	}
	return proc.Group
}

// TernCallerForeground checks the caller's own block without relying on a
// Session report (the reopened harness hasn't published one yet).
func TernCallerForeground(pid int) bool {
	if pid <= 1 || !ternCaller() {
		return false
	}
	t := currentTern()
	inst, err := t.instance()
	if err != nil || t.foregroundGroup(context.Background(), os.Getenv("TERN_PANE")) != pid {
		return false
	}
	now, err := t.instance()
	return err == nil && now == inst
}

// The launch command and title can outlive a foreground process. Resolve the
// foreground group from Tern, then use the OS argv and AX harness identifiers.
func (t ternMux) foreground(ctx context.Context, id string, p *Pane, cfg config.Config, names map[string]bool, registered map[int]ternOwner) {
	pid := t.foregroundGroup(ctx, id)
	if pid == 0 {
		return
	}
	p.PID = pid
	argv := processArgvFn(pid)
	if len(argv) == 0 {
		return
	}
	p.Cmd = strings.TrimPrefix(filepath.Base(argv[0]), "-")
	if p.Shell() {
		return
	}
	p.Start = quoteShellArgv(argv)
	candidate := paneCandidateHarness(*p, argv, names, cfg.Harnesses)
	if candidate != "" && isNonInteractiveHarnessArgv(candidate, argv, cfg.Harnesses, true) {
		p.fgRejected = true
		return
	}
	if interpreter(p.Cmd) && candidate != "" {
		p.Cmd = candidate
	}
	if normalizeExecBase(p.Cmd) == "omp" {
		if names["omp"] {
			p.Agent = "omp"
		}
		return
	}
	if owner, ok := registered[p.PID]; ok && PaneMatchesRegisteredEntryWithArgv(*p, argv, owner.entry, "", names, cfg.Harnesses) {
		p.Tag = owner.id
	}
}

func (t ternMux) Inventory() (Inventory, error) { return managedInventory(t) }

func (t ternMux) nativeInventory() (Inventory, error) {
	return t.inventory(context.Background(), nil)
}

func (t ternMux) inventory(ctx context.Context, blocksOnly map[uint64]bool) (Inventory, error) {
	inv := Inventory{Scope: t.scope(), Windows: map[string]LocationRecord{}}
	s, err := t.snapshotContext(ctx)
	if err != nil {
		return inv, err
	}
	cfg, err := config.Load()
	if err != nil {
		return inv, err
	}
	names := cfg.HarnessNames()
	var caller, origin string
	if t.exe == "" {
		caller = os.Getenv("TERN_PANE")
		origin = s.origin
	}
	var panes []Pane
	var blocks []string
	for _, p := range s.Sessions {
		inv.add(s.location(p, ternTab{}), "")
		for _, tab := range p.Tabs {
			if len(tab.Blocks) == 1 && caller != "" && origin != caller && ternID(tab.Blocks[0].ID) == caller {
				continue
			}
			loc := s.location(p, tab)
			inv.add(loc, "")
			r := inv.Windows[loc.Key()]
			r.WindowIndex = tab.Number
			inv.Windows[loc.Key()] = r
			for i, b := range tab.Blocks {
				if !b.running() || blocksOnly != nil && !blocksOnly[b.ID] {
					continue
				}
				raw := ternID(b.ID)
				if caller != "" && origin != caller && raw == caller {
					continue
				}
				id := s.paneID(b.ID)
				if origin == raw {
					inv.Origin, inv.OriginPane = loc, id
				}
				panes = append(panes, Pane{Location: loc, ID: id, Window: loc.WindowID, Locator: id, Title: b.Title, Cwd: b.Cwd, PaneIndex: i, WindowIndex: tab.Number})
				blocks = append(blocks, raw)
			}
		}
	}
	registered := map[int]ternOwner{}
	for id, entry := range live.Snapshot() {
		if _, dup := registered[entry.PID]; dup {
			registered[entry.PID] = ternOwner{}
			continue
		}
		registered[entry.PID] = ternOwner{id, entry}
	}
	ctx, cancel := context.WithTimeout(ctx, muxCmdTimeout)
	defer cancel()
	var wg sync.WaitGroup
	workers := min(len(panes), 6)
	for n := 0; n < workers; n++ {
		wg.Go(func() {
			for i := n; i < len(panes) && ctx.Err() == nil; i += workers {
				p := &panes[i]
				t.foreground(ctx, blocks[i], p, cfg, names, registered)
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return inv, err
	}
	inv.FinalizeForConfig(panes, cfg)
	inv.Complete = blocksOnly == nil && s.Detached != nil && len(s.Detached) == 0
	return inv, nil
}

func (t ternMux) Panes() []Pane {
	inv, err := t.Inventory()
	if err != nil {
		axlog.Printf("Tern: %v", err)
	}
	return inv.Panes
}

func (t ternMux) currentPane() string {
	inst, err := t.instance()
	if err != nil || os.Getenv("TERN_PANE") == "" {
		return ""
	}
	return inst + "-" + os.Getenv("TERN_PANE")
}

func (t ternMux) rememberCurrent(agent string, _ int) error {
	s, err := t.snapshot()
	if err != nil {
		return err
	}
	loc, b, err := s.find(s.instance + "-" + os.Getenv("TERN_PANE"))
	if err != nil {
		return err
	}
	inv := Inventory{Scope: t.scope(), Windows: map[string]LocationRecord{}}
	inv.Associate(Pane{Location: loc, ID: s.paneID(b.ID)}, agent)
	_, err = RememberLocations(inv)
	return err
}

type ternResult struct{ Session, Tab, Block uint64 }

func (t ternMux) action(verb string, args ...string) (ternResult, error) {
	var r ternResult
	raw, err := t.output(context.Background(), verb, args...)
	if err != nil {
		return r, err
	}
	if err = json.Unmarshal(raw, &r); err != nil {
		return r, fmt.Errorf("tern %s did not confirm its result: %w", verb, err)
	}
	return r, nil
}

func (t ternMux) blockAction(verb, id string, args ...string) error {
	r, err := t.action(verb, append([]string{id}, args...)...)
	if err != nil {
		return err
	}
	if ternID(r.Block) != id {
		return fmt.Errorf("tern %s did not confirm block %s", verb, id)
	}
	return nil
}

func (t ternMux) Focus(id string) error {
	s, err := t.snapshot()
	if err != nil {
		return err
	}
	_, b, err := s.find(id)
	if err != nil {
		return err
	}
	return t.blockAction("focus", ternID(b.ID))
}

func (t ternMux) FocusLocation(dst Location) (string, error) {
	s, err := t.snapshot()
	if err != nil {
		return "", err
	}
	_, tab, err := s.lookup(dst)
	if err != nil {
		return "", err
	}
	id, err := tab.anchor()
	if err != nil {
		return "", err
	}
	if err = t.blockAction("focus", id); err != nil {
		return "", err
	}
	return s.instance + "-" + id, nil
}

func (t ternMux) ReadScreen(id string) (string, error) {
	s, err := t.snapshot()
	if err != nil {
		return "", err
	}
	_, b, err := s.find(id)
	if err != nil {
		return "", err
	}
	raw, err := t.output(context.Background(), "capture", ternID(b.ID))
	return string(raw), err
}

func (t ternMux) PaneTail(id string, n int) string {
	p, ok := SessionPane(t.Panes(), id)
	if !ok {
		return ""
	}
	text, err := t.ReadScreen(p.ID)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if n > 0 && len(lines) > n {
		return strings.Join(lines[len(lines)-n:], "\n")
	}
	return text
}

// Tern addresses a block, not a harness. Resolve a fresh foreground owner for
// each action, including Enter after paste. Never use a title or @focused.
func (t ternMux) checkedBlock(target, expected string, verify PaneVerifier) (string, Pane, error) {
	inv, err := t.Inventory()
	if err != nil {
		return "", Pane{}, err
	}
	p, ok := SessionPane(inv.Panes, target)
	if !ok || p.PID <= 0 || p.Cmd == "" || p.Dead || !p.Location.IsTarget() {
		return "", Pane{}, errors.New("no live Tern harness at the selected Location")
	}
	if err := verifyBlockOwner("Tern", p, target, expected, false, verify); err != nil {
		return "", Pane{}, err
	}
	inst, err := t.instance()
	block, found := strings.CutPrefix(p.ID, inst+"-")
	n, parseErr := strconv.ParseUint(block, 10, 64)
	if err != nil || inst != p.Location.Instance || !found || parseErr != nil || n == 0 {
		return "", Pane{}, errors.New("Tern block or daemon changed")
	}
	return block, p, nil
}

func (t ternMux) Send(id, text string, enter bool) error {
	return t.SendChecked(id, "", text, enter, nil)
}

func (t ternMux) SendChecked(target, expected, text string, enter bool, verify PaneVerifier) error {
	block, orig, err := t.checkedBlock(target, expected, verify)
	if err != nil {
		return err
	}
	if text != "" {
		if err := t.blockAction("send", block, "paste", "--", text); err != nil {
			return fmt.Errorf("Tern paste not confirmed; inspect the draft before retrying: %w", err)
		}
	}
	if !enter {
		return nil
	}
	if text != "" {
		time.Sleep(submitDelay)
		_, cur, err := t.checkedBlock(orig.ID, cmp.Or(expected, orig.SessionID), verify)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrTextStaged, err)
		}
		if cur.ID != orig.ID || cur.Location.Key() != orig.Location.Key() || cur.PID != orig.PID || cur.Cmd != orig.Cmd || cur.SessionID != orig.SessionID {
			return fmt.Errorf("%w: Tern Session changed before Enter", ErrTextStaged)
		}
	}
	err = t.blockAction("send", block, "keys", "enter")
	if err != nil && text != "" {
		return fmt.Errorf("%w: %w", ErrTextStaged, err)
	}
	return err
}

func (t ternMux) Interrupt(id string) error {
	return t.InterruptChecked(id, "", nil)
}

func (t ternMux) InterruptChecked(target, expected string, verify PaneVerifier) error {
	block, _, err := t.checkedBlock(target, expected, verify)
	if err != nil {
		return err
	}
	return t.blockAction("send", block, "keys", "ctrl+c")
}

func (t ternMux) CloseWindow(id string) error {
	return t.closeChecked(id, "", nil)
}

func (t ternMux) closeChecked(target, expected string, verify PaneVerifier) error {
	block, _, err := t.checkedBlock(target, expected, verify)
	if err != nil {
		return err
	}
	return t.blockAction("close", block)
}

func ternName(name string) error {
	if strings.TrimSpace(name) == "" || strings.HasPrefix(name, "--") || name == "-h" || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("invalid Tern name %q", name)
	}
	return nil
}

func (t ternMux) changeLocation(loc Location, verb, value string, _ Location) error {
	if verb != "rename" && verb != "close" {
		return fmt.Errorf("Tern does not support Location action %q from AgentSwitch", verb)
	}
	if verb == "rename" {
		if err := ternName(value); err != nil {
			return err
		}
	}
	s, err := t.snapshot()
	if err != nil {
		return err
	}
	_, tab, err := s.lookup(loc)
	if err != nil {
		return err
	}
	if verb == "close" {
		if !loc.IsTarget() {
			r, err := t.action("kill", "session", loc.SessionID)
			if err == nil && ternID(r.Session) != loc.SessionID {
				return errors.New("Tern did not confirm session closure")
			}
			return err
		}
		// Tern closes individual blocks, not tabs. Never close a new block
		// or follow a block moved to a different Target during the action.
		for i, b := range tab.Blocks {
			if i > 0 {
				s, err = t.snapshot()
				if err != nil {
					return err
				}
				_, current, err := s.lookup(loc)
				if err != nil || !slices.ContainsFunc(current.Blocks, func(c ternBlock) bool { return c.ID == b.ID }) {
					return errors.New("Tern tab changed during close; inspect before retrying")
				}
			}
			if err := t.blockAction("close", ternID(b.ID)); err != nil {
				return err
			}
		}
		return nil
	}
	if loc.IsTarget() {
		id, err := tab.anchor()
		if err != nil {
			return err
		}
		return t.blockAction("rename", id, value)
	}
	r, err := t.action("rename", loc.SessionID, value)
	if err == nil && ternID(r.Session) != loc.SessionID {
		return errors.New("Tern did not confirm session rename")
	}
	return err
}

func (t ternMux) createLocation(parent Location, name string) (Location, error) {
	newParent := parent.SessionID == "" && parent.Session == ""
	if newParent {
		parent.Session = name
		name = ""
	}
	loc, _, err := t.PlaceAgentPane(parent, AgentPlacement{Title: name, ExactTitle: true})
	if newParent {
		loc.WindowID, loc.Window = "", ""
	}
	return loc, err
}

func (t ternMux) Open(dir, title, command, agent, target string, focus bool) error {
	s, err := t.snapshot()
	if err != nil {
		return err
	}
	var dst Location
	if target == "" {
		for _, p := range s.Sessions {
			if p.Shown {
				dst = s.location(p, ternTab{})
				break
			}
		}
		if dst.SessionID == "" {
			return errors.New("no Tern session shown; choose a Location")
		}
	} else {
		dst, err = s.named(prefixName(target))
		if err != nil {
			return err
		}
	}
	return t.openAt(dst, dir, title, command, agent, focus)
}

func (t ternMux) openAt(dst Location, dir, title, command, agent string, focus bool) error {
	if strings.TrimSpace(command) == "" {
		return errors.New("missing Tern launch command")
	}
	_, id, err := t.PlaceAgentPane(dst, AgentPlacement{Dir: dir, Title: title, Command: command, Agent: agent})
	if err == nil && focus {
		return t.Focus(id)
	}
	return err
}

// Only restore to a live, exact tab. A recycled label is not a destination.
func (t ternMux) RestoreWindow(loc Location, a AgentPlacement, focus bool) error {
	if !loc.IsTarget() || a.Command == "" || a.Pane != "" {
		return errors.New("select a live Tern Location to resume this Session")
	}
	_, id, err := t.PlaceAgentPane(loc, a)
	if err == nil && focus {
		return t.Focus(id)
	}
	return err
}

func (t ternMux) NewPane(loc Location, cmd string) error {
	if !loc.IsTarget() {
		return errors.New("select a Tern tab")
	}
	_, id, err := t.PlaceAgentPane(loc, AgentPlacement{Command: cmd})
	if err != nil {
		return err
	}
	return t.Focus(id)
}

func (t ternMux) LaunchInParent(parent Location, a AgentPlacement) error {
	if parent.IsTarget() || a.Pane != "" {
		return errors.New("select a Tern session for a new tab")
	}
	_, err := t.PlaceAgent(parent, a)
	return err
}

func (t ternMux) PlaceAgent(dst Location, a AgentPlacement) (Location, error) {
	loc, _, err := t.PlaceAgentPane(dst, a)
	return loc, err
}

func (t ternMux) PlaceAgentPane(dst Location, a AgentPlacement) (Location, string, error) {
	if a.NoRelocate && a.Pane != "" {
		return Location{}, "", errors.New("Tern placement forbids moving a live block")
	}
	if a.Pane == "" && (a.NativePID != 0 || (a.Agent != "" && strings.TrimSpace(a.Command) == "")) {
		return Location{}, "", errors.New("missing Tern source block or launch command")
	}
	if a.Endpoint != "" || a.RequireEndpoint || strings.Contains(a.Agent, "/") {
		return Location{}, "", errors.New("Tern placement requires a local Session")
	}
	var loc Location
	var id string
	err := axdir.WithLock(filepath.Join(axdir.State("locations"), "tern.lock"), func() error {
		s, err := t.snapshot()
		if err != nil {
			return err
		}
		if a.Pane != "" {
			loc, id, err = t.move(s, dst, a)
		} else {
			loc, id, err = t.launch(s, dst, a)
		}
		return err
	})
	return loc, id, err
}

func (t ternMux) launch(s *ternSnapshot, dst Location, a AgentPlacement) (Location, string, error) {
	var args []string
	verb := "new"
	if dst.SessionID == "" {
		if (dst.Instance != "" && dst.Instance != s.instance) || dst.WindowID != "" {
			return Location{}, "", errors.New("incomplete Tern location")
		}
		if err := ternName(dst.Session); err != nil {
			return Location{}, "", err
		}
		if found, err := s.named(dst.Session); err != nil || found.SessionID != "" {
			return Location{}, "", fmt.Errorf("Tern session %q already exists; select it by ID", dst.Session)
		}
		args = []string{"session", dst.Session}
	} else {
		parent, tab, err := s.lookup(dst)
		if err != nil {
			return Location{}, "", err
		}
		if a.CreateOnly {
			if parent.Name != dst.Session || slices.ContainsFunc(parent.Tabs, func(tab ternTab) bool {
				return s.location(parent, tab).Window == a.Title
			}) {
				return Location{}, "", errClosedChanged
			}
		}
		if dst.IsTarget() {
			anchor, err := tab.anchor()
			if err != nil {
				return Location{}, "", err
			}
			verb = "split"
			args = []string{anchor, "right"}
		} else {
			args = []string{"tab", dst.SessionID}
		}
	}
	if !dst.IsTarget() && a.Title != "" {
		if err := ternName(a.Title); err != nil {
			return Location{}, "", err
		}
	}
	if a.Dir != "" {
		args = append(args, "--cwd", a.Dir)
	}
	if a.Command != "" {
		args = append(args, "--", "/bin/sh", "-c", a.Command)
	}
	r, err := t.action(verb, args...)
	if err != nil {
		return Location{}, "", err
	}
	if r.Block == 0 || r.Session == 0 || r.Tab == 0 || (dst.SessionID != "" && ternID(r.Session) != dst.SessionID) || (dst.IsTarget() && ternID(r.Tab) != dst.WindowID) {
		return Location{}, "", errors.New("Tern did not confirm the requested Location; inspect before retrying")
	}
	if !dst.IsTarget() && a.Title != "" {
		if err = t.blockAction("rename", ternID(r.Block), a.Title); err != nil {
			return Location{}, "", fmt.Errorf("Tern created block %d but could not name its tab: %w", r.Block, err)
		}
	}
	id := s.paneID(r.Block)
	after, err := t.snapshot()
	if err != nil {
		return Location{}, "", err
	}
	placed, _, err := after.find(id)
	if err != nil {
		return Location{}, "", err
	}
	if placed.SessionID != ternID(r.Session) || placed.WindowID != ternID(r.Tab) || (dst.SessionID == "" && placed.Session != dst.Session) || (!dst.IsTarget() && a.Title != "" && placed.Window != a.Title) {
		return Location{}, "", errors.New("Tern Location changed during launch; inspect before retrying")
	}
	return placed, id, nil
}

func (t ternMux) MoveWindow(id, target string) error {
	inv, err := t.Inventory()
	if err != nil {
		return err
	}
	p, ok := SessionPane(inv.Panes, id)
	if !ok {
		return fmt.Errorf("no live Tern Session %q", id)
	}
	s, err := t.snapshot()
	if err != nil {
		return err
	}
	dst, err := s.named(target)
	if err != nil {
		return err
	}
	_, err = t.PlaceAgent(dst, AgentPlacement{Pane: p.ID, NativePID: p.PID, Agent: p.SessionID})
	return err
}

func (t ternMux) move(s *ternSnapshot, dst Location, a AgentPlacement) (Location, string, error) {
	src, b, err := s.find(a.Pane)
	if err != nil {
		return Location{}, "", err
	}
	inv, err := t.Inventory()
	if err != nil {
		return Location{}, "", err
	}
	p, ok := SessionPane(inv.Panes, a.Pane)
	if !ok || p.ID != a.Pane || p.Location.Key() != src.Key() || p.PID <= 0 || p.PID != a.NativePID || p.Shell() {
		return Location{}, "", errors.New("Tern source process changed or could not be verified")
	}
	if a.VerifyScreen != nil && !p.SessionVerified {
		screen, err := t.ReadScreen(p.ID)
		if err != nil || !a.VerifyScreen(screen, p.Cwd) {
			return Location{}, "", ErrThreadUnverified
		}
	} else if a.Agent != "" && (p.SessionID != a.Agent || (IsOMPPane(p) && !VerifiedOMP(p, a.Agent))) {
		return Location{}, "", errors.New("Tern source Session changed")
	}
	if src.Key() == dst.Key() {
		return src, p.ID, nil
	}
	if !dst.IsTarget() && a.Title != "" {
		if err := ternName(a.Title); err != nil {
			return Location{}, "", err
		}
	}
	if dst.SessionID == "" {
		target, _, err := t.launch(s, dst, AgentPlacement{Title: a.Title})
		if err != nil {
			return Location{}, "", err
		}
		dst = target
		s, err = t.snapshot()
		if err != nil {
			return Location{}, "", err
		}
	}
	parent, tab, err := s.lookup(dst)
	if err != nil {
		return Location{}, "", err
	}
	if !dst.IsTarget() && src.ParentKey() == dst.ParentKey() {
		_, cur, _ := s.lookup(src)
		if len(cur.Blocks) == 1 {
			return src, p.ID, nil
		}
	}
	id := ternID(b.ID)
	if dst.IsTarget() || src.ParentKey() != dst.ParentKey() {
		if !dst.IsTarget() && len(parent.Tabs) > 0 {
			tab = parent.Tabs[0]
		}
		anchor, err := tab.anchor()
		if err != nil {
			return Location{}, "", err
		}
		if err = t.blockAction("move", id, "right-of", anchor); err != nil {
			return Location{}, "", err
		}
		if !dst.IsTarget() {
			midway, err := t.snapshot()
			if err != nil {
				return Location{}, "", err
			}
			landed, _, err := midway.find(p.ID)
			if err != nil || landed.ParentKey() != dst.ParentKey() || landed.WindowID != ternID(tab.ID) {
				return Location{}, "", errors.New("Tern move changed destination; inspect the moved block before continuing")
			}
		}
	}
	if !dst.IsTarget() {
		if err = t.blockAction("move", id, "new-tab"); err != nil {
			return Location{}, "", fmt.Errorf("cannot separate the moved Tern block; inspect its current tab: %w", err)
		}
		if a.Title != "" {
			if err = t.blockAction("rename", id, a.Title); err != nil {
				return Location{}, "", err
			}
		}
	}
	after, err := t.snapshot()
	if err != nil {
		return Location{}, "", err
	}
	loc, _, err := after.find(p.ID)
	if err != nil {
		return Location{}, "", err
	}
	if loc.ParentKey() != dst.ParentKey() || (dst.IsTarget() && loc.Key() != dst.Key()) {
		return Location{}, "", errors.New("Tern did not confirm move destination")
	}
	return loc, p.ID, nil
}
