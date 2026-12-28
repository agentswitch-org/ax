package mux

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
)

var errDesktopCoreMismatch = errors.New("Herdr Desktop window and Core have no matching terminal locations")

type desktop struct{}
type desktopArgs = map[string]any

func (desktop) Active() bool     { return true }
func (desktop) HasWindows() bool { return true }

func desktopCommand(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		var failure *exec.ExitError
		if errors.As(err, &failure) {
			detail := strings.TrimSpace(string(failure.Stderr))
			var response struct{ Error string }
			if json.Unmarshal(out, &response) == nil && response.Error != "" {
				detail = response.Error
			}
			return nil, fmt.Errorf("%s %s: %w: %s", name, args[0], err, detail)
		}
	}
	return out, err
}

func desktopApp(result any, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := desktopCommand(ctx, nil, "herdr-app", args...)
	if err != nil {
		return err
	}
	if result == nil {
		result = new(map[string]any)
	}
	return json.Unmarshal(out, result)
}

func desktopAction(method string, params desktopArgs, result any) error {
	data, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return desktopApp(result, "do", method, string(data))
}

func desktopCore(method string, params desktopArgs, result any) error {
	if params == nil {
		params = desktopArgs{}
	}
	data, err := json.Marshal(desktopArgs{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	data = append(data, '\n')
	timeout := 8 * time.Second
	if method == "terminal.send" || method == "terminal.keys" || method == "terminal.interrupt" {
		timeout = 75 * time.Second
	}
	var reply struct {
		ID     int
		Result json.RawMessage
		Error  *struct{ Message string }
	}
	socket := cmp.Or(os.Getenv("HC_SOCKET"), os.Getenv("HC_TERMINAL_SOCKET"))
	if runtime.GOOS != "windows" && socket != "" {
		conn, err := net.DialTimeout("unix", socket, 2*time.Second)
		if err != nil {
			return err
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
			return err
		}
		if _, err := conn.Write(data); err != nil {
			return err
		}
		if err := json.NewDecoder(conn).Decode(&reply); err != nil {
			return fmt.Errorf("Herdr Core %s: %w", method, err)
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		out, err := desktopCommand(ctx, data, "hc", "connect")
		if err != nil {
			return err
		}
		if err := json.Unmarshal(out, &reply); err != nil {
			return fmt.Errorf("Herdr Core %s: %w", method, err)
		}
	}
	if reply.Error != nil {
		return fmt.Errorf("Herdr Core %s: %s", method, reply.Error.Message)
	}
	if reply.ID != 1 || len(reply.Result) == 0 || string(reply.Result) == "null" {
		return fmt.Errorf("invalid Herdr Core response to %s", method)
	}
	if result != nil {
		return json.Unmarshal(reply.Result, result)
	}
	return nil
}

type desktopTerminal struct {
	Address, State, Cwd string
	Argv                []string
	StatusMS            int64 `json:"status_ms"`
	Turn                uint64
	Status              struct{ App, State string }
	Labels              map[string]string
	Foreground          *struct {
		PID       int
		Name, Cwd string
		Argv      []string
	}
}

const desktopAgent = "ax.session"
const desktopPID = "ax.foreground"
const desktopEndpoint = "ax.endpoint"

func desktopCaller() bool {
	id := os.Getenv("HC_TERMINAL_ID")
	if !desktopAddress(id) {
		return false
	}
	if own, target := os.Getenv("HC_TERMINAL_SOCKET"), os.Getenv("HC_SOCKET"); own != "" && target != "" && own != target {
		return false
	}
	var t desktopTerminal
	return desktopCore("terminal.get", desktopArgs{"terminal": id}, &t) == nil && t.Address == id && t.State == "live" && (t.Labels["herdr.space"] != "" && t.Labels["herdr.tab"] != "" || t.Labels[desktopAgent] != "")
}

func desktopAddress(id string) bool {
	if len(id) < 2 || id[0] != 't' {
		return false
	}
	for _, c := range id[1:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z') {
			return false
		}
	}
	return true
}

type desktopPaneView struct {
	Pane, Terminal, App, Status, Name string
}

type desktopLayout struct {
	Spaces []struct {
		ID, Name, Machine string
		Active            bool
		Tabs              []struct {
			ID, Name  string
			Terminals []desktopPaneView
		}
	}
}

type desktopSnapshot struct {
	Inventory
	instance  string
	active    Location
	shown     map[string]Location
	views     map[string]desktopPaneView
	terminals map[string]desktopTerminal
}

func (t desktopTerminal) pane(loc Location, names map[string]bool) Pane {
	return t.paneWithHosts(loc, names, nil)
}

func (t desktopTerminal) paneWithHosts(loc Location, names map[string]bool, hosts []config.Host) Pane {
	return t.paneWithConfigAndHosts(loc, names, nil, hosts)
}

func desktopForegroundSessionID(p Pane, strippedArgv, rawArgv []string, names map[string]bool, harnesses []config.Harness) string {
	candidates := [][]string{strippedArgv, rawArgv}
	if len(rawArgv) == 0 && p.PID > 0 {
		if procArgv := processArgvFn(p.PID); len(procArgv) > 0 {
			candidates = append(candidates, procArgv)
			if len(procArgv) > 1 && !names[filepath.Base(procArgv[0])] && names[filepath.Base(procArgv[1])] {
				candidates = append(candidates, procArgv[1:])
			}
		}
	}
	for _, argv := range candidates {
		if len(argv) == 0 {
			continue
		}
		if sid := sessionIDFromArgvForConfig(argv, names, harnesses); sid != "" {
			return sid
		}
		if p.PID > 0 && semverBinaryName(normalizeExecBase(argv[0])) && (isClaudeVersionedPath(argv[0]) || herdrCmdMatchesAgent(p, "claude", names)) {
			if sid, ok := sessionIDFromFlagArgsForConfig("claude", false, argv[1:], harnesses, false); ok && sid != "" {
				return sid
			}
		}
	}
	return ""
}

func (t desktopTerminal) paneWithConfigAndHosts(loc Location, names map[string]bool, harnesses []config.Harness, hosts []config.Host) Pane {
	p := Pane{ID: t.Address, Locator: t.Address, Window: loc.WindowID, Location: loc, Cwd: t.Cwd, Endpoint: strings.TrimSpace(t.Labels[desktopEndpoint])}
	f := t.Foreground
	if f == nil || f.PID <= 0 {
		return p
	}
	p.Cmd, p.PID, p.fgCwd, p.Cwd = strings.TrimPrefix(filepath.Base(f.Name), "-"), f.PID, strings.TrimSpace(f.Cwd), cmp.Or(f.Cwd, t.Cwd)
	if p.Shell() {
		return p
	}
	argv := f.Argv
	if len(argv) > 1 && !names[filepath.Base(argv[0])] && names[filepath.Base(argv[1])] {
		argv = argv[1:]
	}
	var words []string
	for _, word := range argv {
		words = append(words, shell.QuotePosix(word))
	}
	p.Start = strings.Join(words, " ")
	checkArgv := argv
	if len(checkArgv) == 0 && p.PID > 0 {
		checkArgv = processArgvFn(p.PID)
	}
	if fgCandidate := paneCandidateHarness(p, checkArgv, names, harnesses); fgCandidate != "" {
		if (len(checkArgv) > 0 && isNonInteractiveHarnessArgv(fgCandidate, checkArgv, harnesses, true)) ||
			(len(f.Argv) > 0 && isNonInteractiveHarnessArgv(fgCandidate, f.Argv, harnesses, true)) {
			p.fgRejected = true
			return p
		}
	}
	if pid := t.Labels[desktopPID]; pid == "" || pid == strconv.Itoa(f.PID) {
		p.Tag = t.Labels[desktopAgent]
	}
	if strings.Contains(p.Tag, "/") {
		if matched, unv := herdrPaneMatchesRemoteTransportStatus(p, p.Tag, p.Tag, hosts); matched {
			p.SessionID = p.Tag
		} else if unv {
			p.markUnverified(p.Tag)
		} else if paneLooksLikeForeignRemoteAttach(p, p.Tag, hosts) {
			p.foreignTag = p.Tag
		}
		return p
	}
	if isOpenCodePaneForConfig(p, names, harnesses) {
		if p.PID <= 0 {
			return p
		}
		if id, observed := live.OpenCodeRoute(p.PID); observed {
			p.SessionID = id
			return p
		}
	}
	if IsPiPaneForConfig(p, names, harnesses) && p.PID > 0 {
		if launch, active, fresh := live.PiRouteStatus(p.PID); launch != "" {
			if fresh && active != "" && (p.Tag == "" || p.Tag == launch || p.Tag == active) && (active == launch || !live.LaunchPendingOrRunning(active)) {
				p.SessionID = active
			}
			return p
		}
	}
	if fgID := desktopForegroundSessionID(p, argv, f.Argv, names, harnesses); fgID != "" {
		p.SessionID = fgID
		return p
	}
	p.SessionID = paneSessionIDForConfig(p, names, harnesses, true)
	return p
}

// HerdrAttachClient returns the native viewer, not a second harness. Only a
// live Core terminal whose AX label and foreground process both agree with
// the checked local process record can be used across muxes.
func HerdrAttachClient(id string, entry live.Entry) ([]string, error) {
	path, err := exec.LookPath("hc")
	if err != nil || !live.Running(entry) {
		return nil, nil
	}
	var list struct{ Terminals []desktopTerminal }
	if err := desktopCore("terminal.list", nil, &list); err != nil {
		return nil, fmt.Errorf("Session is already running; cannot verify a Herdr terminal: %w", err)
	}
	var address string
	for _, t := range list.Terminals {
		if t.State != "live" || !desktopAddress(t.Address) || t.Labels[desktopAgent] != id || t.Foreground == nil || t.Foreground.PID != entry.PID || t.Labels[desktopPID] != strconv.Itoa(entry.PID) {
			continue
		}
		if address != "" {
			return nil, errors.New("multiple Herdr terminals claim this Session; refusing to choose")
		}
		address = t.Address
	}
	if address == "" || !live.Running(entry) {
		return nil, nil
	}
	return []string{path, "attach", address}, nil
}

func (desktop) snapshot() (desktopSnapshot, error) {
	s := desktopSnapshot{Inventory: Inventory{Scope: "herdr-app:", Windows: map[string]LocationRecord{}}, shown: map[string]Location{}, terminals: map[string]desktopTerminal{}}
	var hello struct {
		Generation int
		Core       struct{ ID string }
	}
	if err := desktopCore("hello", nil, &hello); err != nil {
		return s, err
	}
	if hello.Generation != 1 || hello.Core.ID == "" {
		return s, fmt.Errorf("unsupported Herdr Core protocol generation %d", hello.Generation)
	}
	s.instance = hello.Core.ID
	s.Scope += s.instance
	var list struct{ Terminals []desktopTerminal }
	if err := desktopCore("terminal.list", nil, &list); err != nil {
		return s, err
	}
	if list.Terminals == nil {
		return s, errors.New("Herdr Core returned no terminal inventory")
	}
	var layout desktopLayout
	layoutErr := desktopApp(&layout, "ls")
	if layoutErr == nil && layout.Spaces == nil {
		layoutErr = errors.New("Herdr Desktop returned no space inventory")
	}
	exe, _ := os.Executable()
	menus := map[string]bool{}
	for _, t := range list.Terminals {
		if t.State == "live" && desktopMenuVerb(t.Argv, exe) != "" {
			menus[t.Address] = true
		}
	}
	s.views = s.readLayout(layout, os.Getenv("HC_TERMINAL_ID"), os.Getenv("AX_DESKTOP_ORIGIN"), menus)
	cfg, err := config.Load()
	if err != nil {
		return s, err
	}
	names := cfg.HarnessNames()
	hosts := hostreg.Merge(cfg.Hosts)
	registered := map[int]string{}
	running := live.Snapshot()
	for id, entry := range running {
		if _, seen := registered[entry.PID]; !seen || live.Running(entry) {
			registered[entry.PID] = id
		}
	}
	matched := false
	for _, t := range list.Terminals {
		if !desktopAddress(t.Address) || t.State != "live" {
			continue
		}
		loc, shown := s.shown[t.Address]
		if shown && t.Labels["herdr.space"] == loc.SessionID && t.Labels["herdr.tab"] == loc.WindowID {
			matched = true
		}
		s.terminals[t.Address] = t
		if menus[t.Address] || (!shown && t.Labels[desktopAgent] == "" && t.Labels["herdr.space"] == "") {
			continue
		}
		p := t.paneWithConfigAndHosts(loc, names, cfg.Harnesses, hosts)
		if p.paneUnverified && p.Tag != "" {
			if s.unverifiedTags == nil {
				s.unverifiedTags = map[string]bool{}
			}
			s.unverifiedTags[p.Tag] = true
		}
		if p.PID > 0 {
			if launch, active, fresh := live.PiRouteStatus(p.PID); launch != "" {
				if !fresh {
					s.unverifiedPi = true
					p.paneUnverifiedPi = true
					p.SessionID = ""
				} else if active == "" {
					p.SessionID = ""
				}
			}
		}
		if v, ok := s.views[t.Address]; ok && !p.Shell() && !p.fgRejected && (t.Status.State != "" || v.Status != "") {
			p.Agent, p.AgentName = cmp.Or(t.Status.App, v.App, p.Cmd, "agent"), v.Name
			// Core timestamps and turn counts belong to its reported status;
			// the Desktop layout can lag by a refresh.
			p.AgentStatus = cmp.Or(t.Status.State, v.Status)
			if t.Status.State != "" {
				p.CompletedTurns = t.Turn
				if t.StatusMS > 0 {
					p.StatusAt = time.UnixMilli(t.StatusMS)
				}
			}
		}
		if id := registered[p.PID]; id != "" && !p.Shell() && !p.fgRejected && live.Running(running[id]) {
			allowRegistered := paneCmdMayOwnTagForConfig(p, names, cfg.Harnesses)
			if allowRegistered {
				var fgArgv []string
				if t.Foreground != nil {
					fgArgv = t.Foreground.Argv
				}
				if len(fgArgv) == 0 {
					fgArgv = processArgvFn(p.PID)
				}
				if len(fgArgv) == 0 {
					allowRegistered = false
				} else {
					stripped := fgArgv
					if len(stripped) > 1 && !names[filepath.Base(stripped[0])] && names[filepath.Base(stripped[1])] {
						stripped = stripped[1:]
					}
					if !registeredEntryMatchesArgv(running[id].Cmd, fgArgv) && (len(stripped) == len(fgArgv) || !registeredEntryMatchesArgv(running[id].Cmd, stripped)) {
						allowRegistered = false
					}
				}
			}
			if allowRegistered && isOpenCodePaneForConfig(p, names, cfg.Harnesses) {
				if _, observed := live.OpenCodeRoute(p.PID); observed {
					allowRegistered = false
				}
			}
			if allowRegistered && (isFormatPaneForConfig(p, names, cfg.Harnesses, "pi") || p.Agent == "pi") {
				if p.paneUnverifiedPi {
					allowRegistered = false
				} else if launch, active, fresh := live.PiRouteStatus(p.PID); launch != "" && (!fresh || active != id) {
					allowRegistered = false
				}
			}
			if allowRegistered {
				p.SessionID = cmp.Or(p.SessionID, id)
			}
			if p.AgentName == "" {
				p.AgentName = piLaunchName(running[id].Cmd)
			}
		}
		s.Panes = append(s.Panes, p)
	}
	IdentifyPanesForConfig(s.Panes, cfg)
	s.recordExternalIdentified(cfg)
	s.indexPanes(s.Panes)
	if layoutErr != nil {
		return s, fmt.Errorf("open the Herdr Desktop window to use Locations: %w", layoutErr)
	}
	if len(s.shown) > 0 && !matched {
		return s, errDesktopCoreMismatch
	}
	s.Complete = true
	return s, nil
}

func (s *desktopSnapshot) readLayout(layout desktopLayout, caller, launch string, menus map[string]bool) map[string]desktopPaneView {
	menu, origin, launched := strings.Cut(launch, ":")
	launched = launched && menu != "" && menu == caller
	spaceID, rest, _ := strings.Cut(origin, ":")
	tabID, paneID, _ := strings.Cut(rest, ":")
	views := map[string]desktopPaneView{}
	for _, space := range layout.Spaces {
		if space.Machine != "" {
			continue
		}
		parent := Location{Instance: s.instance, SessionID: space.ID, Session: space.Name}
		s.add(parent, "")
		if space.Active {
			s.active = parent
		}
		for _, tab := range space.Tabs {
			loc := parent
			loc.Window, loc.WindowID = tab.Name, tab.ID
			// A shortcut creates a disposable tab to host AX itself. Keep its
			// pane for Core/window validation, but not as a target or in history.
			if len(tab.Terminals) != 1 || !menus[tab.Terminals[0].Terminal] {
				s.add(loc, "")
			}
			if launched && spaceID == space.ID && tabID == tab.ID {
				s.Origin = loc
			}
			for _, v := range tab.Terminals {
				if desktopAddress(v.Terminal) {
					if launched && spaceID == space.ID && tabID == tab.ID && paneID != "" && paneID == v.Pane {
						s.OriginPane = v.Terminal
					}
					s.shown[v.Terminal] = loc
					views[v.Terminal] = v
				}
			}
		}
	}
	if !launched {
		s.Origin = s.shown[caller]
		if s.Origin.IsTarget() {
			s.OriginPane = caller
		}
	}
	return views
}

func piLaunchName(command string) string {
	commands, err := shell.Commands(command)
	if err != nil || len(commands) != 1 {
		return ""
	}
	argv := commands[0]
	if len(argv) == 0 || filepath.Base(argv[0]) != "pi" {
		return ""
	}
	for i, word := range argv {
		if word == "--" {
			break
		}
		if (word == "--name" || word == "-n") && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

func (d desktop) Inventory() (Inventory, error) { return managedInventory(d) }

func (d desktop) nativeInventory() (Inventory, error) {
	s, err := d.snapshot()
	return s.Inventory, err
}

func (d desktop) Panes() []Pane {
	s, err := d.Inventory()
	if err != nil {
		axlog.Printf("Herdr Desktop inventory: %v", err)
	}
	return s.Panes
}
func (d desktop) Focus(id string) error {
	s, err := d.snapshot()
	if err != nil {
		return err
	}
	if loc, ok := s.shown[id]; !ok || s.terminals[id].Labels["herdr.tab"] != loc.WindowID || s.terminals[id].Labels["herdr.space"] != loc.SessionID {
		return fmt.Errorf("Herdr Desktop terminal %s has no pane in this window", id)
	}
	action := "pane.focus"
	for _, p := range s.Panes {
		if p.ID == id && p.Agent != "" {
			action = "agent.focus"
			break
		}
	}
	return desktopAction(action, desktopArgs{"terminal": id}, nil)
}

func (d desktop) agent(id string) (Pane, error) {
	s, err := d.snapshot()
	p, found := SessionPane(s.Panes, id)
	if errors.Is(err, errDesktopCoreMismatch) {
		return Pane{}, err
	}
	if !found {
		if err != nil {
			return Pane{}, err
		}
		return Pane{}, fmt.Errorf("no live Herdr Desktop terminal for %q", id)
	}
	return p, nil
}

func (d desktop) agentChecked(id, expectedSessionID string, verify PaneVerifier) (Pane, error) {
	p, err := d.agent(id)
	if err != nil {
		return Pane{}, err
	}
	effectiveExpected := effectiveExpectedSessionID(p, id, expectedSessionID)
	if err := verifyPaneOwner(p, effectiveExpected, loadHarnessNamesForSend(), verify); err != nil {
		return Pane{}, err
	}
	return p, nil
}

func (d desktop) Send(id, text string, enter bool) error {
	return d.SendChecked(id, "", text, enter, nil)
}

func (d desktop) SendVerified(target, expectedSessionID, text string, enter bool) error {
	return d.SendChecked(target, expectedSessionID, text, enter, nil)
}

func (d desktop) SendChecked(id, expectedSessionID, text string, enter bool, verify PaneVerifier) error {
	if !enter {
		return errors.New("Herdr Core cannot paste without submitting in an existing Desktop view")
	}
	p, err := d.agentChecked(id, expectedSessionID, verify)
	if err != nil {
		return err
	}
	if text == "" {
		return desktopCore("terminal.keys", desktopArgs{"terminal": p.ID, "keys": []string{"enter"}}, nil)
	}
	return desktopCore("terminal.send", desktopArgs{"terminal": p.ID, "text": text}, nil)
}

func (d desktop) Interrupt(id string) error {
	return d.InterruptChecked(id, "", nil)
}

func (d desktop) InterruptVerified(target, expectedSessionID string) error {
	return d.InterruptChecked(target, expectedSessionID, nil)
}

func (d desktop) InterruptChecked(id, expectedSessionID string, verify PaneVerifier) error {
	p, err := d.agentChecked(id, expectedSessionID, verify)
	if err != nil {
		return err
	}
	var result struct{ Key, Outcome string }
	if err := desktopCore("terminal.interrupt", desktopArgs{"terminal": p.ID}, &result); err != nil {
		return err
	}
	switch result.Outcome {
	case "stopped", "exited", "unknown":
		return nil
	case "still_working":
		return fmt.Errorf("terminal %s is still working after %s", p.ID, result.Key)
	default:
		return fmt.Errorf("unexpected interrupt outcome %q for %s", result.Outcome, p.ID)
	}
}
func (d desktop) CloseWindow(id string) error {
	p, err := d.agent(id)
	if err != nil {
		return err
	}
	return desktopCore("terminal.kill", desktopArgs{"terminal": p.ID}, nil)
}
func (d desktop) PaneTail(id string, lines int) string {
	p, err := d.agent(id)
	if err != nil {
		return ""
	}
	text, err := desktopReadText(p.ID, max(lines, 0))
	if err != nil {
		axlog.Printf("Herdr Desktop read: %v", err)
		return ""
	}
	return text
}

func (desktop) ReadScreen(target string) (string, error) {
	return desktopReadText(target, 0)
}

func desktopReadText(target string, history int) (string, error) {
	var r struct{ Text *string }
	if err := desktopCore("terminal.read", desktopArgs{"terminal": target, "lines": history}, &r); err != nil {
		return "", err
	}
	if r.Text == nil {
		return "", errors.New("Herdr Core returned no terminal text")
	}
	return *r.Text, nil
}

func (d desktop) rememberCurrent(agent string, pid int) error {
	s, err := d.snapshot()
	if err != nil {
		return err
	}
	id := os.Getenv("HC_TERMINAL_ID")
	t, ok := s.terminals[id]
	if !ok {
		return errors.New("launch terminal disappeared")
	}
	if pid == 0 && t.Foreground != nil {
		pid = t.Foreground.PID
	}
	if pid <= 0 {
		return fmt.Errorf("no foreground process in %s", id)
	}
	labels := map[string]string{desktopAgent: agent, desktopPID: strconv.Itoa(pid)}
	if err := desktopCore("terminal.label", desktopArgs{"terminal": id, "labels": labels}, nil); err != nil {
		return err
	}
	if loc, ok := s.shown[id]; ok {
		s.add(loc, agent)
		_, err = RememberLocations(s.Inventory)
	}
	return err
}

// Core may prefix the command argv. Match only the dedicated launcher, not
// an interactive shell in which someone happens to be running the picker.
func desktopMenuVerb(argv []string, exe string) string {
	if exe != "" && len(argv) >= 4 {
		tail := argv[len(argv)-4:]
		if slices.Equal(tail[:3], []string{exe, "bindings", "desktop"}) && (tail[3] == "pick" || tail[3] == "new") {
			return tail[3]
		}
	}
	return ""
}

func desktopMenuPane(exe, menu string) (string, error) {
	id := os.Getenv("HC_TERMINAL_ID")
	if !desktopAddress(id) {
		return "", errors.New("no Desktop terminal for binding menu")
	}
	var terminal desktopTerminal
	if err := desktopCore("terminal.get", desktopArgs{"terminal": id}, &terminal); err != nil {
		return "", err
	}
	if terminal.Address != id || menu == "" || desktopMenuVerb(terminal.Argv, exe) != menu {
		return "", errors.New("this command requires a dedicated AgentSwitch menu pane")
	}
	var layout desktopLayout
	if err := desktopApp(&layout, "ls"); err != nil {
		return "", err
	}
	for _, space := range layout.Spaces {
		if space.Machine != "" || space.ID != terminal.Labels["herdr.space"] {
			continue
		}
		for _, tab := range space.Tabs {
			if tab.ID != terminal.Labels["herdr.tab"] {
				continue
			}
			for _, pane := range tab.Terminals {
				if pane.Terminal == id && pane.Pane != "" {
					return pane.Pane, nil
				}
			}
		}
	}
	return "", errors.New("AgentSwitch binding menu is no longer in its Desktop pane")
}

type desktopFocus struct {
	Space, Tab string
	Pane       string `json:"focused_pane"`
}

func desktopFocused() (desktopFocus, error) {
	var state desktopFocus
	err := desktopApp(&state, "status")
	return state, err
}

func RunDesktopPicker(exe, verb string) error {
	pane, err := desktopMenuPane(exe, verb)
	if err != nil {
		return err
	}
	origin, err := desktopFocused()
	if err != nil {
		return err
	}
	source := ""
	if origin.Pane != "" && origin.Pane != pane {
		source = origin.Space + ":" + origin.Tab + ":" + origin.Pane
	}
	if origin.Pane != pane {
		if err := desktopAction("pane.focus", desktopArgs{"pane": pane}, nil); err != nil {
			return err
		}
	}
	child := exec.Command(exe, verb)
	child.Env = append(os.Environ(), "AX_DESKTOP_ORIGIN="+os.Getenv("HC_TERMINAL_ID")+":"+source)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	runErr := child.Run()
	var focusErr error
	if origin.Pane != "" && origin.Pane != pane {
		var current desktopFocus
		current, focusErr = desktopFocused()
		if focusErr == nil && current.Pane == pane {
			focusErr = desktopAction("pane.focus", desktopArgs{"pane": origin.Pane}, nil)
		}
	}
	closeErr := desktopAction("pane.close", desktopArgs{"pane": pane}, nil)
	return errors.Join(runErr, focusErr, closeErr)
}
