package mux

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
)

type herdr struct{ socket string }
type herdrParams = map[string]any

func currentHerdr() herdr { return herdr{socket: os.Getenv("HERDR_SOCKET_PATH")} }
func (h herdr) Active() bool {
	return runtime.GOOS != "windows" && h.socket != "" && cmp.Or(os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_ACTIVE_PANE_ID")) != ""
}
func (herdr) HasWindows() bool { return true }
func (h herdr) scope() string  { return "herdr:" + h.socket }

func (h herdr) call(method string, params herdrParams, result any) error {
	// Active still gates automatic discovery. For an explicit socket, let
	// net.DialTimeout determine AF_UNIX support (including modern Windows).
	if h.socket == "" {
		return fmt.Errorf("Herdr socket is unavailable; run ax in a Herdr TUI pane")
	}
	conn, err := net.DialTimeout("unix", h.socket, 2*time.Second)
	if err != nil {
		return fmt.Errorf("Herdr %s: %w", method, err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return err
	}
	if params == nil {
		params = herdrParams{}
	}
	if err := json.NewEncoder(conn).Encode(herdrParams{"id": "ax", "method": method, "params": params}); err != nil {
		return fmt.Errorf("Herdr %s: %w", method, err)
	}
	var response struct {
		ID     string
		Result json.RawMessage
		Error  *struct{ Code, Message string }
	}
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		return fmt.Errorf("Herdr %s: %w", method, err)
	}
	if response.Error != nil {
		return fmt.Errorf("Herdr %s: %s (%s)", method, response.Error.Message, response.Error.Code)
	}
	if response.ID != "ax" || len(response.Result) == 0 || string(response.Result) == "null" {
		return fmt.Errorf("Herdr %s: invalid response", method)
	}
	if result != nil {
		if err := json.Unmarshal(response.Result, result); err != nil {
			return fmt.Errorf("Herdr %s: %w", method, err)
		}
	}
	return nil
}

type herdrWorkspace struct {
	ID    string `json:"workspace_id"`
	Label string
}
type herdrTab struct {
	ID        string `json:"tab_id"`
	Workspace string `json:"workspace_id"`
	Label     string
	Number    int
}
type herdrPane struct {
	ID            string `json:"pane_id"`
	Workspace     string `json:"workspace_id"`
	Tab           string `json:"tab_id"`
	Cwd           string
	Agent         string
	AgentStatus   string                        `json:"agent_status"`
	ForegroundCwd string                        `json:"foreground_cwd"`
	AgentSession  *struct{ Kind, Value string } `json:"agent_session"`
	Tokens        map[string]string
}
type herdrSnapshot struct {
	Workspaces []herdrWorkspace
	Tabs       []herdrTab
	Panes      []herdrPane
	Layouts    []struct {
		Workspace string `json:"workspace_id"`
		Tab       string `json:"tab_id"`
		Focused   string `json:"focused_pane_id"`
	}
	FocusedWorkspace string `json:"focused_workspace_id"`
}

func (h herdr) snapshot() (herdrSnapshot, error) {
	var out struct{ Snapshot herdrSnapshot }
	err := h.call("session.snapshot", nil, &out)
	return out.Snapshot, err
}

func (h herdr) locationPane(dst Location) (herdrPane, error) {
	s, err := h.snapshot()
	if err != nil {
		return herdrPane{}, err
	}
	if dst.Instance == h.socket {
		for _, layout := range s.Layouts {
			if layout.Workspace == dst.SessionID && layout.Tab == dst.WindowID {
				for _, p := range s.Panes {
					if p.ID == layout.Focused && p.Tab == dst.WindowID && p.Workspace == dst.SessionID {
						return p, nil
					}
				}
			}
		}
	}
	return herdrPane{}, fmt.Errorf("Herdr tab no longer has a focused pane")
}

func (h herdr) FocusLocation(dst Location) (string, error) {
	p, err := h.locationPane(dst)
	if err != nil {
		return "", err
	}
	return p.ID, h.Focus(p.ID)
}

// StagePane launches command directly without a waiting shell wrapper and
// without stealing focus from the picker.
func (h herdr) StagePane(dst Location, command string) error {
	p, err := h.locationPane(dst)
	if err != nil {
		return err
	}
	dir := cmp.Or(p.ForegroundCwd, p.Cwd)
	_, err = h.placeAgentOpts(dst, AgentPlacement{Command: command, Dir: dir}, false, true)
	return err
}

func (h herdr) NewPane(dst Location, command string) error {
	p, err := h.locationPane(dst)
	if err != nil {
		return err
	}
	dir := cmp.Or(p.ForegroundCwd, p.Cwd)
	if command != "" {
		_, err := h.placeAgent(dst, AgentPlacement{Command: command, Dir: dir}, true)
		return err
	}
	args := herdrParams{"target_pane_id": p.ID, "direction": "right", "focus": true}
	if dir != "" {
		args["cwd"] = dir
	}
	return h.call("pane.split", args, nil)
}

func (h herdr) locations(s herdrSnapshot) Inventory {
	inv := Inventory{Scope: h.scope(), Windows: map[string]LocationRecord{}}
	for _, w := range s.Workspaces {
		inv.add(Location{Instance: h.socket, SessionID: w.ID, Session: w.Label}, "")
	}
	for _, tab := range s.Tabs {
		parent := Location{Instance: h.socket, SessionID: tab.Workspace}
		if r, ok := inv.Windows[parent.Key()]; ok {
			loc := r.Location
			loc.WindowID, loc.Window = tab.ID, cmp.Or(tab.Label, strconv.Itoa(tab.Number))
			inv.add(loc, "")
		}
	}
	return inv
}

func (h herdr) Inventory() (Inventory, error) {
	return h.inventory(false)
}

func (h herdr) inventory(strictProcessInfo bool) (Inventory, error) {
	snap, err := h.snapshot()
	if err != nil {
		return h.locations(snap), err
	}
	return h.inventoryFromSnapshotOpts(snap, strictProcessInfo)
}

func (h herdr) inventoryFromSnapshot(snap herdrSnapshot) (Inventory, error) {
	return h.inventoryFromSnapshotOpts(snap, false)
}

func (h herdr) inventoryFromSnapshotOpts(snap herdrSnapshot, strictProcessInfo bool) (Inventory, error) {
	inv, _, _, _, err := h.inventoryFromSnapshotTargetLast(snap, "", strictProcessInfo)
	return inv, err
}

func (h herdr) inventoryFromSnapshotTargetLast(snap herdrSnapshot, targetPaneID string, strictProcessInfo bool) (Inventory, string, map[string]Pane, config.Config, error) {
	inv, lastAttempted, rawByID, cfg, _, _, _, err := h.inventoryFromSnapshotTargetLastDetail(snap, targetPaneID, strictProcessInfo)
	return inv, lastAttempted, rawByID, cfg, err
}

func (h herdr) inventoryFromSnapshotTargetLastDetail(snap herdrSnapshot, targetPaneID string, strictProcessInfo bool) (Inventory, string, map[string]Pane, config.Config, []config.Host, herdrPane, error, error) {
	inv := h.locations(snap)
	var panes []Pane
	rawByID := map[string]Pane{}
	var targetRaw herdrPane
	var targetErr error
	cfg, err := config.Load()
	if err != nil {
		return inv, "", rawByID, cfg, nil, targetRaw, err, err
	}
	names := cfg.HarnessNames()
	hosts := hostreg.Merge(cfg.Hosts)
	running := live.Snapshot()
	ordered := make([]herdrPane, 0, len(snap.Panes))
	var targetPane *herdrPane
	for i := range snap.Panes {
		if targetPaneID != "" && snap.Panes[i].ID == targetPaneID {
			cp := snap.Panes[i]
			targetPane = &cp
			continue
		}
		ordered = append(ordered, snap.Panes[i])
	}
	if targetPane != nil {
		ordered = append(ordered, *targetPane)
	}
	var inspectErr error
	lastAttempted := ""
	for i, p := range ordered {
		if strictProcessInfo && targetPaneID != "" && p.ID == targetPaneID && i > 0 {
			freshSnap, sErr := h.snapshot()
			if sErr != nil {
				err := fmt.Errorf("refresh Herdr snapshot for pane %s: %w", p.ID, sErr)
				inspectErr = errors.Join(inspectErr, err)
				targetErr = errors.Join(targetErr, err)
				continue
			}
			found := false
			for _, fp := range freshSnap.Panes {
				if fp.ID == targetPaneID {
					p = fp
					found = true
					break
				}
			}
			if !found {
				targetErr = fmt.Errorf("Herdr source pane %s no longer exists", targetPaneID)
				continue
			}
			freshInv := h.locations(freshSnap)
			freshLoc := Location{Instance: h.socket, SessionID: p.Workspace, WindowID: p.Tab}
			if freshRec, ok := freshInv.Windows[freshLoc.Key()]; ok {
				inv.Windows[freshLoc.Key()] = freshRec
			}
			running = live.Snapshot()
		}
		if targetPaneID != "" && p.ID == targetPaneID {
			targetRaw = p
		}
		loc := Location{Instance: h.socket, SessionID: p.Workspace, WindowID: p.Tab}
		record, ok := inv.Windows[loc.Key()]
		if !ok {
			if targetPaneID != "" && p.ID == targetPaneID {
				targetErr = fmt.Errorf("Herdr destination disappeared for pane %s", p.ID)
			}
			continue
		}
		lastAttempted = p.ID
		pane, err := h.inspect(p, names, hosts, running, strictProcessInfo)
		if err != nil {
			iErr := fmt.Errorf("inspect Herdr pane %s: %w", p.ID, err)
			inspectErr = errors.Join(inspectErr, iErr)
			if targetPaneID != "" && p.ID == targetPaneID {
				targetErr = errors.Join(targetErr, iErr)
			}
			continue
		}
		pane.Location = record.Location
		if pane.ID == cmp.Or(os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_ACTIVE_PANE_ID")) {
			inv.Origin, inv.OriginPane = pane.Location, pane.ID
		}
		addUnv := func(id string) {
			if id == "" {
				return
			}
			if inv.unverifiedTags == nil {
				inv.unverifiedTags = map[string]bool{}
			}
			inv.unverifiedTags[id] = true
			pane.markUnverified(id)
		}
		if pane.unverifiedStart || (pane.PID > 0 && strings.TrimSpace(pane.Start) == "") {
			if pane.unverifiedStart {
				for _, cand := range herdrFlattenedUnverifiedCandidates(pane.Start, names, cfg.Harnesses) {
					addUnv(cand)
				}
			}
			if pane.Harness(names) != "" || interpreter(pane.Cmd) || semverBinaryName(normalizeExecBase(pane.Cmd)) {
				addUnv(herdrReportedID(p))
				addUnv(herdrSession(p.Tokens))
			}
		}
		if rawTag := herdrSession(p.Tokens); strings.Contains(rawTag, "/") {
			if matched, unv := herdrPaneMatchesRemoteTransportStatus(pane, rawTag, rawTag, hosts); !matched && unv {
				addUnv(rawTag)
			} else if pane.Shell() && isStartingRestoreWrapper(pane, rawTag) && sessionEndpointIsLegacyRelativeHosts(hosts, rawTag, pane.Endpoint) {
				addUnv(rawTag)
			} else if !matched && paneLooksLikeForeignRemoteAttach(pane, rawTag, hosts) {
				pane.foreignTag = rawTag
			}
		}
		if pane.PID > 0 {
			if launch, _, fresh := live.PiRouteStatus(pane.PID); launch != "" && !fresh {
				inv.unverifiedPi = true
				pane.paneUnverifiedPi = true
			}
		}
		rawByID[pane.ID] = pane
		panes = append(panes, pane)
	}
	inv.Finalize(panes, names, cfg.Harnesses)
	inv.Complete = inspectErr == nil
	return inv, lastAttempted, rawByID, cfg, hosts, targetRaw, targetErr, inspectErr
}

func hasEnabledHarnessAdapter(cfg config.Config) bool {
	for _, a := range cfg.Adapters {
		if a.IsEnabled() && a.Kind == "harness" {
			return true
		}
	}
	return false
}

func anyPaneNeedsOpenFDs(panes []Pane, harnesses []config.Harness) bool {
	for _, p := range panes {
		if p.PID <= 0 {
			continue
		}
		if p.Cmd == "agy" || isCodexPaneForConfig(p, nil, harnesses) {
			return true
		}
	}
	return false
}

func (h herdr) reverifyTargetUnchanged(finalized, origRaw Pane, names map[string]bool, harnesses []config.Harness, hosts []config.Host) error {
	freshSnap, err := h.snapshot()
	if err != nil {
		return err
	}
	var freshRaw herdrPane
	found := false
	for _, fp := range freshSnap.Panes {
		if fp.ID == finalized.ID {
			freshRaw = fp
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("Herdr pane %q disappeared before input delivery", finalized.ID)
	}
	freshPane, err := h.inspect(freshRaw, names, hosts, live.Snapshot(), true)
	if err != nil {
		return err
	}
	if freshPane.PID <= 0 || freshPane.Shell() ||
		freshPane.PID != origRaw.PID ||
		freshPane.Cmd != origRaw.Cmd ||
		freshPane.Start != origRaw.Start ||
		freshPane.Tag != origRaw.Tag ||
		freshPane.Agent != origRaw.Agent ||
		freshPane.Endpoint != origRaw.Endpoint {
		return fmt.Errorf("Herdr pane %q changed before input delivery", finalized.ID)
	}
	if isOpenCodePaneForConfig(freshPane, names, harnesses) {
		if routeID, observed := live.OpenCodeRoute(freshPane.PID); observed && routeID != finalized.SessionID {
			return fmt.Errorf("Herdr pane %q changed OpenCode session before input delivery", finalized.ID)
		}
	}
	if freshPane.Agent == "claude" || freshPane.Cmd == "claude" || semverBinaryName(normalizeExecBase(freshPane.Cmd)) {
		birth := live.ProcessStartedAt(freshPane.PID)
		for _, hc := range harnesses {
			if hc.Format == "claude" {
				if id := live.ClaudeSession(hc, freshPane.PID, birth); id != "" && id != finalized.SessionID {
					return fmt.Errorf("Herdr pane %q changed Claude session before input delivery", finalized.ID)
				}
			}
		}
	}
	if freshPane.Agent == "pi" {
		if launch, active := live.PiRoute(freshPane.PID); launch != "" && active != finalized.SessionID {
			return fmt.Errorf("Herdr pane %q changed Pi session before input delivery", finalized.ID)
		}
	}
	if freshPane.Agent == "grok" || live.IsGrokBinary(freshPane.Cmd) {
		if id := live.ReadGrokOwners(harnesses).SessionFor(freshPane.PID, live.ProcessStartedAt(freshPane.PID).UnixMicro()); id != "" && id != finalized.SessionID {
			return fmt.Errorf("Herdr pane %q changed Grok session before input delivery", finalized.ID)
		}
	}
	if isCodexPaneForConfig(freshPane, names, harnesses) {
		codexID := ""
		for _, hc := range harnesses {
			if hc.Format == "codex" {
				if id := live.CodexOwnedSession(hc, freshPane.PID); id != "" {
					codexID = id
					break
				}
			}
		}
		if finalized.SessionVerified && codexID != finalized.SessionID {
			return fmt.Errorf("Herdr pane %q changed Codex session before input delivery", finalized.ID)
		}
		if codexID != "" && codexID != finalized.SessionID {
			return fmt.Errorf("Herdr pane %q changed Codex session before input delivery", finalized.ID)
		}
	}
	if (freshPane.Agent == "agy" || freshPane.Cmd == "agy") && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
		if id := live.AntigravitySession(harnesses, freshPane.PID); id != finalized.SessionID {
			return fmt.Errorf("Herdr pane %q changed Antigravity session before input delivery", finalized.ID)
		}
	}
	return nil
}

type herdrProcessInfo struct {
	Shell     int `json:"shell_pid"`
	TTY       string
	Processes []struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	} `json:"foreground_processes"`
}

func (h herdr) processInfo(id string) (herdrProcessInfo, error) {
	var out struct {
		Info herdrProcessInfo `json:"process_info"`
	}
	err := h.call("pane.process_info", herdrParams{"pane_id": id}, &out)
	return out.Info, err
}

func (h herdr) caller(snap herdrSnapshot) herdrPane {
	inherited := cmp.Or(os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_ACTIVE_PANE_ID"))
	for _, pane := range snap.Panes {
		if pane.ID == inherited {
			return pane
		}
	}
	var devices []os.FileInfo
	for _, f := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			devices = append(devices, info)
		}
	}
	if len(devices) == 0 {
		return herdrPane{}
	}
	for _, pane := range snap.Panes {
		proc, err := h.processInfo(pane.ID)
		if err != nil || proc.TTY == "" {
			continue
		}
		info, err := os.Stat(proc.TTY)
		if err != nil {
			continue
		}
		for _, device := range devices {
			if os.SameFile(info, device) {
				return pane
			}
		}
	}
	return herdrPane{}
}

func (h herdr) currentPane() string {
	snap, err := h.snapshot()
	if err != nil {
		return ""
	}
	return h.caller(snap).ID
}

func (h herdr) inspect(p herdrPane, names map[string]bool, hosts []config.Host, running map[string]live.Entry, strictProcessInfo bool) (Pane, error) {
	info, err := h.processInfo(p.ID)
	if err != nil && (strictProcessInfo || p.Agent == "") {
		return Pane{}, err
	}
	return herdrInventoryPaneOpts(p, info, names, hosts, running, strictProcessInfo), nil
}

func semverBinaryName(name string) bool {
	parts := strings.Split(name, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	for _, part := range parts {
		if !isDigits(part) {
			return false
		}
	}
	return true
}

func herdrCmdMatchesAgent(pane Pane, reportedAgent string, names map[string]bool) bool {
	if reportedAgent == "" {
		return false
	}
	base := filepath.Base(pane.Cmd)
	if base == "" || base == "." {
		return false
	}
	if strings.EqualFold(base, reportedAgent) {
		return true
	}
	if strings.EqualFold(reportedAgent, "grok") && names["grok"] && live.IsGrokBinary(base) {
		return true
	}
	if strings.EqualFold(reportedAgent, "muse") && (base == "muse" || museBinary.MatchString(base)) {
		return true
	}
	if strings.EqualFold(reportedAgent, "claude") && semverBinaryName(base) {
		if pane.PID > 0 {
			if argv := processArgvFn(pane.PID); len(argv) > 0 && isClaudeVersionedPath(argv[0]) {
				return true
			}
			if cfg, err := config.Load(); err == nil {
				birth := live.ProcessStartedAt(pane.PID)
				for _, h := range cfg.Harnesses {
					if h.Format == "claude" && live.ClaudeSession(h, pane.PID, birth) != "" {
						return true
					}
				}
			}
		}
		if cmds, err := shell.Commands(pane.Start); err == nil && len(cmds) > 0 {
			args := unwrapEnvFields(cmds[len(cmds)-1])
			if len(args) > 0 && isClaudeVersionedPath(args[0]) {
				return true
			}
		}
		return false
	}
	if interpreter(base) {
		noAgent := pane
		noAgent.Agent = ""
		if h := noAgent.Harness(names); h != "" {
			return strings.EqualFold(h, reportedAgent)
		}
		if strings.TrimSpace(pane.Start) == "" {
			return true
		}
	}
	return false
}

func quoteShellArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = shell.QuotePosix(a)
	}
	return strings.Join(quoted, " ")
}

func herdrVerifiedProcessArgv(pane Pane, procArgv []string) []string {
	if len(procArgv) > 0 {
		return procArgv
	}
	if pane.PID <= 0 {
		return nil
	}
	realArgv := processArgvFn(pane.PID)
	if len(realArgv) == 0 {
		return nil
	}
	if pane.Cmd != "" {
		if filepath.Base(realArgv[0]) == filepath.Base(pane.Cmd) {
			return realArgv
		}
		if interpreter(filepath.Base(realArgv[0])) && len(realArgv) > 1 {
			if script, ok := interpreterScriptArg(filepath.Base(realArgv[0]), realArgv[1:]); ok && filepath.Base(script) == filepath.Base(pane.Cmd) {
				return realArgv
			}
		}
		return nil
	}
	if pane.Start != "" && strings.TrimSpace(strings.Join(realArgv, " ")) == strings.TrimSpace(pane.Start) {
		return realArgv
	}
	return nil
}

func herdrFlattenedUnverifiedCandidates(start string, names map[string]bool, harnesses []config.Harness) []string {
	var out []string
	if cand := sessionIDFromFlattenedPSForConfig(start, names, harnesses); cand != "" {
		out = append(out, cand)
	}
	trimmed := strings.TrimSpace(start)
	fields := unwrapEnvFields(strings.Fields(trimmed))
	if len(fields) == 0 {
		return out
	}
	cxMatcher := buildFormatHarnessMatcher(harnesses, "codex")
	addResumeCands := func(toks []string) {
		for i := 0; i < len(toks)-1; i++ {
			if toks[i] == "--" {
				break
			}
			if toks[i] == "resume" {
				val := sessionArgumentID(toks[i+1])
				if val != "" && !strings.HasPrefix(val, "-") && !slices.Contains(out, val) {
					out = append(out, val)
				}
			}
		}
	}
	argStart := 1
	interp := interpreter(filepath.Base(fields[0]))
	if interp && len(fields) > 1 {
		if _, idx := interpreterScriptArgIndex(filepath.Base(fields[0]), fields[1:]); idx >= 0 {
			argStart = idx + 2
		}
	}
	if argStart < len(fields) && strings.HasPrefix(fields[argStart], "-") {
		for _, cand := range scanUnmatchedSpacedCandidateIDs(strings.Join(fields[argStart:], " ")) {
			if !slices.Contains(out, cand) {
				out = append(out, cand)
			}
		}
		base := normalizeExecBase(fields[0])
		isCodex := base == "codex" || cxMatcher.execs[base]
		if !isCodex && argStart >= 2 {
			scriptTok := fields[argStart-1]
			isCodex = cxMatcher.scriptPaths[filepath.Clean(scriptTok)] || cxMatcher.scriptBases[filepath.Base(scriptTok)]
		}
		if isCodex {
			addResumeCands(fields[argStart:])
		}
	}
	if interp {
		if hName, _, tail, ambig := matchFlattenedInterpreterScript(trimmed, filepath.Base(fields[0]), fields, harnesses); !ambig && hName != "" {
			tailFields := strings.Fields(tail)
			if len(tailFields) > 0 && strings.HasPrefix(tailFields[0], "-") {
				for _, cand := range scanUnmatchedSpacedCandidateIDs(tail) {
					if !slices.Contains(out, cand) {
						out = append(out, cand)
					}
				}
				if cxMatcher.names[hName] || hName == "codex" {
					addResumeCands(tailFields)
				}
			}
		}
	}
	return out
}

func herdrPaneCmdSessionID(pane Pane, procArgv []string, names map[string]bool, harnesses []config.Harness) string {
	if exactArgv := herdrVerifiedProcessArgv(pane, procArgv); len(exactArgv) > 0 {
		if sid := sessionIDFromArgvForConfig(exactArgv, names, harnesses); sid != "" {
			return sid
		}
		if pane.PID > 0 && semverBinaryName(normalizeExecBase(exactArgv[0])) && herdrCmdMatchesAgent(pane, "claude", names) {
			if sid, ok := sessionIDFromFlagArgsForConfig("claude", false, exactArgv[1:], harnesses, false); ok && sid != "" {
				return sid
			}
		}
		return ""
	}
	if pane.unverifiedStart {
		return ""
	}
	if sid := sessionIDFromCmdForConfig(pane.Start, names, harnesses); sid != "" {
		return sid
	}
	if pane.PID > 0 && semverBinaryName(normalizeExecBase(pane.Cmd)) && herdrCmdMatchesAgent(pane, "claude", names) {
		if cmds, err := shell.Commands(pane.Start); err == nil && len(cmds) > 0 {
			args := unwrapEnvFields(cmds[len(cmds)-1])
			if len(args) > 1 && semverBinaryName(normalizeExecBase(args[0])) {
				if sid, ok := sessionIDFromFlagArgsForConfig("claude", false, args[1:], harnesses, false); ok && sid != "" {
					return sid
				}
			}
		}
	}
	return ""
}

func flattenedRemoteTransportMatches(rawStart string, wantFields []string, h config.Host, remoteID string) bool {
	return flattenedRemoteTransportMatchesWithArgv0(rawStart, wantFields, h, remoteID, "")
}

func flattenedRemoteTransportMatchesWithArgv0(rawStart string, wantFields []string, h config.Host, remoteID, argv0Override string) bool {
	trimmed := strings.TrimSpace(rawStart)
	if trimmed == "" || len(wantFields) == 0 {
		return false
	}
	wantHead := cmp.Or(argv0Override, wantFields[0])
	var rest string
	if strings.ContainsAny(wantHead, " \t") {
		if trimmed != wantHead {
			tail, ok := strings.CutPrefix(trimmed, wantHead+" ")
			if !ok {
				return false
			}
			rest = strings.TrimSpace(tail)
		}
	} else {
		var firstTok string
		firstTok, rest, _ = strings.Cut(trimmed, " ")
		if argv0Override != "" {
			if firstTok != argv0Override {
				return false
			}
		} else if !transportExecMatches(wantFields[0], firstTok, true) {
			return false
		}
	}
	checkWords := func(tailWords []string) bool {
		wantRest := strings.Join(append(slices.Clone(wantFields[1:]), tailWords...), " ")
		if wantRest == "" {
			return strings.TrimSpace(rest) == ""
		}
		if rest == wantRest {
			return true
		}
		if strings.HasPrefix(rest, wantRest+" ") {
			return isValidFlattenedRemoteAttachTail(rest[len(wantRest)+1:])
		}
		return false
	}
	if checkWords(h.AXWords("attach", remoteID)) {
		return true
	}
	plainWords := []string{cmp.Or(h.Ax, "ax"), "attach", remoteID}
	return checkWords(plainWords)
}

func herdrPaneMatchesRemoteTransportStatus(pane Pane, rawTag, agent string, hosts []config.Host) (matched bool, unverified bool) {
	hostName, remoteID, isRem := strings.Cut(agent, "/")
	if !isRem || hostName == "" || remoteID == "" {
		return false, false
	}
	for _, h := range hosts {
		if h.Name != hostName {
			continue
		}
		fields, _, err := h.TransportFields(true)
		if err != nil || len(fields) == 0 {
			return false, false
		}
		expanded, usedEnv, splitOK := expandEnvSplitStringWithMeta(fields)
		if !splitOK {
			wantEP := RemoteEndpointTag(h)
			epTagMatched := pane.Endpoint != "" && RemoteEndpointTagMatches(h, pane.Endpoint, cmp.Or(pane.fgCwd, pane.Cwd))
			if !pane.Shell() && pane.PID > 0 && rawTag == agent && (pane.Endpoint == "" || epTagMatched || wantEP == "") {
				return false, true
			}
			return false, false
		}
		execFields := unwrapEnvFieldsExpanded(expanded)
		if len(execFields) == 0 {
			return false, false
		}
		argv0 := envArgv0Override(fields)
		wantBin := strings.TrimSuffix(strings.ToLower(filepath.Base(execFields[0])), ".exe")
		gotBin := strings.TrimSuffix(strings.ToLower(filepath.Base(pane.Cmd)), ".exe")
		if gotBin != wantBin && (argv0 == "" || gotBin != strings.TrimSuffix(strings.ToLower(filepath.Base(argv0)), ".exe")) {
			return false, false
		}
		wantEP := RemoteEndpointTag(h)
		relEnv := transportHasRelativeEnv(fields, execFields)
		relArg := transportHasRelativeArg(execFields)
		dynEnv := usedEnv
		wdMatch := true
		relWD := ""
		if relEnv || relArg {
			wdMatch = false
			if wd, wdErr := os.Getwd(); wdErr == nil && wd != "" {
				relWD = effectiveTransportWD(fields, execFields, wd)
				if pane.fgCwd != "" && relWD != "" {
					wdMatch = sameCleanDir(pane.fgCwd, relWD)
				}
			}
		}
		epTagMatched := pane.Endpoint != "" && RemoteEndpointTagMatches(h, pane.Endpoint, cmp.Or(pane.fgCwd, pane.Cwd))
		epMatches := epTagMatched && wdMatch
		legacyEP := ""
		if relEnv || relArg {
			legacyEP = legacyRemoteEndpointTag(h)
		}
		epLegacyRel := (relEnv || relArg) && pane.Endpoint != "" && legacyEP != "" && pane.Endpoint == legacyEP && !epTagMatched
		if pane.Endpoint != "" && wantEP != "" && !epTagMatched && !epLegacyRel {
			return false, false
		}
		if pane.PID > 0 && strings.TrimSpace(pane.Start) == "" {
			if rawTag == agent {
				return false, true
			}
			return false, false
		}
		wrappedEnv := hasEnvWrapper(fields)
		if pane.unverifiedStart {
			if strings.Contains(pane.Start, restoreWrapperMarker(agent)) {
				return false, true
			}
			if startMatchesFullTransportInDir(pane.Start, fields, h, remoteID, relWD, true) ||
				(wrappedEnv && startMatchesFullTransportWithArgv0(pane.Start, execFields, h, remoteID, relWD, argv0, true)) ||
				flattenedRemoteTransportMatches(pane.Start, fields, h, remoteID) ||
				(wrappedEnv && flattenedRemoteTransportMatchesWithArgv0(pane.Start, execFields, h, remoteID, argv0)) {
				return false, true
			}
			return false, false
		}
		if wrappedEnv || relEnv || relArg || dynEnv {
			if epMatches {
				if argv0 != "" {
					if strings.Contains(pane.Start, restoreWrapperMarker(agent)) {
						return true, false
					}
					if startMatchesFullTransportWithArgv0(pane.Start, execFields, h, remoteID, relWD, argv0, true) {
						return verifyArgv0ExeMatch(pane.PID, execFields[0], relWD, fields)
					}
					return false, false
				}
				return startMatchesFullTransportInDir(pane.Start, execFields, h, remoteID, relWD, true) || strings.Contains(pane.Start, restoreWrapperMarker(agent)), false
			}
			if pane.Endpoint == "" || epLegacyRel || (epTagMatched && !wdMatch) {
				if !relEnv && !relArg && !dynEnv && startMatchesFullTransportInDir(pane.Start, fields, h, remoteID, relWD, false) {
					return true, false
				}
				if !relEnv && !relArg && !dynEnv && startHasDifferentEnvTransport(pane.Start, fields, execFields, h, remoteID) {
					return false, false
				}
				if argv0 != "" {
					if startMatchesFullTransportInDir(pane.Start, fields, h, remoteID, relWD, true) || strings.Contains(pane.Start, restoreWrapperMarker(agent)) {
						return false, true
					}
					if startMatchesFullTransportWithArgv0(pane.Start, execFields, h, remoteID, relWD, argv0, true) {
						okExe, unvExe := verifyArgv0ExeMatch(pane.PID, execFields[0], relWD, fields)
						if okExe || unvExe {
							return false, true
						}
						return false, false
					}
					return false, false
				}
				if startMatchesFullTransportInDir(pane.Start, fields, h, remoteID, relWD, true) || startMatchesFullTransportInDir(pane.Start, execFields, h, remoteID, relWD, true) || strings.Contains(pane.Start, restoreWrapperMarker(agent)) {
					return false, true
				}
			}
			return false, false
		}
		return startMatchesFullTransportInDir(pane.Start, fields, h, remoteID, relWD, false) || strings.Contains(pane.Start, restoreWrapperMarker(agent)), false
	}
	return false, false
}

func herdrPaneMatchesRemoteTransport(pane Pane, agent string, hosts []config.Host) bool {
	matched, _ := herdrPaneMatchesRemoteTransportStatus(pane, agent, agent, hosts)
	return matched
}

func herdrEndpointForAgent(agent string, hosts []config.Host) string {
	hostName, remoteID, isRem := strings.Cut(agent, "/")
	if !isRem || hostName == "" || remoteID == "" {
		return ""
	}
	for _, h := range hosts {
		if h.Name == hostName {
			return RemoteEndpointTag(h)
		}
	}
	return ""
}

func herdrInventoryPane(p herdrPane, info herdrProcessInfo, names map[string]bool, hosts []config.Host, running map[string]live.Entry) Pane {
	return herdrInventoryPaneOpts(p, info, names, hosts, running, false)
}

func herdrInventoryPaneOpts(p herdrPane, info herdrProcessInfo, names map[string]bool, hosts []config.Host, running map[string]live.Entry, strictProcessInfo bool) Pane {
	pane := Pane{
		Agent:       p.Agent,
		AgentStatus: p.AgentStatus,
		ID:          p.ID,
		Window:      p.Tab,
		Locator:     p.ID,
		Cwd:         cmp.Or(p.ForegroundCwd, p.Cwd),
		Endpoint:    strings.TrimSpace(p.Tokens["ax_endpoint"]),
	}
	var procArgv []string
	for _, proc := range info.Processes {
		name := strings.TrimPrefix(filepath.Base(proc.Name), "-")
		if len(proc.Argv) > 0 && names[filepath.Base(proc.Argv[0])] {
			name = filepath.Base(proc.Argv[0])
		}
		if pane.PID != 0 && !names[name] && (names[pane.Cmd] || proc.PID == info.Shell) {
			continue
		}
		start := proc.Cmdline
		if start == "" && len(proc.Argv) > 0 {
			start = quoteShellArgv(proc.Argv)
		}
		pane.PID, pane.Cmd, pane.Start = proc.PID, name, start
		pane.fgCwd = strings.TrimSpace(proc.Cwd)
		pane.Cwd = cmp.Or(proc.Cwd, pane.Cwd)
		procArgv = proc.Argv
	}
	if exactArgv := herdrVerifiedProcessArgv(pane, procArgv); len(exactArgv) > 0 {
		pane.Start = quoteShellArgv(exactArgv)
		procArgv = exactArgv
	} else if strings.TrimSpace(pane.Start) != "" {
		pane.unverifiedStart = true
	}
	if strictProcessInfo && pane.PID <= 0 {
		pane.Agent, pane.AgentStatus = "", ""
		return pane
	}
	tag := herdrSession(p.Tokens)
	if pane.Shell() {
		pane.Agent, pane.AgentStatus = "", ""
		wantEP := herdrEndpointForAgent(tag, hosts)
		if tag != "" && strings.ToLower(strings.TrimSpace(pane.Cmd)) == "sh" && strings.Contains(pane.Start, restoreWrapperMarker(tag)) && (wantEP == "" || pane.Endpoint == "" || pane.Endpoint == wantEP || sessionEndpointMatchesHosts(hosts, tag, pane.Endpoint, cmp.Or(pane.fgCwd, pane.Cwd))) {
			pane.Tag = tag
		}
		return pane
	}
	agentMismatch := pane.PID > 0 && pane.Agent != "" && !herdrCmdMatchesAgent(pane, p.Agent, names)
	if agentMismatch {
		pane.Agent, pane.AgentStatus = "", ""
	}
	if hostName, remoteID, isRem := strings.Cut(tag, "/"); isRem && hostName != "" && remoteID != "" {
		if pane.PID > 0 && herdrPaneMatchesRemoteTransport(pane, tag, hosts) {
			pane.Tag = tag
			pane.SessionID = tag
		}
		return pane
	}
	cmdID := herdrPaneCmdSessionID(pane, procArgv, names, nil)
	if cmdID != "" && !isOpenCodePane(pane, names) && pane.Agent != "grok" {
		pane.SessionID = cmdID
	}
	entryMatchesPane := func(entry live.Entry) bool {
		if !live.Running(entry) {
			return false
		}
		if pane.PID == 0 {
			return true
		}
		if pane.PID != entry.PID {
			return false
		}
		if len(procArgv) > 0 {
			return registeredEntryMatchesArgv(entry.Cmd, procArgv)
		}
		if pane.unverifiedStart {
			return registeredEntryMatchesFlattenedArgs(entry.Cmd, pane.Start)
		}
		return false
	}
	if entry, ok := running[tag]; ok && entryMatchesPane(entry) && (cmdID == "" || cmdID == tag) {
		pane.Tag = tag
		if pane.PID == 0 {
			pane.PID, pane.Cmd = entry.PID, cmp.Or(p.Agent, filepath.Base(entry.Cmd))
		}
	}
	if session := herdrReportedID(p); session != "" && !strings.Contains(tag, "/") && pane.Agent != "" && (pane.PID == 0 || pane.Harness(names) != "") {
		if (cmdID == "" || cmdID == session) && (pane.PID == 0 || cmdID == session || (running[session].PID > 0 && entryMatchesPane(running[session]))) {
			pane.Tag = session
			pane.Cmd = cmp.Or(pane.Agent, pane.Cmd)
		}
	}
	if pane.Tag == "" && tag != "" && pane.PID > 0 {
		if cmdID == tag || strings.Contains(pane.Start, restoreWrapperMarker(tag)) {
			pane.Tag = tag
		}
	}
	return pane
}

func herdrReportedID(p herdrPane) string {
	if p.Agent == "" || p.AgentSession == nil {
		return ""
	}
	value := p.AgentSession.Value
	switch p.AgentSession.Kind {
	case "id":
		return value
	case "path":
		if id := sessionArgumentID(value); id != value {
			return id
		}
	}
	return ""
}

func herdrSession(tokens map[string]string) string {
	var encoded strings.Builder
	for i := 0; i < 16; i++ {
		part := tokens["ax_session_"+strconv.Itoa(i)]
		if part == "" {
			break
		}
		encoded.WriteString(part)
		if len(part) < 80 {
			break
		}
	}
	decoded, err := base64.RawURLEncoding.DecodeString(encoded.String())
	if err != nil {
		return ""
	}
	return string(decoded)
}

func (h herdr) tag(pane, session string) error {
	endpoint := ""
	if strings.Contains(session, "/") {
		if cfg, err := config.Load(); err == nil {
			endpoint = remoteEndpointTagForSession(cfg, session)
		}
	}
	return h.tagWithMeta(pane, session, endpoint, "")
}

func (h herdr) tagPreservingEndpoint(pane, session string) error {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(session))
	if len(encoded) > 16*80 {
		return fmt.Errorf("AgentSwitch session identity is too long for Herdr pane metadata")
	}
	tokens := herdrParams{}
	for i := 0; i < 16; i++ {
		key := "ax_session_" + strconv.Itoa(i)
		if encoded == "" {
			tokens[key] = nil
			continue
		}
		size := min(len(encoded), 80)
		tokens[key], encoded = encoded[:size], encoded[size:]
	}
	return h.call("pane.report_metadata", herdrParams{"pane_id": pane, "source": "ax", "tokens": tokens}, nil)
}

func (h herdr) tagWithEndpoint(pane, session, endpoint string) error {
	return h.tagWithMeta(pane, session, endpoint, "")
}

func (h herdr) tagWithMeta(pane, session, endpoint, harnessName string) error {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(session))
	if len(encoded) > 16*80 {
		return fmt.Errorf("AgentSwitch session identity is too long for Herdr pane metadata")
	}
	tokens := herdrParams{}
	for i := 0; i < 16; i++ {
		key := "ax_session_" + strconv.Itoa(i)
		if encoded == "" {
			tokens[key] = nil
			continue
		}
		size := min(len(encoded), 80)
		tokens[key], encoded = encoded[:size], encoded[size:]
	}
	if endpoint != "" {
		tokens["ax_endpoint"] = endpoint
	} else {
		tokens["ax_endpoint"] = nil
	}
	if harnessName != "" {
		tokens["ax_harness"] = harnessName
	} else {
		tokens["ax_harness"] = nil
	}
	return h.call("pane.report_metadata", herdrParams{"pane_id": pane, "source": "ax", "tokens": tokens}, nil)
}

func (h herdr) Panes() []Pane {
	inv, err := h.Inventory()
	if err != nil {
		axlog.Printf("Herdr inventory: %v", err)
	}
	return inv.Panes
}

func (h herdr) Focus(pane string) error {
	return h.call("pane.focus", herdrParams{"pane_id": pane}, nil)
}

func (h herdr) agentPane(id string) (Pane, error) {
	inv, err := h.Inventory()
	if err != nil {
		return Pane{}, err
	}
	p, ok := SessionPane(inv.Panes, id)
	if !ok || p.PID == 0 && p.Tag == "" || p.Shell() {
		return Pane{}, fmt.Errorf("session %q has no verified running Herdr pane", id)
	}
	return p, nil
}

func (h herdr) agentPaneChecked(id, expectedSessionID string, names map[string]bool, verify PaneVerifier) (Pane, error) {
	snap, err := h.snapshot()
	if err != nil {
		return Pane{}, err
	}
	targetPaneID := ""
	for _, hp := range snap.Panes {
		if hp.ID == id {
			targetPaneID = hp.ID
			break
		}
	}
	inv, lastAttempted, rawByID, cfg, err := h.inventoryFromSnapshotTargetLast(snap, targetPaneID, true)
	if err != nil && len(inv.Panes) == 0 {
		return Pane{}, err
	}
	p, ok := SessionPane(inv.Panes, id)
	if !ok || p.PID <= 0 || p.Shell() {
		if err != nil {
			return Pane{}, fmt.Errorf("session %q: cannot verify Herdr foreground process: %w", cmp.Or(expectedSessionID, id), err)
		}
		return Pane{}, fmt.Errorf("session %q has no verified running Herdr pane", cmp.Or(expectedSessionID, id))
	}
	if lastAttempted != p.ID {
		freshSnap, sErr := h.snapshot()
		if sErr != nil {
			return Pane{}, sErr
		}
		inv, _, rawByID, cfg, err = h.inventoryFromSnapshotTargetLast(freshSnap, p.ID, true)
		if err != nil && len(inv.Panes) == 0 {
			return Pane{}, err
		}
		p, ok = SessionPane(inv.Panes, p.ID)
		if !ok || p.PID <= 0 || p.Shell() {
			if err != nil {
				return Pane{}, fmt.Errorf("session %q: cannot verify Herdr foreground process: %w", cmp.Or(expectedSessionID, id), err)
			}
			return Pane{}, fmt.Errorf("session %q has no verified running Herdr pane", cmp.Or(expectedSessionID, id))
		}
	}
	if hasPaneIdentifier() || hasEnabledHarnessAdapter(cfg) || anyPaneNeedsOpenFDs(inv.Panes, cfg.Harnesses) {
		if err := h.reverifyTargetUnchanged(p, rawByID[p.ID], cfg.HarnessNames(), cfg.Harnesses, hostreg.Merge(cfg.Hosts)); err != nil {
			return Pane{}, err
		}
	}
	effectiveExpected := effectiveExpectedSessionID(p, id, expectedSessionID)
	if err := verifyPaneOwner(p, effectiveExpected, names, verify); err != nil {
		return Pane{}, err
	}
	return p, nil
}

func (h herdr) Send(id, text string, enter bool) error {
	return h.SendChecked(id, "", text, enter, nil)
}

func (h herdr) SendVerified(target, expectedSessionID, text string, enter bool) error {
	return h.SendChecked(target, expectedSessionID, text, enter, nil)
}

func (h herdr) SendChecked(id, expectedSessionID, text string, enter bool, verify PaneVerifier) error {
	names := loadHarnessNamesForSend()
	p, err := h.agentPaneChecked(id, expectedSessionID, names, verify)
	if err != nil {
		return err
	}
	if text != "" {
		if err := h.call("pane.send_input", herdrParams{"pane_id": p.ID, "text": text}, nil); err != nil {
			return err
		}
	}
	if enter {
		if text != "" {
			time.Sleep(submitDelay)
			cur, err := h.agentPaneChecked(id, expectedSessionID, names, verify)
			if err != nil {
				return err
			}
			if cur.ID != p.ID || cur.Cmd != p.Cmd || cur.Start != p.Start || cur.SessionID != p.SessionID || (p.PID > 0 && cur.PID != p.PID) {
				return fmt.Errorf("session %q: Herdr pane changed before input delivery", cmp.Or(expectedSessionID, id))
			}
		}
		return h.call("pane.send_keys", herdrParams{"pane_id": p.ID, "keys": []string{"enter"}}, nil)
	}
	return nil
}

func (h herdr) Interrupt(id string) error {
	return h.InterruptChecked(id, "", nil)
}

func (h herdr) InterruptVerified(target, expectedSessionID string) error {
	return h.InterruptChecked(target, expectedSessionID, nil)
}

func (h herdr) InterruptChecked(id, expectedSessionID string, verify PaneVerifier) error {
	names := loadHarnessNamesForSend()
	p, err := h.agentPaneChecked(id, expectedSessionID, names, verify)
	if err != nil {
		return err
	}
	return h.call("pane.send_keys", herdrParams{"pane_id": p.ID, "keys": []string{"ctrl+c"}}, nil)
}

func (h herdr) PaneTail(id string, lines int) string {
	p, err := h.agentPane(id)
	if err != nil {
		return ""
	}
	text, err := h.readText(herdrParams{"pane_id": p.ID, "source": "recent", "lines": lines})
	if err != nil {
		axlog.Printf("Herdr read: %v", err)
		return ""
	}
	return text
}

func (h herdr) ReadScreen(target string) (string, error) {
	return h.readText(herdrParams{"pane_id": target, "source": "visible", "format": "text"})
}

func (h herdr) readText(params herdrParams) (string, error) {
	var out struct{ Read struct{ Text *string } }
	if err := h.call("pane.read", params, &out); err != nil {
		return "", err
	}
	if out.Read.Text == nil {
		return "", fmt.Errorf("Herdr returned no pane text")
	}
	return *out.Read.Text, nil
}

func (h herdr) CloseWindow(id string) error {
	p, err := h.agentPane(id)
	if err != nil {
		return err
	}
	return h.call("pane.close", herdrParams{"pane_id": p.ID}, nil)
}

type herdrCreated struct {
	Workspace herdrWorkspace
	Tab       herdrTab
}

func (h herdr) createWorkspace(name, dir string) (herdrCreated, error) {
	var out herdrCreated
	params := herdrParams{"label": name, "focus": false}
	if dir != "" {
		params["cwd"] = dir
	}
	if err := h.call("workspace.create", params, &out); err != nil {
		return out, err
	}
	if out.Workspace.ID == "" || out.Tab.ID == "" {
		return out, fmt.Errorf("Herdr did not return the created workspace and tab")
	}
	return out, nil
}

func (h herdr) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	return h.OpenWithEndpoint(dir, title, cmd, sessionID, target, "", focus)
}

func (h herdr) OpenWithEndpoint(dir, title, cmd, sessionID, target, endpoint string, focus bool) error {
	if strings.TrimSpace(cmd) == "" {
		return errors.New("refusing to open an empty Herdr command")
	}
	snap, err := h.snapshot()
	if err != nil {
		return err
	}
	cfg, _ := config.Load()
	workspace := cmp.Or(h.caller(snap).Workspace, snap.FocusedWorkspace)
	replaceTab := ""
	if target != "" || workspace == "" {
		workspace, replaceTab, err = h.resolveWorkspace(snap, prefixedName(target, cfg.MuxPrefix, "ax:"), dir)
		if err != nil {
			return err
		}
	}
	pane, err := h.launchWithConfig(cfg, workspace, replaceTab, AgentPlacement{Agent: sessionID, Title: prefixedName(title, cfg.MuxPrefix, "ax:"), Dir: dir, Command: cmd, Endpoint: endpoint}, focus, false)
	if err != nil {
		return err
	}
	if sessionID != "" {
		rememberPane("herdr", "", pane.ID, sessionID)
	}
	return nil
}

func (h herdr) resolveWorkspace(snap herdrSnapshot, name, dir string) (string, string, error) {
	workspace := ""
	for _, w := range snap.Workspaces {
		if w.ID == name {
			return w.ID, "", nil
		}
		if name == "" || w.Label != name {
			continue
		}
		if workspace != "" {
			return "", "", fmt.Errorf("Herdr workspace name %q is ambiguous", name)
		}
		workspace = w.ID
	}
	if workspace != "" {
		return workspace, "", nil
	}
	made, err := h.createWorkspace(name, dir)
	return made.Workspace.ID, made.Tab.ID, err
}

func (h herdr) launch(workspace, replaceTab string, a AgentPlacement, focus bool) (herdrPane, error) {
	return h.launchOpts(workspace, replaceTab, a, focus, false)
}

func (h herdr) launchOpts(workspace, replaceTab string, a AgentPlacement, focus, directExit bool) (herdrPane, error) {
	cfg, err := config.Load()
	if err != nil {
		return herdrPane{}, err
	}
	return h.launchWithConfig(cfg, workspace, replaceTab, a, focus, directExit)
}

func (h herdr) launchWithConfig(cfg config.Config, workspace, replaceTab string, a AgentPlacement, focus, directExit bool) (herdrPane, error) {
	if strings.TrimSpace(a.Command) == "" {
		return herdrPane{}, fmt.Errorf("refusing to open an empty Herdr command")
	}
	marker := "ax"
	if a.Agent != "" {
		marker = restoreWrapperMarker(a.Agent)
	}
	command := []string{"/bin/sh", "-c", a.Command}
	if a.Agent != "" {
		command = append(command, marker)
	}
	if !directExit && !cfg.MuxCloseOnExit {
		command = []string{"/bin/sh", "-c", `/bin/sh -c "$1" "$0"; exec "${SHELL:-/bin/sh}" -l`, marker, a.Command}
	}
	if a.Dir == "" && a.Endpoint == "" && remoteEndpointUsesRelativePaths(cfg, a.Agent) {
		wd, wdErr := os.Getwd()
		if wdErr != nil || wd == "" {
			return herdrPane{}, fmt.Errorf("resolve working directory for remote Herdr launch %q: %w", a.Agent, wdErr)
		}
		a.Dir = wd
	}
	node := herdrParams{"type": "pane", "command": command}
	if a.Dir != "" {
		node["cwd"] = a.Dir
	}
	params := herdrParams{"tab_label": a.Title, "root": node, "focus": focus}
	if replaceTab != "" {
		params["tab_id"] = replaceTab
	} else {
		params["workspace_id"] = workspace
	}
	var out struct {
		Layout struct {
			Pane      string `json:"focused_pane_id"`
			Tab       string `json:"tab_id"`
			Workspace string `json:"workspace_id"`
		}
	}
	if err := h.call("layout.apply", params, &out); err != nil {
		if replaceTab != "" {
			return herdrPane{}, fmt.Errorf("Herdr launch unconfirmed in new workspace %s, tab %s. Check it before retrying: %w", workspace, replaceTab, err)
		}
		return herdrPane{}, err
	}
	pane := herdrPane{ID: out.Layout.Pane, Tab: out.Layout.Tab, Workspace: out.Layout.Workspace}
	if pane.ID == "" || pane.Tab == "" || pane.Workspace != workspace {
		return pane, fmt.Errorf("Herdr did not return a pane in the requested workspace")
	}
	if a.Agent != "" {
		endpoint := cmp.Or(a.Endpoint, remoteEndpointTagForSessionInDir(cfg, a.Agent, a.Dir))
		if err := h.tagWithMeta(pane.ID, a.Agent, endpoint, a.Harness); err != nil {
			return pane, fmt.Errorf("started Herdr pane %s in workspace %s, tab %s, but tagging failed: %w", pane.ID, pane.Workspace, pane.Tab, err)
		}
	}
	return pane, nil
}

func (h herdr) move(pane string, destination herdrParams, focus bool) (herdrPane, error) {
	var out struct {
		Move struct {
			Pane    herdrPane
			Changed bool
			Reason  string
		} `json:"move_result"`
	}
	if err := h.call("pane.move", herdrParams{"pane_id": pane, "destination": destination, "focus": focus}, &out); err != nil {
		return herdrPane{}, err
	}
	if out.Move.Pane.ID == "" || !out.Move.Changed && out.Move.Reason != "same_tab" {
		return herdrPane{}, fmt.Errorf("Herdr did not move pane %s: %s", pane, out.Move.Reason)
	}
	return out.Move.Pane, nil
}

func (h herdr) MoveWindow(id, target string) error {
	pane, err := h.agentPane(id)
	if err != nil {
		return err
	}
	snap, err := h.snapshot()
	if err != nil {
		return err
	}
	prefixedTarget := prefixName(target)
	workspace := ""
	for _, w := range snap.Workspaces {
		if w.ID == target {
			workspace = w.ID
			break
		}
		if w.Label == target || w.Label == prefixedTarget {
			if workspace != "" {
				return fmt.Errorf("Herdr workspace name %q is ambiguous", target)
			}
			workspace = w.ID
		}
	}
	dst := Location{Instance: h.socket, SessionID: workspace, Session: target}
	_, err = h.PlaceAgent(dst, AgentPlacement{
		Agent:           id,
		Pane:            pane.ID,
		Title:           pane.Location.Window,
		Endpoint:        pane.Endpoint,
		RequireEndpoint: pane.Endpoint != "",
		NativePID:       pane.PID,
	})
	return err
}

func (h herdr) PlaceAgent(dst Location, a AgentPlacement) (Location, error) {
	return h.placeAgent(dst, a, false)
}

func (h herdr) hasLiveSessionForRestore(agent, harness, wantEndpoint, dir string) (bool, error) {
	if agent == "" {
		return false, nil
	}
	snap, err := h.snapshot()
	if err != nil {
		return false, err
	}
	_, liveNow, err := h.liveSessionPaneForRestore(snap, agent, harness, wantEndpoint, dir)
	return liveNow, err
}

func (h herdr) liveSessionPaneForRestore(snap herdrSnapshot, agent, harness, wantEndpoint, dir string) (Pane, bool, error) {
	if agent == "" {
		return Pane{}, false, nil
	}
	cfg, err := config.Load()
	if err != nil {
		return Pane{}, false, err
	}
	names := cfg.HarnessNames()
	running := live.Snapshot()
	hosts := hostreg.Merge(cfg.Hosts)
	inv := h.locations(snap)
	endpointChanged := wantEndpoint != "" && strings.Contains(agent, "/") && !sessionEndpointMatchesHosts(hosts, agent, wantEndpoint, dir)
	for _, p := range snap.Panes {
		info, err := h.processInfo(p.ID)
		if err != nil {
			return Pane{}, false, fmt.Errorf("inspect Herdr pane %s: %w", p.ID, err)
		}
		pane := herdrInventoryPane(p, info, names, hosts, running)
		loc := Location{Instance: h.socket, SessionID: p.Workspace, WindowID: p.Tab}
		if rec, ok := inv.Windows[loc.Key()]; ok {
			pane.Location = rec.Location
		}
		if wantEndpoint != "" && strings.Contains(agent, "/") {
			if pane.Endpoint != "" && pane.Endpoint != wantEndpoint {
				if endpointChanged || (!sessionEndpointMatchesHosts(hosts, agent, pane.Endpoint, cmp.Or(pane.fgCwd, pane.Cwd)) && !sessionEndpointIsLegacyRelativeHosts(hosts, agent, pane.Endpoint)) {
					continue
				}
			}
			if endpointChanged {
				rawTag := herdrSession(p.Tokens)
				if pane.Endpoint == wantEndpoint && rawTag == agent {
					wrapperPane := pane
					wrapperPane.Tag = rawTag
					if isRestoreWrapperPaneForEndpoint(wrapperPane, agent, wantEndpoint) {
						return wrapperPane, true, nil
					}
					if !pane.Shell() {
						return Pane{}, false, fmt.Errorf("could not verify live foreground transport for %q", agent)
					}
				}
				continue
			}
		}
		owns, unverified := herdrPaneOwnsSessionStatusForHarness(pane, p, agent, harness, names, cfg.Harnesses, hosts, running)
		if unverified {
			return Pane{}, false, fmt.Errorf("could not verify live foreground transport for %q", agent)
		}
		if owns {
			return pane, true, nil
		}
	}
	return Pane{}, false, nil
}

func herdrPaneOwnsSession(pane Pane, raw herdrPane, agent string, names map[string]bool, harnesses []config.Harness, hosts []config.Host, running map[string]live.Entry) bool {
	owns, _ := herdrPaneOwnsSessionStatus(pane, raw, agent, names, harnesses, hosts, running)
	return owns
}

func herdrPaneOwnsSessionStatus(pane Pane, raw herdrPane, agent string, names map[string]bool, harnesses []config.Harness, hosts []config.Host, running map[string]live.Entry) (bool, bool) {
	return herdrPaneOwnsSessionStatusForHarness(pane, raw, agent, "", names, harnesses, hosts, running)
}

func herdrPaneOwnsSessionStatusForHarness(pane Pane, raw herdrPane, agent, targetHarness string, names map[string]bool, harnesses []config.Harness, hosts []config.Host, running map[string]live.Entry) (bool, bool) {
	rawTag := herdrSession(raw.Tokens)
	wantEP := herdrEndpointForAgent(agent, hosts)
	if pane.Shell() {
		if isRestoreWrapperPaneForEndpoint(pane, agent, wantEP) {
			return true, false
		}
		if rawTag == agent && strings.ToLower(strings.TrimSpace(pane.Cmd)) == "sh" && strings.Contains(pane.Start, restoreWrapperMarker(agent)) {
			if pane.Endpoint == "" || sessionEndpointMatchesHosts(hosts, agent, pane.Endpoint, cmp.Or(pane.fgCwd, pane.Cwd)) {
				return true, false
			}
			if sessionEndpointIsLegacyRelativeHosts(hosts, agent, pane.Endpoint) {
				return false, true
			}
		}
		return false, false
	}
	if isRestoreWrapperPaneForEndpoint(pane, agent, wantEP) {
		return true, false
	}
	repID := ""
	if pane.Agent != "" {
		repID = herdrReportedID(raw)
	}
	if hostName, remoteID, isRem := strings.Cut(agent, "/"); isRem && hostName != "" && remoteID != "" {
		return herdrPaneMatchesRemoteTransportStatus(pane, rawTag, agent, hosts)
	}
	if isOpenCodePaneForConfig(pane, names, harnesses) {
		if routeID, observed := live.OpenCodeRoute(pane.PID); observed {
			return routeID == agent, false
		}
	}
	if pane.Agent == "pi" || pane.Harness(names) == "pi" || isFormatPaneForConfig(pane, names, harnesses, "pi") {
		if launch, active, fresh := live.PiRouteStatus(pane.PID); launch != "" {
			if fresh {
				return active != "" && active == agent, false
			}
			if active == agent {
				return true, false
			}
			if launch == agent || rawTag == agent || targetHarness == "" || isPiHarnessName(targetHarness, harnesses) {
				return false, true
			}
			return false, false
		}
	}
	if pane.Harness(names) != "" {
		probe := []Pane{pane}
		IdentifyPanes(probe, harnesses)
		if probe[0].SessionID != "" {
			return probe[0].SessionID == agent, false
		}
	}
	cmdID := herdrPaneCmdSessionID(pane, nil, names, harnesses)
	if cmdID != "" {
		return cmdID == agent, false
	}
	if pane.unverifiedStart {
		if strings.Contains(pane.Start, restoreWrapperMarker(agent)) {
			return true, false
		}
		cands := herdrFlattenedUnverifiedCandidates(pane.Start, names, harnesses)
		if slices.Contains(cands, agent) {
			return false, true
		}
		isAgentCandidate := pane.Harness(names) != "" || interpreter(pane.Cmd) || semverBinaryName(normalizeExecBase(pane.Cmd))
		if !isAgentCandidate {
			return false, false
		}
		if entry, ok := running[agent]; ok && live.Running(entry) && pane.PID > 0 && pane.PID == entry.PID && registeredEntryMatchesFlattenedArgs(entry.Cmd, pane.Start) {
			return true, false
		}
		if repID == agent || rawTag == agent {
			return false, true
		}
		if entry, ok := running[agent]; ok && live.Running(entry) && pane.PID > 0 && pane.PID == entry.PID {
			return false, true
		}
		return false, false
	}
	isAgentCandidate := pane.harnessForConfig(names, harnesses) != "" || interpreter(pane.Cmd) || semverBinaryName(normalizeExecBase(pane.Cmd))
	if !isAgentCandidate {
		return false, false
	}
	if entry, ok := running[agent]; ok && live.Running(entry) && pane.PID > 0 && pane.PID == entry.PID {
		fgArgv := herdrVerifiedProcessArgv(pane, nil)
		if len(fgArgv) == 0 && strings.TrimSpace(pane.Start) != "" {
			if parsed, err := shell.Split(pane.Start); err == nil && len(parsed) > 0 {
				fgArgv = parsed
			}
		}
		if len(fgArgv) > 0 {
			if registeredEntryMatchesArgv(entry.Cmd, fgArgv) {
				return true, false
			}
		} else {
			return false, true
		}
	}
	if pane.harnessForConfig(names, harnesses) == "" {
		return false, false
	}
	if repID != "" {
		if pane.PID > 0 {
			if repID == agent {
				return false, true
			}
			return false, false
		}
		return repID == agent, false
	}
	if strings.Contains(pane.Start, restoreWrapperMarker(agent)) {
		return true, false
	}
	if raw.Agent != "" && !herdrCmdMatchesAgent(pane, raw.Agent, names) {
		return false, false
	}
	if tokHarness := strings.TrimSpace(raw.Tokens["ax_harness"]); tokHarness != "" && !herdrCmdMatchesAgent(pane, tokHarness, names) {
		return false, false
	}
	if rawTag == agent && strings.TrimSpace(pane.Start) == "" {
		if pane.PID > 0 {
			return false, true
		}
		return true, false
	}
	return false, false
}

func (h herdr) RestoreSplit(dst Location, a AgentPlacement) error {
	if dst.Instance != h.socket {
		return fmt.Errorf("Herdr location belongs to another instance")
	}
	lockPath := locationHistoryPath(h.scope()) + ".placement.lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = axdir.Lock(lock, true); err != nil {
		return err
	}
	snap, err := h.snapshot()
	if err != nil {
		return err
	}
	if a.Agent != "" {
		_, liveNow, err := h.liveSessionPaneForRestore(snap, a.Agent, a.Harness, a.Endpoint, a.Dir)
		if err != nil {
			return err
		}
		if liveNow {
			return ErrAlreadyLive
		}
	}
	if _, exists := h.locations(snap).Windows[dst.Key()]; !exists {
		return errors.New("confirmed target no longer exists")
	}
	a.NoRelocate = true
	_, err = h.placeAgent(dst, a, false)
	return err
}

func (h herdr) RestoreWindow(dst Location, a AgentPlacement, focus bool) error {
	if dst.Instance != h.socket {
		return fmt.Errorf("Herdr location belongs to another instance")
	}
	lockPath := locationHistoryPath(h.scope()) + ".placement.lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = axdir.Lock(lock, true); err != nil {
		return err
	}
	snap, err := h.snapshot()
	if err != nil {
		return err
	}
	if a.Agent != "" {
		pane, liveNow, err := h.liveSessionPaneForRestore(snap, a.Agent, a.Harness, a.Endpoint, a.Dir)
		if err != nil {
			return err
		}
		if liveNow {
			if focus {
				return h.Focus(pane.ID)
			}
			return ErrAlreadyLive
		}
	}
	if _, exists := h.locations(snap).Windows[dst.Key()]; exists {
		_, err = h.placeAgent(dst, a, focus)
		return err
	}
	workspace := ""
	for _, w := range snap.Workspaces {
		if w.ID == dst.SessionID {
			workspace = w.ID
			break
		}
	}
	if workspace == "" {
		for _, w := range snap.Workspaces {
			if w.Label != dst.Session {
				continue
			}
			if workspace != "" {
				return fmt.Errorf("Herdr workspace name %q is ambiguous", dst.Session)
			}
			workspace = w.ID
		}
	}
	dst.SessionID, dst.WindowID = workspace, ""
	for _, tab := range snap.Tabs {
		if tab.Workspace != workspace || cmp.Or(tab.Label, strconv.Itoa(tab.Number)) != dst.Window {
			continue
		}
		if dst.WindowID != "" {
			return fmt.Errorf("Herdr tab name %q is ambiguous", dst.Window)
		}
		dst.WindowID = tab.ID
	}
	_, err = h.placeAgent(dst, a, focus)
	return err
}

func (h herdr) placeAgent(dst Location, a AgentPlacement, focus bool) (Location, error) {
	return h.placeAgentOpts(dst, a, focus, false)
}

func verifyHerdrMovePane(snap herdrSnapshot, inv Inventory, paneID string, a AgentPlacement, postMove bool, expectedPID int, preMoveEP string, readScreen func(string) (string, error), cfg config.Config, hosts []config.Host) (herdrPane, Pane, error) {
	var src herdrPane
	foundRaw := false
	for _, p := range snap.Panes {
		if p.ID == paneID {
			src = p
			foundRaw = true
			break
		}
	}
	if !foundRaw {
		return herdrPane{}, Pane{}, fmt.Errorf("Herdr source pane %s no longer exists", paneID)
	}
	var livePane Pane
	foundLive := false
	for _, p := range inv.Panes {
		if p.ID == paneID {
			livePane = p
			foundLive = true
			break
		}
	}
	wantPID := a.NativePID
	if wantPID == 0 && postMove {
		wantPID = expectedPID
	}
	if wantPID != 0 && (!foundLive || livePane.PID != wantPID) {
		return herdrPane{}, Pane{}, errors.New("Herdr pane process changed before move")
	}
	if a.Agent == "" {
		return src, livePane, nil
	}
	rawTag := herdrSession(src.Tokens)
	rawEP := strings.TrimSpace(src.Tokens["ax_endpoint"])
	if strings.Contains(a.Agent, "/") {
		if a.Endpoint != "" && rawEP != "" && rawEP != a.Endpoint {
			return herdrPane{}, Pane{}, errors.New("Herdr pane endpoint changed before move")
		}
		if a.Endpoint != "" && livePane.Endpoint != "" && livePane.Endpoint != a.Endpoint {
			return herdrPane{}, Pane{}, errors.New("Herdr pane endpoint changed before move")
		}
		if postMove {
			if expectedPID <= 0 || !foundLive || livePane.PID != expectedPID || livePane.Shell() {
				return herdrPane{}, Pane{}, errors.New("cannot verify moved Herdr remote pane")
			}
			if rawTag != "" && rawTag != a.Agent {
				return herdrPane{}, Pane{}, errors.New("Herdr pane Session identity changed before move")
			}
			if paneID == a.Pane && rawTag != a.Agent {
				return herdrPane{}, Pane{}, errors.New("Herdr pane Session identity changed before move")
			}
			if a.Endpoint != "" && a.RequireEndpoint && rawTag != "" && rawEP != a.Endpoint {
				return herdrPane{}, Pane{}, errors.New("Herdr pane endpoint changed before move")
			}
			checkPane := livePane
			if checkPane.Endpoint == "" {
				checkPane.Endpoint = cmp.Or(preMoveEP, a.Endpoint)
			}
			if !herdrPaneMatchesRemoteTransport(checkPane, a.Agent, hosts) {
				return herdrPane{}, Pane{}, errors.New("cannot verify moved Herdr remote pane")
			}
			return src, livePane, nil
		}
		if rawTag != a.Agent {
			return herdrPane{}, Pane{}, errors.New("Herdr pane Session identity changed before move")
		}
		if a.Endpoint != "" && a.RequireEndpoint && (rawEP != a.Endpoint || livePane.Endpoint != a.Endpoint) {
			return herdrPane{}, Pane{}, errors.New("Herdr pane endpoint changed before move")
		}
		if !foundLive || livePane.SessionID != a.Agent {
			return herdrPane{}, Pane{}, errors.New("cannot verify Herdr remote pane before move")
		}
		return src, livePane, nil
	}
	if !foundLive || livePane.Shell() {
		return herdrPane{}, Pane{}, errors.New("cannot verify Herdr pane process before move")
	}
	harnessNames := cfg.HarnessNames()
	if a.VerifyScreen != nil {
		if livePane.SessionVerified {
			if livePane.SessionID == a.Agent {
				return src, livePane, nil
			}
			return herdrPane{}, Pane{}, errors.New("Herdr pane belongs to another Session")
		}
		if readScreen != nil && isCodexPaneForConfig(livePane, harnessNames, cfg.Harnesses) && wantPID > 0 && livePane.PID == wantPID {
			text, sErr := readScreen(paneID)
			if sErr == nil && a.VerifyScreen(text, livePane.Cwd) {
				return src, livePane, nil
			}
		}
		return herdrPane{}, Pane{}, errors.New("Herdr pane no longer displays expected Session")
	}
	if a.Harness != "" && !livePane.SessionVerified && !PaneCmdMayOwnHarnessForConfig(livePane, a.Harness, harnessNames, cfg.Harnesses) {
		return herdrPane{}, Pane{}, errors.New("Herdr pane is no longer running expected harness")
	}
	if livePane.SessionID == a.Agent {
		return src, livePane, nil
	}
	if livePane.SessionID != "" {
		return herdrPane{}, Pane{}, errors.New("Herdr pane belongs to another Session")
	}
	if isOpenCodePaneForConfig(livePane, harnessNames, cfg.Harnesses) || isFormatPaneForConfig(livePane, harnessNames, cfg.Harnesses, "pi") || livePane.Agent == "pi" || livePane.Agent == "opencode" {
		return herdrPane{}, Pane{}, errors.New("Herdr pane has no active Session")
	}
	if rawTag != "" && rawTag != a.Agent {
		return herdrPane{}, Pane{}, errors.New("Herdr pane belongs to another Session")
	}
	if rawTag == "" {
		if !(postMove && paneID != a.Pane && expectedPID > 0 && livePane.PID == expectedPID) && !PaneMatchesRegisteredEntry(livePane, live.Snapshot()[a.Agent], a.Harness, harnessNames, cfg.Harnesses) {
			return herdrPane{}, Pane{}, errors.New("Herdr pane does not identify expected Session")
		}
	} else if livePane.fgRejected || livePane.paneUnverified || livePane.paneUnverifiedPi {
		return herdrPane{}, Pane{}, errors.New("Herdr pane has no active Session")
	}
	if p, ok := SessionPane(inv.Panes, a.Agent); ok && p.ID != paneID {
		return herdrPane{}, Pane{}, errors.New("Herdr Session moved to another pane")
	}
	return src, livePane, nil
}

func (h herdr) placeAgentOpts(dst Location, a AgentPlacement, focus, directExit bool) (Location, error) {
	snap, err := h.snapshot()
	if err != nil {
		return Location{}, err
	}
	var inv Inventory
	var preCfg config.Config
	var preHosts []config.Host
	var preTargetRaw herdrPane
	if a.Pane != "" {
		var targetErr error
		inv, _, _, preCfg, preHosts, preTargetRaw, targetErr, _ = h.inventoryFromSnapshotTargetLastDetail(snap, a.Pane, true)
		if targetErr != nil {
			return Location{}, targetErr
		}
		if preTargetRaw.ID == a.Pane {
			for i := range snap.Panes {
				if snap.Panes[i].ID == a.Pane {
					snap.Panes[i] = preTargetRaw
					break
				}
			}
		}
	} else {
		inv = h.locations(snap)
	}
	if dst.SessionID == "" {
		if strings.TrimSpace(dst.Session) == "" || dst.WindowID != "" {
			return Location{}, fmt.Errorf("missing Herdr destination")
		}
	} else if _, ok := inv.Windows[dst.Key()]; !ok {
		return Location{}, fmt.Errorf("Herdr destination changed")
	}
	workspace, replaceTab := dst.SessionID, ""
	if workspace == "" && a.Pane == "" {
		if strings.TrimSpace(a.Command) == "" {
			return Location{}, errors.New("refusing to open an empty Herdr command")
		}
		workspace, replaceTab, err = h.resolveWorkspace(snap, dst.Session, a.Dir)
		if err != nil {
			return Location{}, err
		}
	}
	pane := herdrPane{ID: a.Pane}
	preMovePID := 0
	preMoveEP := ""
	if a.Pane == "" {
		pane, err = h.launchOpts(workspace, replaceTab, a, focus && dst.WindowID == "", directExit)
		if err != nil {
			return Location{}, err
		}
	} else {
		preSrc, preLive, vErr := verifyHerdrMovePane(snap, inv, a.Pane, a, false, 0, "", h.ReadScreen, preCfg, preHosts)
		if vErr != nil {
			return Location{}, vErr
		}
		preMovePID = preLive.PID
		preMoveEP = cmp.Or(strings.TrimSpace(preSrc.Tokens["ax_endpoint"]), a.Endpoint)
	}
	if a.Pane != "" && workspace != "" && dst.WindowID == "" {
		for _, src := range snap.Panes {
			if src.ID != a.Pane || src.Workspace != workspace || src.Tab == "" {
				continue
			}
			sole := true
			for _, other := range snap.Panes {
				if other.Workspace == workspace && other.Tab == src.Tab && other.ID != src.ID {
					sole = false
					break
				}
			}
			if sole {
				pane = src
				dst.WindowID = src.Tab
			}
			break
		}
	}
	if dst.WindowID != "" && pane.Tab != dst.WindowID {
		staged := pane
		pane, err = h.move(pane.ID, herdrParams{"type": "tab", "tab_id": dst.WindowID, "split": "right"}, focus)
		if err != nil && a.Pane == "" {
			pane, err = h.recoverStagedPane(staged, dst, focus, err)
		}
	} else if a.Pane != "" && pane.Tab == "" {
		destination := herdrParams{"type": "new_tab", "workspace_id": workspace, "label": a.Title}
		if workspace == "" {
			destination = herdrParams{"type": "new_workspace", "label": dst.Session, "tab_label": a.Title}
		}
		pane, err = h.move(pane.ID, destination, focus)
	}
	if err != nil {
		return Location{}, err
	}
	if workspace != "" && pane.Workspace != workspace || dst.WindowID != "" && pane.Tab != dst.WindowID {
		return Location{}, fmt.Errorf("Herdr pane did not reach the requested destination")
	}
	snap, err = h.snapshot()
	if err != nil {
		return Location{}, err
	}
	var postCfg config.Config
	var postHosts []config.Host
	var postTargetRaw herdrPane
	if a.Pane != "" {
		var targetErr error
		inv, _, _, postCfg, postHosts, postTargetRaw, targetErr, _ = h.inventoryFromSnapshotTargetLastDetail(snap, pane.ID, true)
		if targetErr != nil {
			return Location{}, targetErr
		}
		if postTargetRaw.ID == pane.ID {
			for i := range snap.Panes {
				if snap.Panes[i].ID == pane.ID {
					snap.Panes[i] = postTargetRaw
					break
				}
			}
		}
	} else {
		inv = h.locations(snap)
	}
	loc := Location{Instance: h.socket, SessionID: pane.Workspace, WindowID: pane.Tab}
	record, ok := inv.Windows[loc.Key()]
	if !ok {
		return Location{}, fmt.Errorf("Herdr destination disappeared after placement")
	}
	var postSrc herdrPane
	var postLive Pane
	if a.Pane != "" {
		verifyHosts := postHosts
		if strings.Contains(a.Agent, "/") {
			verifyHosts = preHosts
		}
		postSrc, postLive, err = verifyHerdrMovePane(snap, inv, pane.ID, a, true, preMovePID, preMoveEP, h.ReadScreen, postCfg, verifyHosts)
		if err != nil {
			return Location{}, err
		}
		if postSrc.Workspace != pane.Workspace || postSrc.Tab != pane.Tab {
			return Location{}, fmt.Errorf("Herdr pane %s moved away from destination before confirmation", pane.ID)
		}
	}
	if a.Agent == "" {
		return record.Location, nil
	}
	if a.Pane != "" {
		if strings.Contains(a.Agent, "/") && strings.TrimSpace(postSrc.Tokens["ax_endpoint"]) == "" && preMoveEP != "" {
			if err := h.tagWithEndpoint(pane.ID, a.Agent, preMoveEP); err != nil {
				return record.Location, err
			}
		} else if err := h.tagPreservingEndpoint(pane.ID, a.Agent); err != nil {
			return record.Location, err
		}
		ep := cmp.Or(strings.TrimSpace(postSrc.Tokens["ax_endpoint"]), preMoveEP)
		inv.RecordPaneBinding(Pane{
			Location: record.Location,
			ID:       pane.ID,
			Cwd:      cmp.Or(postLive.Cwd, postSrc.Cwd, a.Dir),
			Title:    cmp.Or(postLive.Title, a.Title),
			Endpoint: ep,
		}, a.Agent, cmp.Or(a.Harness, postLive.Agent), a.Yolo, time.Now().UTC())
	} else {
		inv.add(record.Location, a.Agent)
	}
	_, err = RememberLocations(inv)
	return record.Location, err
}

func (h herdr) recoverStagedPane(staged herdrPane, dst Location, focus bool, cause error) (herdrPane, error) {
	s, err := h.snapshot()
	if err != nil {
		return staged, fmt.Errorf("could not locate newly started pane %s (created in tab %s): %w", staged.ID, staged.Tab, errors.Join(cause, err))
	}
	for _, p := range s.Panes {
		if p.ID != staged.ID {
			continue
		}
		if p.Workspace == dst.SessionID && p.Tab == dst.WindowID {
			if focus {
				return p, h.Focus(p.ID)
			}
			return p, nil
		}
		if p.Workspace == staged.Workspace && p.Tab == staged.Tab {
			if err := h.call("pane.close", herdrParams{"pane_id": p.ID}, nil); err == nil {
				return p, cause
			} else {
				cause = errors.Join(cause, err)
			}
		}
		return p, fmt.Errorf("check newly started pane %s in workspace %s, tab %s before retrying: %w", p.ID, p.Workspace, p.Tab, cause)
	}
	return staged, fmt.Errorf("pane %s left staging tab %s; check destination tab %s before retrying: %w", staged.ID, staged.Tab, dst.WindowID, cause)
}

func (h herdr) createLocation(parent Location, name string) (Location, error) {
	if parent.SessionID == "" {
		made, err := h.createWorkspace(cmp.Or(parent.Session, name), "")
		loc := Location{Instance: h.socket, SessionID: made.Workspace.ID, Session: made.Workspace.Label}
		if err == nil && parent.Session != "" {
			loc.WindowID, loc.Window = made.Tab.ID, name
			err = h.call("tab.rename", herdrParams{"tab_id": made.Tab.ID, "label": name}, nil)
		}
		return loc, err
	}
	snap, err := h.snapshot()
	if err != nil {
		return Location{}, err
	}
	if _, ok := h.locations(snap).Windows[parent.Key()]; !ok {
		return Location{}, fmt.Errorf("Herdr workspace no longer exists")
	}
	var out herdrCreated
	if err := h.call("tab.create", herdrParams{"workspace_id": parent.SessionID, "label": name, "focus": false}, &out); err != nil {
		return Location{}, err
	}
	if out.Tab.ID == "" || out.Tab.Workspace != parent.SessionID {
		return Location{}, fmt.Errorf("Herdr did not return a tab in the requested workspace")
	}
	parent.WindowID, parent.Window = out.Tab.ID, out.Tab.Label
	return parent, nil
}

func (h herdr) changeLocation(loc Location, verb, value string, _ Location) error {
	snap, err := h.snapshot()
	if err != nil {
		return err
	}
	if r, ok := h.locations(snap).Windows[loc.Key()]; !ok || r.Location != loc {
		return fmt.Errorf("Herdr location changed")
	}
	kind, target := "workspace", loc.SessionID
	if loc.WindowID != "" {
		kind, target = "tab", loc.WindowID
	}
	params := herdrParams{kind + "_id": target}
	switch verb {
	case "rename":
		params["label"] = value
	case "close":
	case "left", "right":
		if kind != "tab" {
			return fmt.Errorf("select a Herdr tab to reorder")
		}
		var tabs []string
		for _, t := range snap.Tabs {
			if t.Workspace == loc.SessionID {
				tabs = append(tabs, t.ID)
			}
		}
		for i, id := range tabs {
			if id != target {
				continue
			}
			dest := i - 1
			if verb == "right" {
				dest = i + 1
			}
			if dest < 0 || dest >= len(tabs) {
				return nil
			}
			params["insert_index"] = dest
			return h.call("tab.move", params, nil)
		}
		return fmt.Errorf("Herdr tab no longer exists")
	default:
		return fmt.Errorf("unsupported Herdr location action %q", verb)
	}
	return h.call(kind+"."+verb, params, nil)
}
