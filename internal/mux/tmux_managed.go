package mux

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

var errTmuxPicker = errors.New("cannot verify tmux popup and sole attached client; reopen AgentSwitch in an unshared tmux session")

type tmuxPopup struct {
	socket, instance, session, tty, client string
	window, pane, pid                      string
	serverPID                              int
	direct                                 bool
}

// One picker per process. Pin the source at picker entry, not after the user
// has selected a row. Never silently reacquire a different client or window.
var tmuxPickerSource = sync.OnceValues(readTmuxPopup)

// TmuxPicker also claims an invalid launcher so a stale popup cannot fall
// through to an inline attachment. A regular pane has its own TMUX_PANE.
func TmuxPicker() bool {
	addr := os.Getenv("TMUX")
	if addr == "" || os.Getenv("TMUX_PANE") != "" && os.Getenv("AX_ORIGIN_TMUX_PANE") == "" {
		return false
	}
	_, server, _ := tmuxPopupAddress(addr)
	if server != os.Getppid() && os.Getenv("AX_ORIGIN_TMUX_PANE") == "" && filepath.Base(live.ProcessExePath(os.Getppid())) != "tmux" {
		return false
	}
	_, _ = tmuxPickerSource()
	return true
}

func tmuxPopupAddress(addr string) (string, int, string) {
	last := strings.LastIndexByte(addr, ',')
	if last < 0 || !isDigits(addr[last+1:]) {
		return "", 0, ""
	}
	prev := strings.LastIndexByte(addr[:last], ',')
	if prev < 0 || !filepath.IsAbs(addr[:prev]) || !isDigits(addr[prev+1:last]) {
		return "", 0, ""
	}
	pid, _ := strconv.Atoi(addr[prev+1 : last])
	return addr[:prev], pid, "$" + addr[last+1:]
}

// A popup is a PTY job, not a pane. Neither a missing TMUX_PANE nor tmux's
// default (most recently active) client establishes ownership.
func readTmuxPopup() (tmuxPopup, error) {
	socket, server, session := tmuxPopupAddress(os.Getenv("TMUX"))
	picker := viewerProcess(os.Getpid())
	if server <= 1 || picker.parent != server || picker.tty == 0 || !picker.foreground {
		return tmuxPopup{}, errTmuxPicker
	}
	jobs, err := tmuxOutput("-N", "-S", socket, "show-messages", "-J")
	if err != nil || !tmuxPickerJob(jobs, os.Getpid()) {
		return tmuxPopup{}, errTmuxPicker
	}
	s, err := tmuxPopupClient(socket, session)
	if err != nil || !strings.HasPrefix(s.instance, strconv.Itoa(server)+":") {
		return tmuxPopup{}, errTmuxPicker
	}
	s.serverPID = server
	// display-popup passes the generated format literally on some releases.
	if origin := os.Getenv("AX_ORIGIN_TMUX_PANE"); origin != "" && origin != "#{pane_id}" && origin != s.pane {
		return tmuxPopup{}, errTmuxPicker
	}
	return s, nil
}

const tmuxDirectFormat = "#{pid}:#{start_time} #{session_id} #{session_grouped} #{?@ax_viewer,1,0} " +
	"#{window_id} #{pane_id} #{pane_pid} #{pane_dead} #{pane_active} #{window_active} #{window_linked}"

const tmuxDirectTabFormat = "#{pid}:#{start_time}\t#{session_id}\t#{session_attached}\t#{session_attached_list}\t" +
	"#{session_grouped}\t#{?@ax_viewer,1,0}\t#{window_id}\t#{pane_id}\t#{pane_pid}\t#{pane_dead}\t#{pane_active}\t#{window_active}\t#{window_linked}"

func readTmuxDirect() (tmuxPopup, error) {
	if TmuxPicker() || DetectedName() != "tmux" {
		return tmuxPopup{}, errTmuxPicker
	}
	socket, server, session := tmuxPopupAddress(os.Getenv("TMUX"))
	pane := os.Getenv("TMUX_PANE")
	if socket == "" || server <= 1 || session == "" || !isValidTmuxID(pane, '%') {
		return tmuxPopup{}, errTmuxPicker
	}
	out, err := tmuxOutput("-N", "-S", socket, "display-message", "-p", "-t", pane, tmuxDirectTabFormat)
	f := strings.Split(out, "\t")
	if err != nil || len(f) != 13 || !isValidTmuxInstance(f[0]) || !strings.HasPrefix(f[0], strconv.Itoa(server)+":") ||
		f[1] != session || f[4] != "0" || f[5] != "0" || !isValidTmuxID(f[6], '@') || f[7] != pane ||
		!isDigits(f[8]) || f[9] != "0" || f[10] != "1" || f[11] != "1" || f[12] != "0" {
		return tmuxPopup{}, errTmuxPicker
	}
	rootPID, _ := strconv.Atoi(f[8])
	if rootPID <= 1 || viewerProcess(rootPID).parent != server || !verifySelfInRootProcess(rootPID) {
		return tmuxPopup{}, errTmuxPicker
	}
	tty := ""
	if f[2] == "1" && strings.HasPrefix(f[3], "/dev/") && tmuxFormatSafeValue(f[3]) {
		tty = f[3]
	}
	return tmuxPopup{
		socket: socket, instance: f[0], session: session, tty: tty, client: f[2],
		window: f[6], pane: f[7], pid: f[8], serverPID: server, direct: true,
	}, nil
}

func tmuxPickerJob(jobs string, pid int) bool {
	suffix := fmt.Sprintf(", pid=%d, status=0]", pid)
	for line := range strings.SplitSeq(jobs, "\n") {
		if strings.HasPrefix(line, "Job ") && strings.HasSuffix(line, suffix) {
			return true
		}
	}
	return false
}

const tmuxPopupFormat = "#{pid}:#{start_time} #{session_id} #{session_attached} #{session_attached_list} " +
	"#{session_grouped} #{?@ax_viewer,1,0} #{window_id} #{pane_id} #{pane_pid} #{pane_dead} #{pane_active} #{window_active} #{window_linked}"

const tmuxCrossSessionFormat = "#{pid}:#{start_time} #{session_id} #{session_attached} " +
	"#{session_grouped} #{?@ax_viewer,1,0} #{window_id} #{pane_id} #{pane_pid} #{pane_dead} #{pane_active} #{window_active} #{window_linked}"

func tmuxPopupClient(socket, session string) (tmuxPopup, error) {
	out, err := tmuxOutput("-N", "-S", socket, "list-clients", "-t", session, "-F",
		tmuxPopupFormat+" #{client_pid} #{client_tty} #{client_control_mode} #{client_readonly}")
	f := strings.Fields(out)
	if err != nil || len(f) != 17 || !isValidTmuxInstance(f[0]) || f[1] != session || f[2] != "1" ||
		!strings.HasPrefix(f[3], "/dev/") || !tmuxFormatSafeValue(f[3]) || f[4] != "0" || f[5] != "0" ||
		!isValidTmuxID(f[6], '@') || !isValidTmuxID(f[7], '%') || !isDigits(f[8]) ||
		f[9] != "0" || f[10] != "1" || f[11] != "1" || f[12] != "0" || f[14] != f[3] || f[15] != "0" || f[16] != "0" {
		return tmuxPopup{}, errTmuxPicker
	}
	pid, _ := strconv.Atoi(f[13])
	if client := viewerProcess(pid); pid <= 1 || !client.foreground || client.tty == 0 || client.tty == viewerProcess(os.Getpid()).tty {
		return tmuxPopup{}, errTmuxPicker
	}
	return tmuxPopup{socket: socket, instance: f[0], session: session, tty: f[3], client: f[13], window: f[6], pane: f[7], pid: f[8]}, nil
}

func (s tmuxPopup) target() string { return s.session + ":" + s.window + "." + s.pane }

func (s tmuxPopup) guard(paneActive, windowActive string) string {
	if s.direct && s.tty == "" {
		return fmt.Sprintf("#{==:%s,%s %s 0 0 %s %s %s 0 %s %s 0}", tmuxDirectFormat,
			s.instance, s.session, s.window, s.pane, s.pid, paneActive, windowActive)
	}
	return fmt.Sprintf("#{==:%s,%s %s 1 %s 0 0 %s %s %s 0 %s %s 0}", tmuxPopupFormat,
		s.instance, s.session, s.tty, s.window, s.pane, s.pid, paneActive, windowActive)
}

func (s tmuxPopup) crossSessionGuard(paneActive, windowActive string) string {
	return fmt.Sprintf("#{==:%s,%s %s 0 0 0 %s %s %s 0 %s %s 0}", tmuxCrossSessionFormat,
		s.instance, s.session, s.window, s.pane, s.pid, paneActive, windowActive)
}

func (s tmuxPopup) checkSource() (tmuxPopup, error) {
	if s.direct {
		return readTmuxDirect()
	}
	return readTmuxPopup()
}

func (s tmuxPopup) checkFocused(dst tmuxPopup) error {
	if !s.direct {
		now, err := tmuxPopupClient(s.socket, dst.session)
		now.serverPID = s.serverPID
		if err != nil || now != dst {
			return errTmuxPicker
		}
		return nil
	}
	if s.tty != "" {
		out, err := tmuxOutput("-N", "-S", s.socket, "display-message", "-p", "-t", dst.session, tmuxPopupFormat)
		want := fmt.Sprintf("%s %s 1 %s 0 0 %s %s %s 0 1 1 0", dst.instance, dst.session, s.tty, dst.window, dst.pane, dst.pid)
		if err != nil || out != want {
			return errTmuxPicker
		}
		return nil
	}
	out, err := tmuxOutput("-N", "-S", s.socket, "display-message", "-p", "-t", dst.session, tmuxDirectFormat)
	want := fmt.Sprintf("%s %s 0 0 %s %s %s 0 1 1 0", dst.instance, dst.session, dst.window, dst.pane, dst.pid)
	if err != nil || out != want {
		return errTmuxPicker
	}
	return nil
}

// The unique attached tty and active source are conditions on each mutation
// in the server's command queue. Never use an implicit client or switch-client.
func (s tmuxPopup) run(command string) (string, error) {
	return tmuxOutput("-N", "-S", s.socket, "if-shell", "-F", "-t", s.target(), s.guard("1", "1"), command, "display-message -p rejected")
}

// VisitTmuxManaged visits the selected run in the invoking client only.
// A claimed popup never falls back to joining inside its temporary terminal.
func VisitTmuxManaged(m Multiplexer, id, run string, host config.Host, verifyPeer PopupPeer) (bool, error) {
	if !TmuxPicker() {
		return false, nil
	}
	m, _ = unwrapCompositeMember(m, "tmux")
	switch m.(type) {
	case tmux, *probedTmux:
	default:
		return true, errTmuxPicker
	}
	s, err := tmuxPickerSource()
	if err != nil {
		return true, err
	}
	return true, s.openManaged(id, run, host, verifyPeer)
}

func visitTmuxManagedResume(m Multiplexer, start func() (broker.Info, error)) (bool, broker.Info, error) {
	if !TmuxPicker() {
		return false, broker.Info{}, nil
	}
	m, _ = unwrapCompositeMember(m, "tmux")
	switch m.(type) {
	case tmux, *probedTmux:
	default:
		return true, broker.Info{}, errTmuxPicker
	}
	s, err := tmuxPickerSource()
	if err != nil {
		return true, broker.Info{}, err
	}
	info, err := start()
	if errors.Is(err, ErrResumeNotManaged) {
		return false, broker.Info{}, nil
	}
	if err != nil {
		return true, broker.Info{}, err
	}
	visit, err := managedPopupCommand(info.ID, info.RunID, config.Host{}, nil)
	if err != nil {
		return true, info, fmt.Errorf("Session %s resumed but viewer was not confirmed; inspect before retrying: %w", info.ID, err)
	}
	return true, info, s.openManagedVisit(visit)
}

// VisitTmuxSSHPopup reuses an existing verified tmux SSH viewer across
// reachable same-client sessions first, and only if unopened hands a verified
// stopped peer SSH attach off to an idle zsh split behind a tmux display-popup.
// Otherwise it returns (false, nil) so OpenSessionWindow opens a new window in
// the calling session.
func VisitTmuxSSHPopup(m Multiplexer, key, dir, command, endpoint string) (bool, error) {
	popup := TmuxPicker()
	if !popup && DetectedName() != "tmux" {
		return false, nil
	}
	m, _ = unwrapCompositeMember(m, "tmux")
	switch m.(type) {
	case tmux, *probedTmux:
	default:
		if popup {
			return true, errTmuxPicker
		}
		return false, nil
	}
	var s tmuxPopup
	var err error
	if popup {
		s, err = tmuxPickerSource()
		if err != nil {
			return true, err
		}
	} else {
		s, err = readTmuxDirect()
		if err != nil {
			return false, nil
		}
	}
	a, err := verifiedSSHAttach("tmux", key, dir, command, endpoint)
	if err != nil {
		if strings.Contains(err.Error(), "require an SSH transport") {
			return false, nil
		}
		if popup {
			return true, err
		}
		return false, nil
	}
	var handled bool
	lockErr := axdir.WithLock(filepath.Join(axdir.State("locations"), "tmux-ssh.lock"), func() error {
		if reused, rerr := s.reuseSSHViewer(a, key, endpoint); reused || rerr != nil {
			handled = true
			return rerr
		}
		if !popup {
			return nil
		}
		req, ok := prepareSplitPeerAttach(a)
		if !ok {
			return nil
		}
		panes, perr := s.windowPanes()
		if perr != nil {
			handled = true
			return perr
		}
		if len(panes) < 2 {
			return nil
		}
		rootPID, perr := strconv.Atoi(s.pid)
		if perr != nil || rootPID <= 1 || viewerProcess(rootPID).parent != s.serverPID {
			handled = true
			return errTmuxPicker
		}
		fgPID := viewerProcess(rootPID).tpgid
		if fgPID <= 1 {
			return nil
		}
		h, viewerPID, serr := trySplitPeerAttach(splitOrigin{
			Mux:     "tmux",
			Server:  fmt.Sprintf("%s,%d", s.socket, s.serverPID),
			Origin:  s.pane,
			RootPID: rootPID,
			FgPID:   fgPID,
		}, req, splitHandoffHooks{
			Revalidate: func() error {
				if now, err := readTmuxPopup(); err != nil || now != s {
					return errTmuxPicker
				}
				nowPanes, err := s.windowPanes()
				if err != nil || !slices.Equal(panes, nowPanes) {
					return errViewerChanged
				}
				if viewerProcess(rootPID).parent != s.serverPID || viewerProcess(rootPID).tpgid != fgPID {
					return errViewerChanged
				}
				return nil
			},
			Confirm: func(viewerPID int) error {
				if now, err := readTmuxPopup(); err != nil || now != s {
					return fmt.Errorf("tmux popup or split changed; inspect pane %s before retrying", s.pane)
				}
				out, err := s.run("display-message -p -t " + tmuxQuoteArg(s.target()) + " '#{pane_pid} #{pane_dead}'")
				if err != nil || out != s.pid+" 0" || viewerProcess(rootPID).parent != s.serverPID || viewerProcess(rootPID).tpgid != viewerPID {
					return fmt.Errorf("cannot verify viewer in tmux split %s; inspect before retrying", s.pane)
				}
				return nil
			},
		})
		handled = h
		if h && serr == nil && viewerPID > 1 {
			if started := live.ProcessStartedAt(viewerPID); !started.IsZero() {
				_ = axdir.WriteJSON(sshViewerPath("tmux", s.instance, key, endpoint), sshViewer{
					Key: key, Endpoint: endpoint, Block: s.pane, PID: viewerPID, Started: started,
				})
			}
		}
		return serr
	})
	return handled, lockErr
}

func (s tmuxPopup) reuseSSHViewer(a sshAttach, key, endpoint string) (bool, error) {
	path := sshViewerPath("tmux", s.instance, key, endpoint)
	var v sshViewer
	if err := axdir.ReadJSON(path, &v); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("read tmux SSH viewer: %w", err)
	}
	if v.Key != key || v.Endpoint != endpoint || v.PID <= 1 || v.Started.IsZero() || !isValidTmuxID(v.Block, '%') {
		return false, nil
	}
	out, err := s.run("list-panes -a -f '#{==:#{pane_dead},0}' -F '#{session_id} #{session_attached} #{session_grouped} #{?@ax_viewer,1,0} #{window_id} #{pane_id} #{pane_pid} #{pane_active} #{window_active} #{window_linked}'")
	if err != nil || out == "" || out == "rejected" {
		return false, errTmuxPicker
	}
	var dst tmuxPopup
	var root int
	var paneActive, windowActive string
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 10 || !isValidTmuxID(f[0], '$') || !isDigits(f[1]) ||
			(f[2] != "0" && f[2] != "1") || (f[3] != "0" && f[3] != "1") ||
			!isValidTmuxID(f[4], '@') || !isValidTmuxID(f[5], '%') ||
			(f[7] != "0" && f[7] != "1") || (f[8] != "0" && f[8] != "1") || (f[9] != "0" && f[9] != "1") {
			return false, errTmuxPicker
		}
		if f[5] != v.Block {
			continue
		}
		sameSession := f[0] == s.session
		if !sameSession && (s.tty == "" || f[1] != "0" || f[2] != "0" || f[3] != "0" || f[9] != "0") {
			continue
		}
		if sameSession && s.direct && f[5] == s.pane {
			continue
		}
		if sameSession && f[9] == "1" {
			return false, errTmuxPicker
		}
		child, err := strconv.Atoi(f[6])
		if err != nil || child <= 1 {
			return false, errTmuxPicker
		}
		dst = s
		dst.session, dst.window, dst.pane, dst.pid = f[0], f[4], f[5], f[6]
		root, paneActive, windowActive = child, f[7], f[8]
		break
	}
	if root <= 1 {
		return false, nil
	}
	owns := func() (bool, error) {
		if viewerProcess(root).parent != s.serverPID {
			return false, nil
		}
		if root != v.PID {
			fg := viewerProcess(root).tpgid
			if fg != v.PID {
				return false, nil
			}
			if _, _, ok := verifyOriginShellProcess(root, fg); !ok {
				return false, nil
			}
		}
		started, args := live.ProcessStartedAt(v.PID), processArgvFn(v.PID)
		p := viewerProcess(v.PID)
		if !started.IsZero() && len(args) != 0 {
			return started.Equal(v.Started) && a.matches(args) && p.foreground && p.tty != 0, nil
		}
		if proc, err := os.FindProcess(v.PID); err == nil {
			defer proc.Release()
			if errors.Is(proc.Signal(syscall.Signal(0)), os.ErrProcessDone) {
				return false, nil
			}
		}
		return false, errors.New("cannot verify the tmux SSH foreground process; refresh Sessions")
	}
	if ok, err := owns(); err != nil {
		return true, err
	} else if !ok {
		return false, nil
	}
	if now, err := s.checkSource(); err != nil || now != s {
		return true, errTmuxPicker
	}
	if err := s.focusTarget(dst, paneActive, windowActive); err != nil {
		return true, err
	}
	if ok, err := owns(); err != nil {
		return true, err
	} else if !ok {
		return true, errViewerChanged
	}
	return true, nil
}

func reuseTmuxDirectSSH(m Multiplexer, key, dir, command, endpoint string) (bool, error) {
	if TmuxPicker() || DetectedName() != "tmux" {
		return false, nil
	}
	m, _ = unwrapCompositeMember(m, "tmux")
	switch m.(type) {
	case tmux, *probedTmux:
	default:
		return false, nil
	}
	s, err := readTmuxDirect()
	if err != nil {
		return false, nil
	}
	a, err := verifiedSSHAttach("tmux", key, dir, command, endpoint)
	if err != nil {
		if strings.Contains(err.Error(), "require an SSH transport") {
			return false, nil
		}
		return true, err
	}
	var reused bool
	lockErr := axdir.WithLock(filepath.Join(axdir.State("locations"), "tmux-ssh.lock"), func() error {
		var rerr error
		reused, rerr = s.reuseSSHViewer(a, key, endpoint)
		return rerr
	})
	return reused, lockErr
}

func recordTmuxDirectSSH(m Multiplexer, key, dir, command, endpoint string) {
	if TmuxPicker() || DetectedName() != "tmux" || endpoint == "" {
		return
	}
	m, _ = unwrapCompositeMember(m, "tmux")
	switch m.(type) {
	case tmux, *probedTmux:
	default:
		return
	}
	if _, err := verifiedSSHAttach("tmux", key, dir, command, endpoint); err != nil {
		return
	}
	s, err := readTmuxDirect()
	if err != nil {
		return
	}
	pid := os.Getpid()
	started := live.ProcessStartedAt(pid)
	if pid <= 1 || started.IsZero() {
		return
	}
	_ = axdir.WithLock(filepath.Join(axdir.State("locations"), "tmux-ssh.lock"), func() error {
		return axdir.WriteJSON(sshViewerPath("tmux", s.instance, key, endpoint), sshViewer{
			Key: key, Endpoint: endpoint, Block: s.pane, PID: pid, Started: started,
		})
	})
}

func (s tmuxPopup) focusTarget(dst tmuxPopup, paneActive, windowActive string) error {
	if dst == s {
		return nil
	}
	var cmds []string
	if paneActive == "0" {
		cmds = append(cmds, "select-pane -Z -t "+tmuxQuoteArg(dst.target()))
	}
	if (dst.session == s.session && dst.window != s.window) || (dst.session != s.session && windowActive == "0") {
		cmds = append(cmds, "select-window -t "+tmuxQuoteArg(dst.session+":"+dst.window))
	}
	guard := dst.guard(paneActive, windowActive)
	if dst.session != s.session {
		cmds = append(cmds, "switch-client -c "+tmuxQuoteArg(s.tty)+" -t "+tmuxQuoteArg(dst.session))
		guard = dst.crossSessionGuard(paneActive, windowActive)
	}
	return s.focus(dst, guard, strings.Join(cmds, " ; "))
}

// list-panes -a walks reachable same-client sessions on this server: first the
// invoking session, then any unattached non-grouped, non-viewer session when
// this caller owns a verified sole attached client. Sessions with another
// attached client are skipped so we never touch another client's viewer.
func (s tmuxPopup) reuseManaged(visit *popupVisit) (bool, error) {
	// Retained dead panes can have an empty pane_pid. Filter before parsing.
	out, err := s.run("list-panes -a -f '#{==:#{pane_dead},0}' -F '#{session_id} #{session_attached} #{session_grouped} #{?@ax_viewer,1,0} #{window_id} #{pane_id} #{pane_pid} #{pane_active} #{window_active} #{window_linked}'")
	if err != nil || out == "" || out == "rejected" {
		return false, errTmuxPicker
	}
	var dst tmuxPopup
	var root, pid, bestRank int
	var paneActive, windowActive string
	var linked bool
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 10 || !isValidTmuxID(f[0], '$') || !isDigits(f[1]) ||
			(f[2] != "0" && f[2] != "1") || (f[3] != "0" && f[3] != "1") ||
			!isValidTmuxID(f[4], '@') || !isValidTmuxID(f[5], '%') ||
			(f[7] != "0" && f[7] != "1") || (f[8] != "0" && f[8] != "1") || (f[9] != "0" && f[9] != "1") {
			return false, errTmuxPicker
		}
		sameSession := f[0] == s.session
		if !sameSession {
			// Only unattached, ungrouped, non-viewer, non-linked sessions are
			// reachable by switching our sole attached client.
			if s.tty == "" || f[1] != "0" || f[2] != "0" || f[3] != "0" || f[9] != "0" {
				continue
			}
		} else if s.direct && f[5] == s.pane {
			continue
		}
		child, err := strconv.Atoi(f[6])
		if err != nil || child <= 1 {
			return false, errTmuxPicker
		}
		match := visit.match(child)
		if match == 0 {
			continue
		}
		if match < 0 || viewerProcess(child).parent != s.serverPID {
			return false, errViewerChanged
		}
		if sameSession && f[9] == "1" {
			linked = true
			continue
		}
		rank := 1
		switch {
		case sameSession && f[4] == s.window && f[5] == s.pane:
			rank = 6
		case sameSession && f[4] == s.window:
			rank = 5
		case sameSession:
			rank = 4
		case f[8] == "1" && f[7] == "1":
			rank = 3
		case f[8] == "1":
			rank = 2
		}
		if rank <= bestRank {
			continue
		}
		bestRank = rank
		dst = s
		dst.session, dst.window, dst.pane, dst.pid = f[0], f[4], f[5], f[6]
		root, pid, paneActive, windowActive = child, match, f[7], f[8]
		if rank == 6 {
			break
		}
	}
	if pid == 0 {
		if linked {
			return false, errTmuxPicker
		}
		return false, nil
	}
	if err := visit.confirm(root, pid); err != nil {
		return true, err
	}
	if now, err := s.checkSource(); err != nil || now != s {
		return true, errTmuxPicker
	}
	if err := s.focusTarget(dst, paneActive, windowActive); err != nil {
		return true, err
	}
	return true, visit.confirm(root, pid)
}

// Check both Targets in the server's command queue before changing focus.
func (s tmuxPopup) focus(dst tmuxPopup, guard, command string) error {
	out, err := s.run("if-shell -F -t " + tmuxQuoteArg(dst.target()) + " " + tmuxQuoteArg(guard) + " " + tmuxQuoteArg(command) + " 'display-message -p rejected'")
	if err != nil || out != "" || s.checkFocused(dst) != nil {
		return fmt.Errorf("tmux focus not confirmed; inspect window %s before retrying", dst.window)
	}
	return nil
}

func (s tmuxPopup) windowPanes() ([]string, error) {
	out, err := s.run("list-panes -t " + tmuxQuoteArg(s.session+":"+s.window) +
		" -f '#{==:#{pane_dead},0}' -F '#{pane_id} #{pane_pid}'")
	if err != nil || out == "" || out == "rejected" {
		return nil, errTmuxPicker
	}
	var panes []string
	foundOrigin := false
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || !isValidTmuxID(f[0], '%') || !isDigits(f[1]) {
			return nil, errTmuxPicker
		}
		if f[0] == s.pane {
			if f[1] != s.pid {
				return nil, errTmuxPicker
			}
			foundOrigin = true
		}
		panes = append(panes, f[0]+" "+f[1])
	}
	if !foundOrigin {
		return nil, errTmuxPicker
	}
	return panes, nil
}

func (s tmuxPopup) openManaged(id, run string, host config.Host, verifyPeer PopupPeer) error {
	visit, err := managedPopupCommand(id, run, host, verifyPeer)
	if err != nil {
		return err
	}
	return s.openManagedVisit(visit)
}

func (s tmuxPopup) openManagedVisit(visit *popupVisit) error {
	if found, err := s.reuseManaged(visit); found || err != nil {
		return err
	}
	if !s.direct {
		panes, err := s.windowPanes()
		if err != nil {
			return err
		}
		if len(panes) >= 2 {
			rootPID, err := strconv.Atoi(s.pid)
			if err != nil || rootPID <= 1 || viewerProcess(rootPID).parent != s.serverPID {
				return errTmuxPicker
			}
			fgPID := viewerProcess(rootPID).tpgid
			if fgPID > 1 {
				handled, err := trySplitHandoff(splitOrigin{
					Mux:     "tmux",
					Server:  fmt.Sprintf("%s,%d", s.socket, s.serverPID),
					Origin:  s.pane,
					RootPID: rootPID,
					FgPID:   fgPID,
				}, visit, splitHandoffHooks{
					Revalidate: func() error {
						if now, err := readTmuxPopup(); err != nil || now != s {
							return errTmuxPicker
						}
						nowPanes, err := s.windowPanes()
						if err != nil || !slices.Equal(panes, nowPanes) {
							return errViewerChanged
						}
						if viewerProcess(rootPID).parent != s.serverPID || viewerProcess(rootPID).tpgid != fgPID {
							return errViewerChanged
						}
						return nil
					},
					Confirm: func(viewerPID int) error {
						if now, err := readTmuxPopup(); err != nil || now != s {
							return fmt.Errorf("tmux popup or split changed; inspect pane %s before retrying", s.pane)
						}
						out, err := s.run("display-message -p -t " + tmuxQuoteArg(s.target()) + " '#{pane_pid} #{pane_dead}'")
						if err != nil || out != s.pid+" 0" || viewerProcess(rootPID).parent != s.serverPID || viewerProcess(rootPID).tpgid != viewerPID {
							return fmt.Errorf("cannot verify viewer in tmux split %s; inspect before retrying", s.pane)
						}
						return nil
					},
				})
				if handled {
					return err
				}
			}
		}
	}
	return s.createManagedWindow(visit)
}

func (s tmuxPopup) createManagedWindow(visit *popupVisit) error {
	argv, owner := visit.argv, visit.owner
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	// Pass argv directly, not a shell command. tmux supplies TMUX and the
	// new TMUX_PANE; never copy the launcher's origin or harness identity.
	var command strings.Builder
	command.WriteString("new-window -dP -F '#{session_id} #{window_id} #{pane_id} #{pane_pid}' -t " + tmuxQuoteArg(s.session+":") + " -c " + tmuxQuoteArg(tmuxLiteralName(dir)))
	for _, key := range []string{"HOME", "AX_CONFIG", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		command.WriteString(" -e " + tmuxQuoteArg(key+"="+os.Getenv(key)))
	}
	for _, key := range []string{"AX_ORIGIN_TMUX_PANE", "AX_ORIGIN_TERN_PANE", "AX_SESSION_ID", "AX_MANAGED_RUN_ID", "AX_REX_ORIGIN", "AX_REX_ORIGIN_SESSION", "AX_REX_ORIGIN_WINDOW", "AX_REX_CLIENT"} {
		command.WriteString(" -e " + key + "=")
	}
	command.WriteString(" -e " + tmuxQuoteArg("AX_PENDING_VISIT="+owner.RunID) + " --")
	for _, arg := range argv {
		command.WriteString(" " + tmuxQuoteArg(arg))
	}
	if now, err := s.checkSource(); err != nil || now != s {
		return errTmuxPicker
	}
	if err := visit.checkCreation(); err != nil {
		return err
	}
	out, err := s.run(command.String())
	f := strings.Fields(out)
	if err != nil || len(f) != 4 || f[0] != s.session || !isValidTmuxID(f[1], '@') || f[1] == s.window ||
		!isValidTmuxID(f[2], '%') || f[2] == s.pane || !isDigits(f[3]) || f[3] == s.pid {
		return errors.New("tmux popup source or new window not confirmed; inspect windows before retrying")
	}
	dst := s
	dst.window, dst.pane, dst.pid = f[1], f[2], f[3]
	child, _ := strconv.Atoi(dst.pid)
	pid := waitPopupExec(argv, func() (int, int) {
		out, err := s.run("display-message -p -t " + tmuxQuoteArg(dst.target()) + " '#{pane_pid} #{pane_dead}'")
		if err != nil || out != dst.pid+" 0" || viewerProcess(child).parent != s.serverPID {
			return 0, 0
		}
		return child, child
	})
	if pid <= 1 || slices.Contains(owner.Clients, pid) {
		return fmt.Errorf("cannot verify viewer in new tmux window %s; inspect before retrying", dst.window)
	}
	viewer := func() bool {
		p := viewerProcess(pid)
		return pid > 1 && p.parent == s.serverPID && p.foreground && p.tty != 0 && slices.Equal(processArgvFn(pid), argv)
	}
	if err := visit.waitClient(pid); err != nil {
		return fmt.Errorf("inspect new tmux window %s before retrying: %w", dst.window, err)
	}
	if now, err := s.checkSource(); err != nil || now != s || !viewer() {
		return fmt.Errorf("tmux popup or viewer changed; inspect window %s before retrying", dst.window)
	}
	guard := "#{&&:" + dst.guard("1", "0") + ",#{==:#{window_panes},1}}"
	focus := "select-window -t " + tmuxQuoteArg(dst.session+":"+dst.window)
	if err := s.focus(dst, guard, focus); err != nil {
		return err
	}
	if !viewer() {
		return fmt.Errorf("tmux focus not confirmed; inspect window %s before retrying", dst.window)
	}
	return visit.confirm(pid, pid)
}
