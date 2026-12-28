//go:build darwin || linux

package mux

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
)

const (
	splitHandoffProto     = "AX-SPLIT-HANDOFF-1"
	splitHandoffDialWait  = 500 * time.Millisecond
	splitHandoffIOWait    = 1500 * time.Millisecond
	splitHandoffClientMax = 3 * time.Second
)

var (
	errSplitHandoffRejected = errors.New("split shell rejected handoff; inspect split and reopen AgentSwitch")
	errSplitHandoffUnclear  = errors.New("split handoff not confirmed; inspect split before retrying")
)

type splitOrigin struct {
	Mux     string // "rex", "tern", "tmux"
	Server  string // rex endpoint, tern socket, tmux "<socket>,<server_pid>"
	Window  string // tern window key; empty for rex and tmux
	Origin  string // native block/pane ID
	RootPID int    // native pane/block root child PID
	FgPID   int    // origin foreground shell PID
}

type splitHandoffHooks struct {
	// Revalidate runs after the shell replies READY and before COMMIT is sent.
	// Any error sends ABORT and fails closed without retrying.
	Revalidate func() error
	// Confirm runs after the new managed client joins the broker.
	Confirm func(viewerPID int) error
}

type splitPeerAttach struct {
	host     config.Host
	id       string
	mode     string // "clean" or "args"
	endpoint string
	argv     []string
}

// SplitHandoffDir returns the private per-user, per-AX-state-root directory
// for cooperative idle shell handoff sockets. Keep paths short for Darwin's
// 104-byte sun_path limit.
func SplitHandoffDir(create bool) (string, error) {
	root, err := filepath.Abs(axdir.StatePath())
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(root))
	dir := fmt.Sprintf("/tmp/ax-sh-%d-%x", os.Geteuid(), sum[:12])
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.IsDir() || st.Mode().Perm() != 0700 || int(sys.Uid) != os.Geteuid() {
		return "", errors.New("insecure AgentSwitch split handoff directory")
	}
	return dir, nil
}

func validSplitID(id string) bool {
	if len(id) == 0 || len(id) > 128 || id[0] == '-' || axdir.ValidateSessionID(id) != nil {
		return false
	}
	for i := range len(id) {
		if id[i] < 0x20 || id[i] == 0x7f {
			return false
		}
	}
	return true
}

func validSplitHex(val string, wantLen int) bool {
	if len(val) != wantLen {
		return false
	}
	for i := range len(val) {
		c := val[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validSplitRun(run string) bool { return validSplitHex(run, 32) }

func validSplitEndpoint(ep string) bool { return validSplitHex(ep, 16) }

func validSplitMode(mode string) bool { return mode == "clean" || mode == "args" }

func validSplitHost(name string) bool {
	if len(name) == 0 || len(name) > 128 || name[0] == '-' || hostreg.ValidateName(name) != nil {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if c <= 0x20 || c == 0x7f || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}

func lookupSplitPeerHost(hostName, endpoint string) (config.Host, error) {
	if !validSplitHost(hostName) || !validSplitEndpoint(endpoint) {
		return config.Host{}, errSplitHandoffRejected
	}
	cfg, err := config.Load()
	if err != nil {
		return config.Host{}, err
	}
	h, ok := findHost(hostreg.Merge(cfg.Hosts), hostName)
	if !ok || HostTransportUsesRelativePaths(h) || RemoteEndpointTag(h) != endpoint {
		return config.Host{}, errSplitHandoffRejected
	}
	return h, nil
}

func resolvePeerSSHFields(h config.Host) ([]string, error) {
	fields, ssh, err := h.TransportFields(true)
	if err != nil {
		return nil, err
	}
	if !ssh {
		return nil, errors.New("peer split handoff requires a direct SSH transport")
	}
	bin, err := exec.LookPath(fields[0])
	if err != nil {
		return nil, err
	}
	fields[0], err = filepath.Abs(bin)
	if err != nil {
		return nil, err
	}
	return fields, nil
}

func resolvePeerPopupViewArgv(h config.Host, id, run, source, endpoint string) ([]string, error) {
	if !validSplitID(id) || !validSplitRun(run) || !broker.ValidPopupSource(source) || !validSplitEndpoint(endpoint) {
		return nil, errSplitHandoffRejected
	}
	scope := sha256.Sum256([]byte(h.Name + "\x00" + endpoint))
	if hex.EncodeToString(scope[:16]) != source[:32] {
		return nil, errSplitHandoffRejected
	}
	fields, err := resolvePeerSSHFields(h)
	if err != nil {
		return nil, err
	}
	words := h.AXWords("__ax_view", id, run)
	if pin, ok := remoteAttachIdentity(words, h, id); !ok || pin != run {
		return nil, errViewerChanged
	}
	return append(fields, h.AXWords("__ax_view", id, run, source)...), nil
}

func resolvePeerAttachArgv(h config.Host, id, mode string) ([]string, error) {
	if !validSplitID(id) || !validSplitMode(mode) {
		return nil, errSplitHandoffRejected
	}
	fields, err := resolvePeerSSHFields(h)
	if err != nil {
		return nil, err
	}
	attach := []string{"attach", id}
	if mode == "clean" {
		attach = append(attach, "--args", "")
	}
	words := h.SSHPeerAXWords(fields, attach...)
	if pin, ok := remoteAttachIdentity(words, h, id); !ok || pin != "" {
		return nil, errSplitHandoffRejected
	}
	return append(fields, words...), nil
}

func peerSplitEnv() []string {
	env := shell.MergeEnv(os.Environ(), nil,
		"AX_SESSION_ID", "AX_OMP_RESUME_FILE", "AX_MANAGED_RUN_ID", "AX_PENDING_VISIT",
		"AX_ORIGIN_TMUX_PANE", "AX_ORIGIN_TERN_PANE",
		"AX_REX_ORIGIN", "AX_REX_ORIGIN_SESSION", "AX_REX_ORIGIN_WINDOW", "AX_REX_CLIENT",
	)
	if os.Getenv("TERM_PROGRAM") == "tern" {
		env = shell.MergeEnv(env, []string{"TERM=xterm-256color"})
	}
	return env
}

// ExecPeerPopupView is the fixed AX protocol action invoked by ax.zsh for a
// cooperative peer live managed split handoff. It revalidates the local host
// configuration and endpoint fingerprint before exec'ing SSH directly.
func ExecPeerPopupView(hostName, id, run, source, endpoint string) error {
	h, err := lookupSplitPeerHost(hostName, endpoint)
	if err != nil {
		return err
	}
	argv, err := resolvePeerPopupViewArgv(h, id, run, source, endpoint)
	if err != nil {
		return err
	}
	return syscall.Exec(argv[0], argv, peerSplitEnv())
}

// ExecPeerSplitAttach is the fixed AX protocol action invoked by ax.zsh for a
// cooperative peer stopped history split resume. It revalidates the local host
// configuration and endpoint fingerprint before exec'ing SSH directly.
func ExecPeerSplitAttach(hostName, id, mode, endpoint string) error {
	h, err := lookupSplitPeerHost(hostName, endpoint)
	if err != nil {
		return err
	}
	argv, err := resolvePeerAttachArgv(h, id, mode)
	if err != nil {
		return err
	}
	return syscall.Exec(argv[0], argv, peerSplitEnv())
}

func prepareSplitPeerAttach(a sshAttach) (splitPeerAttach, bool) {
	if HostTransportUsesRelativePaths(a.host) || !validSplitHost(a.host.Name) || !validSplitID(a.id) {
		return splitPeerAttach{}, false
	}
	endpoint := RemoteEndpointTag(a.host)
	if !validSplitEndpoint(endpoint) {
		return splitPeerAttach{}, false
	}
	tail := a.argv[len(a.fields):]
	mode := ""
	switch {
	case slices.Equal(tail, a.host.SSHPeerAXWords(a.fields, "attach", a.id, "--args", "")) ||
		slices.Equal(tail, a.host.AXWords("attach", a.id, "--args", "")):
		mode = "clean"
	case slices.Equal(tail, a.host.SSHPeerAXWords(a.fields, "attach", a.id)) ||
		slices.Equal(tail, a.host.AXWords("attach", a.id)):
		mode = "args"
	default:
		return splitPeerAttach{}, false
	}
	argv, err := resolvePeerAttachArgv(a.host, a.id, mode)
	if err != nil {
		return splitPeerAttach{}, false
	}
	return splitPeerAttach{host: a.host, id: a.id, mode: mode, endpoint: endpoint, argv: argv}, true
}

// verifySelfInRootProcess proves the current process is the foreground user
// process on the exact same controlling TTY as rootPID, with every
// intermediate ancestor owned by the calling user (or Darwin /usr/bin/login).
func verifySelfInRootProcess(rootPID int) bool {
	self := os.Getpid()
	if rootPID <= 1 || self <= 1 {
		return false
	}
	uid := os.Geteuid()
	root := viewerProcess(rootPID)
	if root.tty == 0 {
		return false
	}
	fg := viewerProcess(self)
	if fg.tty != root.tty || !fg.foreground || fg.uid != uid {
		return false
	}
	for cur, p, depth := self, fg, 0; cur != rootPID; depth++ {
		if depth >= 16 || p.parent <= 1 || p.tty != root.tty {
			return false
		}
		cur = p.parent
		p = viewerProcess(cur)
		if p.tty != root.tty {
			return false
		}
		if cur == rootPID {
			if p.uid != uid && !isDarwinLoginRoot(rootPID, uid) {
				return false
			}
		} else if p.uid != uid {
			return false
		}
	}
	return true
}

// verifyOriginShellProcess proves fgPID is a foreground user process on the
// exact same controlling TTY as rootPID, with every intermediate ancestor
// owned by the calling user (or macOS stock /usr/bin/login at rootPID).
func verifyOriginShellProcess(rootPID, fgPID int) (int64, time.Time, bool) {
	if rootPID <= 1 || fgPID <= 1 || fgPID == os.Getpid() {
		return 0, time.Time{}, false
	}
	uid := os.Geteuid()
	root := viewerProcess(rootPID)
	if root.tty == 0 {
		return 0, time.Time{}, false
	}
	fg := viewerProcess(fgPID)
	if fg.tty != root.tty || !fg.foreground || fg.uid != uid {
		return 0, time.Time{}, false
	}
	for cur, p, depth := fgPID, fg, 0; cur != rootPID; depth++ {
		if depth >= 16 || p.parent <= 1 || p.tty != root.tty {
			return 0, time.Time{}, false
		}
		cur = p.parent
		p = viewerProcess(cur)
		if p.tty != root.tty {
			return 0, time.Time{}, false
		}
		if cur == rootPID {
			if p.uid != uid && !isDarwinLoginRoot(rootPID, uid) {
				return 0, time.Time{}, false
			}
		} else if p.uid != uid {
			return 0, time.Time{}, false
		}
	}
	started := live.ProcessStartedAt(fgPID)
	if started.IsZero() {
		return 0, time.Time{}, false
	}
	return root.tty, started, true
}

func writeSplitLines(w io.Writer, lines ...string) error {
	var b strings.Builder
	for _, line := range lines {
		if strings.ContainsAny(line, "\r\n\x00") {
			return errSplitHandoffRejected
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func readSplitLine(r *bufio.Reader) (string, error) {
	line, isPrefix, err := r.ReadLine()
	if err != nil {
		return "", err
	}
	if isPrefix || len(line) > 64 {
		return "", errSplitHandoffUnclear
	}
	return string(line), nil
}

// probeSplitHandoff executes Phase 1 (verify origin shell, dial private
// socket, authenticate peer creds, send PROBE or PROBE_PEER, read
// READY/BUSY/REJECT/REJECT_ORIGIN).
// When peer is true and an older sourced ax.zsh hook replies REJECT to
// PROBE_PEER, a read-only PROBE distinguishes a valid old hook (safe fallback
// without committing) from an origin mismatch (fail closed).
// When it returns (uc, reader, ..., true, nil), the caller owns uc and must
// either send ABORT/close or a fixed commit action and close uc.
func probeSplitHandoff(origin splitOrigin, peer bool) (*net.UnixConn, *bufio.Reader, int64, time.Time, bool, error) {
	if origin.Mux == "" || origin.Origin == "" || origin.RootPID <= 1 || origin.FgPID <= 1 {
		return nil, nil, 0, time.Time{}, false, nil
	}
	originTTY, fgStarted, ok := verifyOriginShellProcess(origin.RootPID, origin.FgPID)
	if !ok {
		return nil, nil, 0, time.Time{}, false, nil
	}
	dir, err := SplitHandoffDir(false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, 0, time.Time{}, false, nil
	}
	if err != nil {
		return nil, nil, 0, time.Time{}, true, err
	}
	sockPath := filepath.Join(dir, strconv.Itoa(origin.FgPID)+".sock")
	st, err := os.Lstat(sockPath)
	if err != nil {
		return nil, nil, 0, time.Time{}, false, nil
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || st.Mode()&os.ModeSocket == 0 || int(sys.Uid) != os.Geteuid() || st.Mode().Perm()&0077 != 0 {
		return nil, nil, 0, time.Time{}, false, nil
	}
	raw, err := net.DialTimeout("unix", sockPath, splitHandoffDialWait)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			if current, statErr := os.Lstat(sockPath); statErr == nil && os.SameFile(st, current) {
				_ = os.Remove(sockPath)
			}
		}
		return nil, nil, 0, time.Time{}, false, nil
	}
	uc, ok := raw.(*net.UnixConn)
	if !ok {
		raw.Close()
		return nil, nil, 0, time.Time{}, false, nil
	}
	peerUID, peerPID, credOK := peerSocketCred(uc)
	if !credOK || peerUID != os.Geteuid() || peerPID != origin.FgPID || !live.ProcessStartedAt(origin.FgPID).Equal(fgStarted) {
		uc.Close()
		return nil, nil, 0, time.Time{}, false, nil
	}

	probeOp := "PROBE"
	if peer {
		probeOp = "PROBE_PEER"
	}
	_ = uc.SetDeadline(time.Now().Add(splitHandoffIOWait))
	if err := writeSplitLines(uc,
		splitHandoffProto,
		probeOp,
		origin.Mux,
		origin.Server,
		origin.Window,
		origin.Origin,
		strconv.Itoa(os.Geteuid()),
		strconv.Itoa(origin.FgPID),
	); err != nil {
		uc.Close()
		return nil, nil, 0, time.Time{}, true, err
	}
	reader := bufio.NewReaderSize(uc, 128)
	reply, err := readSplitLine(reader)
	if err != nil {
		uc.Close()
		return nil, nil, 0, time.Time{}, true, errSplitHandoffUnclear
	}
	switch reply {
	case "BUSY":
		uc.Close()
		return nil, nil, 0, time.Time{}, false, nil
	case "REJECT_ORIGIN":
		uc.Close()
		return nil, nil, 0, time.Time{}, true, errSplitHandoffRejected
	case "REJECT":
		uc.Close()
		if peer {
			// An older sourced ax.zsh only understands PROBE (local VIEW) and
			// replies REJECT to PROBE_PEER. Probe once with PROBE without
			// committing: READY/BUSY proves a valid older hook -> safe fallback;
			// REJECT proves an origin mismatch -> fail closed.
			compatConn, _, _, _, _, compatErr := probeSplitHandoff(origin, false)
			if compatConn != nil {
				_ = compatConn.Close()
			}
			if compatErr != nil {
				return nil, nil, 0, time.Time{}, true, compatErr
			}
			return nil, nil, 0, time.Time{}, false, nil
		}
		return nil, nil, 0, time.Time{}, true, errSplitHandoffRejected
	case "READY":
		return uc, reader, originTTY, fgStarted, true, nil
	default:
		uc.Close()
		return nil, nil, 0, time.Time{}, true, errSplitHandoffUnclear
	}
}

func commitSplitLines(uc *net.UnixConn, reader *bufio.Reader, lines ...string) error {
	_ = uc.SetDeadline(time.Now().Add(splitHandoffIOWait))
	if err := writeSplitLines(uc, lines...); err != nil {
		return errSplitHandoffUnclear
	}
	ack, err := readSplitLine(reader)
	if err != nil {
		return errSplitHandoffUnclear
	}
	if ack != "ACCEPTED" {
		if ack == "BUSY" {
			return errViewerChanged
		}
		if ack == "REJECT" {
			return errSplitHandoffRejected
		}
		return errSplitHandoffUnclear
	}
	_ = uc.Close()
	return nil
}

// trySplitHandoff attempts a cooperative in-place handoff into an idle blank
// zsh prompt in the calling split for both local and direct-SSH peer managed
// visits. It returns (false, nil) only when ineligible, unhooked, or the shell
// reports BUSY before anything is committed, allowing safe fallback to reuse or
// a new tab/window. Any stale, mismatched, or post-commit failure returns
// (true, err) and fails closed without retrying.
func trySplitHandoff(origin splitOrigin, visit *popupVisit, hooks splitHandoffHooks) (bool, error) {
	if visit == nil {
		return false, nil
	}
	peer := visit.peer != nil
	if !peer {
		if !validSplitID(visit.owner.ID) || !validSplitRun(visit.owner.RunID) {
			return false, nil
		}
	} else {
		if HostTransportUsesRelativePaths(visit.host) || !validSplitHost(visit.host.Name) ||
			!validSplitID(visit.id) || !validSplitRun(visit.run) ||
			!broker.ValidPopupSource(visit.source) || !validSplitEndpoint(visit.endpoint) || len(visit.argv) == 0 {
			return false, nil
		}
	}
	uc, reader, originTTY, fgStarted, ready, err := probeSplitHandoff(origin, peer)
	if !ready || err != nil {
		return ready, err
	}
	defer uc.Close()

	// Revalidate origin process, target state, and native mux state before commit.
	abort := func(cause error) (bool, error) {
		_ = uc.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		_ = writeSplitLines(uc, "ABORT")
		return true, cause
	}
	nowTTY, nowStarted, ok := verifyOriginShellProcess(origin.RootPID, origin.FgPID)
	if !ok || nowTTY != originTTY || !nowStarted.Equal(fgStarted) {
		return abort(errViewerChanged)
	}
	var beforeClients []int
	if !peer {
		now, ok := broker.Lookup(visit.owner.ID)
		if !ok || !sameViewerRun(visit.owner, now) {
			return abort(errViewerChanged)
		}
		if err := visit.checkCreation(); err != nil {
			return abort(err)
		}
		beforeClients = slices.Clone(now.Clients)
	} else {
		if _, err := lookupSplitPeerHost(visit.host.Name, visit.endpoint); err != nil {
			return abort(errViewerChanged)
		}
		if err := visit.checkCreation(); err != nil {
			return abort(err)
		}
	}
	if hooks.Revalidate != nil {
		if err := hooks.Revalidate(); err != nil {
			return abort(err)
		}
	}

	// Commit phase: fixed AX-only action. Past this write, fail closed.
	var commitErr error
	if !peer {
		commitErr = commitSplitLines(uc, reader, "VIEW", visit.owner.ID, visit.owner.RunID)
	} else {
		commitErr = commitSplitLines(uc, reader, "PEER_VIEW", visit.host.Name, visit.id, visit.run, visit.source, visit.endpoint)
	}
	if commitErr != nil {
		return true, commitErr
	}

	var viewerPID int
	if !peer {
		viewerPID, err = waitSplitViewer(visit.owner, beforeClients, origin.FgPID, originTTY, fgStarted)
	} else {
		viewerPID, err = waitSplitPeerProcess("__ax_peer_view", visit.argv, origin.FgPID, originTTY, fgStarted)
		if err == nil {
			err = visit.waitClient(viewerPID)
		}
	}
	if err != nil {
		return true, err
	}
	if hooks.Confirm != nil {
		if err := hooks.Confirm(viewerPID); err != nil {
			return true, err
		}
	}
	if err := visit.confirm(origin.RootPID, viewerPID); err != nil {
		return true, err
	}
	return true, nil
}

// trySplitPeerAttach hands a verified stopped peer SSH attach off to an idle
// blank zsh prompt via the fixed PEER_ATTACH / __ax_peer_attach action.
func trySplitPeerAttach(origin splitOrigin, req splitPeerAttach, hooks splitHandoffHooks) (bool, int, error) {
	if HostTransportUsesRelativePaths(req.host) || !validSplitHost(req.host.Name) ||
		!validSplitID(req.id) || !validSplitMode(req.mode) || !validSplitEndpoint(req.endpoint) || len(req.argv) == 0 {
		return false, 0, nil
	}
	uc, reader, originTTY, fgStarted, ready, err := probeSplitHandoff(origin, true)
	if !ready || err != nil {
		return ready, 0, err
	}
	defer uc.Close()

	abort := func(cause error) (bool, int, error) {
		_ = uc.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		_ = writeSplitLines(uc, "ABORT")
		return true, 0, cause
	}
	nowTTY, nowStarted, ok := verifyOriginShellProcess(origin.RootPID, origin.FgPID)
	if !ok || nowTTY != originTTY || !nowStarted.Equal(fgStarted) {
		return abort(errViewerChanged)
	}
	if _, err := lookupSplitPeerHost(req.host.Name, req.endpoint); err != nil {
		return abort(errViewerChanged)
	}
	if hooks.Revalidate != nil {
		if err := hooks.Revalidate(); err != nil {
			return abort(err)
		}
	}
	if err := commitSplitLines(uc, reader, "PEER_ATTACH", req.host.Name, req.id, req.mode, req.endpoint); err != nil {
		return true, 0, err
	}
	fgPID, err := waitSplitPeerProcess("__ax_peer_attach", req.argv, origin.FgPID, originTTY, fgStarted)
	if err != nil {
		return true, 0, err
	}
	if hooks.Confirm != nil {
		if err := hooks.Confirm(fgPID); err != nil {
			return true, 0, err
		}
	}
	return true, fgPID, nil
}

func waitSplitPeerProcess(transientVerb string, wantArgv []string, shellPID int, originTTY int64, shellStarted time.Time) (int, error) {
	uid := os.Geteuid()
	deadline := time.Now().Add(splitHandoffClientMax)
	var seenPID int
	var seenBirth time.Time
	for {
		if !live.ProcessStartedAt(shellPID).Equal(shellStarted) {
			return 0, errSplitHandoffUnclear
		}
		shellProc := viewerProcess(shellPID)
		if shellProc.tty != originTTY {
			return 0, errSplitHandoffUnclear
		}
		fg := shellProc.tpgid
		if fg > 1 && fg != shellPID {
			p := viewerProcess(fg)
			if p.parent == shellPID && p.tty == originTTY && p.foreground && p.uid == uid {
				birth := live.ProcessStartedAt(fg)
				if !birth.IsZero() {
					if seenPID != 0 && (fg != seenPID || !birth.Equal(seenBirth)) {
						return 0, errViewerChanged
					}
					seenPID, seenBirth = fg, birth
					argv := processArgvFn(fg)
					if slices.Equal(argv, wantArgv) {
						return fg, nil
					}
					if len(argv) >= 2 && argv[1] == transientVerb {
						// Still replacing itself with SSH via syscall.Exec.
					} else if len(argv) != 0 {
						return 0, errViewerChanged
					}
				}
			}
		} else if seenPID != 0 {
			// The launched child already exited back to the shell.
			return 0, errSplitHandoffUnclear
		}
		if time.Now().After(deadline) {
			return 0, errSplitHandoffUnclear
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func waitSplitViewer(owner broker.Info, beforeClients []int, shellPID int, originTTY int64, shellStarted time.Time) (int, error) {
	uid := os.Geteuid()
	deadline := time.Now().Add(splitHandoffClientMax)
	for {
		now, ok := broker.Lookup(owner.ID)
		if !ok || !sameViewerRun(owner, now) {
			return 0, errViewerChanged
		}
		if !live.ProcessStartedAt(shellPID).Equal(shellStarted) {
			return 0, errSplitHandoffUnclear
		}
		match := 0
		ambiguous := false
		for _, pid := range now.Clients {
			if pid <= 1 || pid == owner.PID || pid == os.Getpid() || slices.Contains(beforeClients, pid) {
				continue
			}
			p := viewerProcess(pid)
			if p.parent != shellPID || p.tty != originTTY || !p.foreground || p.uid != uid {
				continue
			}
			argv := processArgvFn(pid)
			if len(argv) != 4 || argv[1] != "__ax_view" || argv[2] != owner.ID || argv[3] != owner.RunID {
				continue
			}
			if match != 0 {
				ambiguous = true
				break
			}
			match = pid
		}
		if ambiguous {
			return 0, errViewerChanged
		}
		if match > 1 {
			return match, nil
		}
		if time.Now().After(deadline) {
			return 0, errSplitHandoffUnclear
		}
		time.Sleep(25 * time.Millisecond)
	}
}
