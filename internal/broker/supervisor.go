//go:build darwin || linux

package broker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/messageorigin"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// Start waits for the detached owner to acquire the claim and start its
// child. Cancellation after launch must not signal a running Session.
func Start(ctx context.Context, s Spec) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return Info{}, err
	}
	// The supervisor resolves native evidence using the same store roots,
	// AX config and state directory as the prepared harness.
	env := s.Env
	if env == nil {
		env = os.Environ()
	}
	s.Env = nil
	s.Origin = requestOrigin(ctx, "start")
	data, err := json.Marshal(s)
	if err != nil {
		return Info{}, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return Info{}, err
	}
	defer r.Close()
	cmd := exec.Command(exe, "__ax_supervise")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// The terminal's resume credential belongs only to the viewer, not
	// to the detached owner, native harness or its tools.
	cmd.Env = shell.MergeEnv(env, nil, "OSC7577_TOKEN")
	cmd.Stdin = bytes.NewReader(data)
	cmd.ExtraFiles = []*os.File{w}
	err = cmd.Start()
	w.Close()
	if err != nil {
		return Info{}, err
	}
	go cmd.Wait()
	cancel := context.AfterFunc(ctx, func() { r.Close() })
	defer cancel()
	var reply reply
	if err := readMessage(r, &reply); err != nil {
		if ctx.Err() != nil {
			return Info{}, ctx.Err()
		}
		return Info{}, fmt.Errorf("AgentSwitch supervisor startup: %w", err)
	}
	reply.Info.LaunchKey = reply.LaunchKey
	return reply.Info, reply.err()
}

// Close any non-CLOEXEC control pipes inherited from a host mux. Leave the
// runtime's own CLOEXEC descriptors alone. fd 3 is the startup reply pipe.
func closeInherited() error {
	dir, err := os.Open("/dev/fd")
	if err != nil {
		return err
	}
	defer dir.Close()
	// Darwin can list descriptors that cannot be statted. Only the names
	// matter; F_GETFD below checks each live descriptor directly.
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err == nil && fd > 3 {
			flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
			if err == nil && flags&unix.FD_CLOEXEC == 0 {
				_ = unix.Close(fd)
			}
		}
	}
	return nil
}

// Serve runs only in the detached __ax_supervise process. Its lifetime is
// independent of the launch request and every viewer.
func Serve(ctx context.Context) error {
	ready := os.NewFile(3, "startup")
	unix.CloseOnExec(3)
	defer ready.Close()
	var spec Spec
	err := closeInherited()
	if err == nil {
		err = json.NewDecoder(io.LimitReader(os.Stdin, maxFrame)).Decode(&spec)
	}
	if err == nil {
		spec.Env = os.Environ()
		err = supervise(ctx, spec, ready, live.ProcessExePathErr)
	}
	if err != nil {
		_ = writeMessage(ready, result(Info{}, err))
	}
	return err
}

type supervisor struct {
	spec        Spec
	cmd         *exec.Cmd
	master      *os.File
	exited      chan struct{} // leader reaped; stop accepting input
	groupExited chan struct{} // safe to release the Session claim
	exitMu      sync.Mutex    // protects graceful and reaping independently of control
	graceful    bool
	reaping     bool
	display     *display
	feed        nativeFeed
	birth       time.Time
	pinnedBirth bool
	readExe     exeReader

	// Serialized from the identity check through the entire mutation,
	// including text and Enter. Output never takes this lock.
	control            sync.Mutex
	infoMu             sync.Mutex
	infoBatch          *infoBatch
	idCfg              identityConfigCache
	info               Info
	proved             bool // guarded by display, also observed by the PTY reader
	firstNative        string
	switched           bool
	currentRelease     func()
	claimed            string
	dir                string
	ttyDir             string
	routed             string
	inputSeq           uint64
	lastInputAt        time.Time
	lastGraphicsRedraw time.Time
	viewer             viewerInputState
	submitOrigin       interactiveSubmitTracker
	originCh           chan pendingOriginEvent
	originDone         chan struct{}
	originClosed       bool
	registry           *sessionRegistry
	nativeClients      []*nativeClient
}

// Keep the OMP alias veto on every verified Session, including after /new.
func (spec *Spec) claim(id string) (func(), error) {
	if spec.Format == "omp" || spec.Harness == "omp" {
		return live.ClaimOMP(id)
	}
	return live.Claim(id)
}

func startPTY(cmd *exec.Cmd, cols, rows uint16) (*os.File, error) {
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		return nil, err
	}
	owned, err := takePTYMaster(master)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	return owned, nil
}

// takePTYMaster consumes master. On Linux creack/pty opens it with os.OpenFile,
// whose Fd method restores blocking mode on every call, including pty.Setsize.
// Give the supervisor its own os.NewFile before setting O_NONBLOCK so Go never
// owns the mode switch. Otherwise the drain loop can block on its second read
// while the harness waits for input at a prompt we haven't published yet.
func takePTYMaster(master *os.File) (*os.File, error) {
	defer master.Close()
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	owned := os.NewFile(uintptr(fd), master.Name())
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = owned.Close()
		return nil, err
	}
	return owned, nil
}

func supervise(ctx context.Context, spec Spec, ready *os.File, readExe exeReader) error {
	if err := axdir.ValidateSessionID(spec.ID); err != nil {
		return err
	}
	if len(spec.Argv) == 0 || spec.Argv[0] == "" || spec.Harness == "" {
		return errors.New("missing AgentSwitch harness or command")
	}
	dir, err := runtimeDir(true)
	if err != nil {
		return err
	}
	if spec.LaunchKey != "" {
		unlock, err := claimInvocation(dir, spec.LaunchKey)
		if err != nil {
			return err
		}
		defer unlock()
	}
	// Refresh switched owners before claiming a previously unseen native ID.
	if _, ok := Lookup(spec.ID); ok {
		return errors.New("Session is already running")
	}
	release, err := spec.claim(spec.ID)
	if err != nil {
		return err
	}
	s := &supervisor{spec: spec, dir: dir, claimed: spec.ID, currentRelease: release, exited: make(chan struct{}), groupExited: make(chan struct{})}
	defer func() {
		s.control.Lock()
		defer s.control.Unlock()
		s.release()
	}()
	if err := live.CheckIdle(spec.ID); err != nil {
		return err
	}
	if err := checkNativeStart(spec, &s.idCfg); err != nil {
		return err
	}
	var random [16]byte
	rand.Read(random[:])
	run := hex.EncodeToString(random[:])
	// Publish support before the socket can accept a physical viewer.
	// Older supervisors have no directory and must be queried directly.
	s.ttyDir = filepath.Join(dir, run+".tty")
	if err := os.Mkdir(s.ttyDir, 0700); err != nil {
		return err
	}
	defer os.RemoveAll(s.ttyDir)
	path := filepath.Join(dir, run+".sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer l.Close()
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	defer registerSender(dir, run)()
	cols, rows := dimensions(spec.Cols, spec.Rows)
	s.cmd = exec.Command(spec.Argv[0], spec.Argv[1:]...)
	s.cmd.Dir, s.cmd.Env = spec.Dir, s.feed.prepare(spec, run, path)
	s.master, err = startPTY(s.cmd, cols, rows)
	if err != nil {
		return err
	}
	defer s.master.Close()
	s.info = Info{
		ID:            spec.ID,
		LaunchID:      spec.ID,
		LaunchKey:     spec.LaunchKey,
		RunID:         run,
		Harness:       spec.Harness,
		Format:        spec.Format,
		Dir:           spec.Dir,
		PID:           s.cmd.Process.Pid,
		SupervisorPID: os.Getpid(),
		Started:       time.Now(),
		Supervisor:    CurrentSupervisorMetaCopy(),
	}
	s.info.InitialLaunch = consumeLaunch(spec.ID, spec.LaunchKey)
	s.readExe = readExe
	if format := cmp.Or(spec.Format, spec.Harness); runtime.GOOS == "darwin" && (format == "codex" || format == "opencode") {
		// Pin the child before the waiter can reap it and free the PID.
		s.birth = live.ProcessStartedAt(s.info.PID)
		s.pinnedBirth = true
	}
	s.display = newDisplay(cols, rows)
	s.spec.Screen = s.display.text
	if spec.nativeIdentityFormat() != "" {
		s.display.outputID = s.outputIdentity
	}
	defer s.display.vt.Close()
	drained := make(chan struct{})
	go func() {
		s.readOutput()
		close(drained)
	}()
	go s.waitForGroup()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	info, err := s.observeWith(s.leaderExe(), true)
	if err != nil {
		// Never serve a rejected launch. Serve reports the error only after
		// the private group is gone, the PTY drained and the claim released.
		l.Close()
		s.terminate()
	} else {
		// Losing the launcher after identification isn't a failed start.
		s.startOriginRecorder()
		_ = writeMessage(ready, result(info, nil))
		ready.Close()
		go s.accept(l)
		select {
		case <-s.exited:
		case <-signals:
			s.terminate()
		case <-ctx.Done():
			s.terminate()
		}
		l.Close()
	}
	<-drained
	<-s.groupExited
	s.control.Lock()
	s.display.finish()
	s.closeNativeClients()
	originDone := s.closeOriginRecorderLocked()
	s.control.Unlock()
	if originDone != nil {
		<-originDone
	}
	return err
}

func (s *supervisor) release() {
	s.closeRegistry()
	if s.currentRelease != nil {
		s.route("")
		s.currentRelease()
		s.currentRelease = nil
	}
}

func (s *supervisor) waitForGroup() {
	pid := s.info.PID
	err := waitForExit(pid)
	s.exitMu.Lock()
	s.reaping = true
	graceful := s.graceful
	s.exitMu.Unlock()
	if !graceful {
		// Ordinary exit/explicit stop still cleans up orphaned workers,
		// strictly before reaping the leader and freeing its PID.
		if err != nil {
			_ = s.cmd.Process.Kill()
		}
		_ = unix.Kill(-pid, unix.SIGKILL)
	}
	_ = s.cmd.Wait()
	close(s.exited)
	if graceful {
		// A wrapper can exit before its worker. After reaping we can only
		// probe, never signal. Retain the claim even past the RPC timeout.
		for unix.Kill(-pid, 0) != unix.ESRCH {
			time.Sleep(50 * time.Millisecond)
		}
	}
	close(s.groupExited)
}

func (s *supervisor) terminate() {
	// A separate explicit stop may follow a refused/timed-out upgrade.
	s.exitMu.Lock()
	s.graceful = false
	s.exitMu.Unlock()
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-s.exited:
	case <-time.After(1500 * time.Millisecond):
		_ = s.cmd.Process.Kill()
		<-s.exited
	}
}

func (s *supervisor) leaderExe() exeReader {
	read := s.readExe
	if read == nil {
		read = live.ProcessExePathErr
	}
	if !s.pinnedBirth && s.birth.IsZero() {
		return read
	}
	return func(pid int) (string, error) {
		return readPinnedExe(pid, s.birth, s.exited, read)
	}
}

// Called under the display lock. Only a lack of any report during cold
// start permits the launch ID; a real veto ends that grace period, while
// an unrecovered transient read failure fails closed without turning
// missing evidence into permanent proof or veto.
func (s *supervisor) observedID(id string, state identityState) string {
	switch state {
	case identityVerified:
		s.proved = true
		if axdir.ValidateSessionID(id) != nil {
			return ""
		}
		if s.firstNative == "" {
			s.firstNative = id
		} else if s.firstNative != id {
			s.switched = true
		}
		return id
	case identityVeto:
		s.proved = true
		return ""
	case identityUnreadable:
		return ""
	default: // identityPending
		if !s.proved {
			return s.info.LaunchID
		}
		return ""
	}
}

// The PTY reader must drain while a send holds control. Check only the
// output audience here, never change claims or routes. The display is
// already locked and includes this chunk, so don't re-lock it for Codex.
func (s *supervisor) outputIdentity() string {
	spec := s.spec
	spec.Screen = s.display.vt.String
	id, state := resolveIdentityWith(spec, s.info.PID, s.leaderExe(), &s.idCfg)
	select {
	case <-s.exited:
		return ""
	default:
		return s.observedID(id, state)
	}
}

type infoBatch struct {
	done chan struct{}
	info Info
	err  error
}

// observeInfo coalesces concurrent read-only Op:"info" probes that are waiting
// on s.control before the next observation starts. The batch is sealed under
// s.control strictly before s.observe begins so every caller observes state at
// or after its own arrival and never receives a pre-mutation or pre-edit result.
func (s *supervisor) observeInfo() (Info, error) {
	s.infoMu.Lock()
	b := s.infoBatch
	leader := b == nil
	if leader {
		b = &infoBatch{done: make(chan struct{})}
		s.infoBatch = b
	}
	s.infoMu.Unlock()
	if !leader {
		<-b.done
		return b.info, b.err
	}
	s.control.Lock()
	s.infoMu.Lock()
	if s.infoBatch == b {
		s.infoBatch = nil
	}
	s.infoMu.Unlock()
	info, err := s.observe()
	if info.RunID != "" {
		info.Clients, info.PopupSources = s.allClients()
	}
	s.control.Unlock()
	b.info, b.err = info, err
	close(b.done)
	return info, err
}

// observe runs under control. An evidence gap revokes access but retains the
// claim: the child might still be writing the same conversation.
func (s *supervisor) observe() (Info, error) {
	return s.observeWith(s.leaderExe(), false)
}

func (s *supervisor) observeWith(leaderExe exeReader, initial bool) (Info, error) {
	info := s.info
	select {
	case <-s.exited:
		return Info{}, errStale
	default:
	}
	id, state := resolveIdentityWith(s.spec, info.PID, leaderExe, &s.idCfg)
	select {
	case <-s.exited:
		return Info{}, errStale
	default:
	}
	// Revoke old viewers before doing any claim or route I/O.
	s.display.Lock()
	id = s.observedID(id, state)
	info.InitialLaunch = info.InitialLaunch && !s.switched
	info.Switched = s.switched
	info.NativeVerified = state == identityVerified && id != ""
	for _, v := range s.display.viewers {
		if v.pid == 0 {
			v.acceptsID(id)
		}
	}
	s.display.Unlock()
	s.reconcileNativeClients(id)
	if id != "" && id != s.claimed {
		release, err := s.spec.claim(id)
		if err != nil {
			if initial {
				// The failed child is still alive. Retain the launch claim
				// until supervise finishes terminating it.
				return Info{}, errStale
			}
			id = ""
		}
		// The switch is proven even if another owner holds the new ID.
		// In that case forget both the old lock and its identity so a
		// return to it must compete for the claim again.
		if id != "" && s.registry != nil && s.registry.path == "" {
			// Keep the provisional events until the first proved ID is bound.
			s.route("")
			s.currentRelease()
		} else {
			s.release()
		}
		s.claimed, s.currentRelease = id, release
	}
	s.bindRegistry(id, state == identityVerified, initial)
	s.route(id)
	info.ID = id
	if id == "" {
		return info, errStale
	}
	return info, nil
}

func (s *supervisor) accept(l *net.UnixListener) {
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			return
		}
		go s.handle(c)
	}
}

func (s *supervisor) handle(c *net.UnixConn) {
	defer c.Close()
	pid := peerPID(c)
	if pid <= 0 {
		return
	}
	_ = c.SetDeadline(time.Now().Add(ioTimeout))
	var req request
	if readMessage(c, &req) != nil {
		return
	}
	if req.Op == "program" {
		s.handleProgram(c, pid, req)
		return
	}
	if req.Op == "feed" || req.Op == "publish" {
		s.handleFeed(c, pid, req)
		return
	}
	if req.Op == "info" && req.RunID != "" && req.RunID == s.info.RunID {
		info, err := s.observeInfo()
		_ = writeMessage(c, result(info, err))
		return
	}
	s.control.Lock()
	info, err := s.observe()
	if err == nil && (req.RunID != info.RunID || req.Op != "info" && req.ID != info.ID) {
		err = errStale
	}
	if req.Op == "tty" || req.Op == "open" {
		s.attach(c, pid, req, err)
		return
	}
	if req.Op == "native_client" {
		s.registerNativeClient(c, pid, req, err)
		return
	}
	// AX discovery also needs the attached terminals during an identity gap.
	if req.Op == "info" && info.RunID == req.RunID && info.RunID != "" {
		info.Clients, info.PopupSources = s.allClients()
	}
	var ready *ReadyStatus
	var seq uint64
	var registry *ClientRegistry
	var stopped bool
	if err == nil {
		switch req.Op {
		case "info":
		case "clients":
			registry = s.clientSnapshot()
		case "ready":
			st := s.readyStatus(info)
			ready = &st
		case "send":
			err = s.send(req)
			if err == nil {
				seq = s.inputSeq
			}
		case "send_ready":
			sentAt := time.Now().UTC()
			seq, err = s.sendGuarded(info, req)
			if err == nil && len(req.Data) > 0 && req.Enter && !req.Interrupt {
				if digest := messageorigin.Digest(string(req.Data)); digest != "" {
					origin := messageorigin.OriginUnknown
					if !req.AllowErrorRecovery && req.Origin.Kind == "acp" {
						origin = messageorigin.OriginAutomation
					}
					s.enqueueSendOriginLocked(info.ID, origin, digest, sentAt, time.Now().UTC())
				}
			}
		case "interrupt_ready":
			seq, err = s.interruptGuarded(info, req)
		case "stop_omp_ready":
			err = s.stopOMPReady(info, req.ExpectInputSeq)
		case "stop_upgrade", "stop_permissions":
			stopped, err = s.stopGuarded(info, req)
		case "stop":
			s.terminate()
			s.release()
		default:
			err = errors.New("unknown AgentSwitch PTY request")
		}
	}
	if err == nil && (req.Op == "send" || req.Op == "send_ready" || req.Op == "interrupt_ready") {
		var action string
		switch {
		case req.Interrupt:
			action = "interrupt"
		case req.Enter:
			action = "send"
		case len(req.Data) > 0:
			action = "stage"
		}
		if action != "" {
			s.note(actor(req.Origin, pid), action, false)
		}
	}
	rep := result(info, err)
	rep.Registry = registry
	rep.Ready, rep.InputSeq = ready, seq
	rep.Stopped = stopped
	// Stop must be acknowledged before Serve returns and closes this fd.
	if req.Op == "stop" || req.Op == "stop_omp_ready" || req.Op == "stop_upgrade" || req.Op == "stop_permissions" {
		_ = writeMessage(c, rep)
		s.control.Unlock()
		return
	}
	s.control.Unlock()
	_ = writeMessage(c, rep)
}

// Called with control held. Only the successful handshake of this connection
// can record its visit.
func (s *supervisor) attach(c *net.UnixConn, peer int, req request, err error) {
	var v *viewer
	var rep viewerReply
	if err == nil {
		pid := peer
		if req.PopupSource != "" && (req.Op != "tty" || !ValidPopupSource(req.PopupSource)) {
			err = errStale
		} else if req.Op == "open" {
			pid = 0
		} else if !terminalPID(pid) {
			err = errors.New("unverified terminal viewer")
		} else {
			// A denial-only index, never an authority to attach. Cover the
			// entire join, including the first paint and identity gaps.
			var marker *os.File
			marker, err = os.CreateTemp(s.ttyDir, strconv.Itoa(pid)+"-")
			if err == nil {
				defer os.Remove(marker.Name())
				err = marker.Close()
			}
		}
		if err == nil {
			v, err = s.display.join(c, pid, req, s.master)
		}
	}
	if err != nil {
		s.control.Unlock()
		rep.Error = err.Error()
		_ = writeMessage(c, rep)
		return
	}
	rep.Info.ID, rep.Info.RunID = req.ID, req.RunID
	rep.Viewport = v.viewport
	rep.Mouse = v.viewport && req.Mouse
	rep.PopupSource = v.popup
	if writeMessage(c, rep) != nil {
		focusSeq, redraw := s.display.leaveSync(v, s.master)
		if len(focusSeq) > 0 && !s.viewer.pendingSequence() {
			_ = s.writePTY(focusSeq)
		} else if len(focusSeq) > 0 {
			s.display.Lock()
			s.display.appFocus = 0
			s.display.Unlock()
		}
		if redraw {
			s.requestNativeRedraw()
		}
		s.control.Unlock()
		return
	}
	v.actor = actor(req.Origin, peer)
	s.note(v.actor, "visit", false)
	s.control.Unlock()
	_ = c.SetDeadline(time.Time{})
	s.view(v)
	s.control.Lock()
	s.closeViewerPendingSequences(v)
	focusSeq, redraw := s.display.leaveSync(v, s.master)
	if len(focusSeq) > 0 && !s.viewer.pendingSequence() {
		_ = s.writePTY(focusSeq)
	} else if len(focusSeq) > 0 {
		s.display.Lock()
		s.display.appFocus = 0
		s.display.Unlock()
	}
	if redraw {
		s.requestNativeRedraw()
	}
	s.flushViewerInput()
	s.control.Unlock()
}
