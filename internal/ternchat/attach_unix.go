//go:build darwin || linux

package ternchat

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/stencil-hq/tern/sdk/go/tern"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

type signalAction uint8

const (
	sigNone signalAction = iota
	sigResize
	sigContinue
	sigDetachClear
	sigDetachKeep
)

func classifySignal(sig os.Signal) signalAction {
	switch sig {
	case syscall.SIGWINCH:
		return sigResize
	case syscall.SIGCONT:
		return sigContinue
	case syscall.SIGINT:
		return sigDetachClear
	case syscall.SIGTERM, syscall.SIGHUP:
		return sigDetachKeep
	default:
		return sigNone
	}
}

func readLiveAgentFeed(id, runID string) *FeedEvent {
	ev, ok := broker.ReadAgentEvent(id, runID)
	if !ok {
		return nil
	}
	return &FeedEvent{
		Source: ev.Source,
		Seq:    ev.Seq,
		At:     ev.At,
		Phase:  ev.Phase,
		Text:   ev.Text,
		Tool:   ev.Tool,
		Error:  ev.Error,
	}
}

const (
	modePasteOn  = "\x1b[?2004h"
	modePasteOff = "\x1b[?2004l"
	modeKittyOn  = "\x1b[>1u"
	modeKittyOff = "\x1b[<u"
)

var (
	oscResumeTokenRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{22,64}$`)
	oscResumeIDRe    = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,131}$`)
	oscRunIDRe       = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// Attach connects the calling interactive terminal to a local managed Session.
// On a direct local Tern pane (not SSH, not nested mux, not opted out) with a
// verified TSP capability handshake, it opens AX's native Tern rich chat
// surface without joining display.viewers. Otherwise, or on any TSP handshake
// or surface failure, it falls back cleanly to broker.Attach.
func Attach(ctx context.Context, id, runID string, pick broker.ViewerPicker) error {
	// Check cheap direct-Tern env and controlling-TTY preconditions first so
	// non-Tern terminals incur zero config-load or probe overhead.
	if ok, _ := EligibleEnv(os.Getenv, config.Default(), ""); !ok {
		return broker.Attach(ctx, id, runID, pick)
	}
	if !sameInteractiveTTY(os.Stdin, os.Stdout) {
		return broker.Attach(ctx, id, runID, pick)
	}
	if cfg, err := config.Load(); err == nil && !cfg.TernNativeChatOn() {
		return broker.Attach(ctx, id, runID, pick)
	}

	tty, err := newPausableTTY(os.Stdin, os.Stdout)
	if err != nil {
		return broker.Attach(ctx, id, runID, pick)
	}
	defer tty.Close()

	key := os.Getenv("AX_PENDING_VISIT")
	pendingVisit := key != "" && (len(os.Args) >= 7 && os.Args[1] == "__ax_run" && os.Args[2] == key ||
		len(os.Args) == 4 && os.Args[1] == "__ax_view" && key == runID)

	sigCh := make(chan os.Signal, 8)
	signal.Notify(sigCh, syscall.SIGWINCH, syscall.SIGCONT, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	osc := newTernOSC(tty.out, id, runID)

	res, runErr := Run(ctx, RunOptions{
		SessionID:    id,
		RunID:        runID,
		Backend:      newServiceBackend(),
		Picker:       pick,
		PendingVisit: pendingVisit,
		SessionOpts: tern.Options{
			In:         tty,
			Out:        tty.out,
			MakeRaw:    tty.MakeRaw,
			CancelRead: tty.Cancel,
		},
		RegisterClient: func(rctx context.Context, sid, run string) (io.Closer, error) {
			return broker.RegisterNativeClient(rctx, sid, run)
		},
		SwitchTerminal: func(tctx context.Context, curID string) (broker.Info, error) {
			return broker.AttachTerminal(tctx, curID, runID, pick)
		},
		PauseTTY:     tty.PauseForSubviewer,
		ResumeTTY:    tty.ResumeFromSubviewer,
		StatusReport: osc.Report,
		OnRebind:     osc.SetSessionID,
		SignalCh:     sigCh,
	})

	switch res.Action {
	case ResultFallback:
		tty.Close()
		if runErr != nil && !IsCapabilityError(runErr) {
			axlog.Printf("ternchat fallback to plain terminal: %v", runErr)
		}
		return broker.Attach(ctx, cmp.Or(res.SessionID, id), runID, pick)
	case ResultSwitchSession:
		tty.Close()
		return execManagedViewer(res.NextSession)
	case ResultEnded:
		return runErr
	default:
		if errors.Is(runErr, context.Canceled) {
			return nil
		}
		return runErr
	}
}

func execManagedViewer(next broker.Info) error {
	if next.ID == "" || next.RunID == "" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	env := shell.MergeEnv(os.Environ(), nil, "AX_SESSION_ID", "AX_OMP_RESUME_FILE", "AX_MANAGED_RUN_ID", "AX_PENDING_VISIT")
	return syscall.Exec(exe, []string{exe, "__ax_view", next.ID, next.RunID}, env)
}

func sameInteractiveTTY(in, out *os.File) bool {
	if in == nil || out == nil {
		return false
	}
	if !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) {
		return false
	}
	inStat, err1 := in.Stat()
	outStat, err2 := out.Stat()
	return err1 == nil && err2 == nil && os.SameFile(inStat, outStat)
}

// syncWriter serializes complete TSP APC writes and direct Tern OSC status
// reports on stdout so neither can interleave mid-sequence.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (sw *syncWriter) Write(p []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.w.Write(p)
}

func (sw *syncWriter) WriteString(s string) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return io.WriteString(sw.w, s)
}

// pausableTTY gives tern.Session a poll-backed io.ReadCloser that can cleanly
// release stdin ownership and restore cooked termios while broker.Attach or
// pick.PickViewer owns the terminal, then re-enter raw mode and resume without
// racing on stdin bytes.
type pausableTTY struct {
	inFd    int
	out     *syncWriter
	wakeR   *os.File
	wakeW   *os.File
	wakeRFd int
	wakeWFd int

	mu        sync.Mutex
	savedTerm *term.State
	rawActive bool
	paused    bool
	closed    bool
	pauseAck  chan struct{}
	resumeCh  chan struct{}
	closeOnce sync.Once
}

func newPausableTTY(in, out *os.File) (*pausableTTY, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	rFd := int(r.Fd())
	wFd := int(w.Fd())
	if err := unix.SetNonblock(rFd, true); err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, err
	}
	if err := unix.SetNonblock(wFd, true); err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, err
	}
	return &pausableTTY{
		inFd:     int(in.Fd()),
		out:      &syncWriter{w: out},
		wakeR:    r,
		wakeW:    w,
		wakeRFd:  rFd,
		wakeWFd:  wFd,
		pauseAck: make(chan struct{}, 1),
	}, nil
}

func (t *pausableTTY) MakeRaw() (func() error, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := term.GetState(t.inFd)
	if err != nil {
		return nil, err
	}
	if _, err := term.MakeRaw(t.inFd); err != nil {
		return nil, err
	}
	t.savedTerm = st
	t.rawActive = true
	return func() error {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.savedTerm == nil || !t.rawActive {
			return nil
		}
		t.rawActive = false
		return term.Restore(t.inFd, t.savedTerm)
	}, nil
}

func (t *pausableTTY) wake() {
	if t.wakeWFd > 0 {
		_, _ = unix.Write(t.wakeWFd, []byte{1})
	}
}

func (t *pausableTTY) drainWake() {
	var b [32]byte
	for {
		n, err := unix.Read(t.wakeRFd, b[:])
		if n <= 0 || err != nil {
			return
		}
	}
}

func (t *pausableTTY) Read(p []byte) (int, error) {
	wakeFd := int32(t.wakeRFd)
	inFd := int32(t.inFd)
	for {
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return 0, io.EOF
		}
		if t.paused {
			resume := t.resumeCh
			select {
			case t.pauseAck <- struct{}{}:
			default:
			}
			t.mu.Unlock()
			<-resume
			continue
		}
		t.mu.Unlock()

		fds := []unix.PollFd{
			{Fd: inFd, Events: unix.POLLIN},
			{Fd: wakeFd, Events: unix.POLLIN},
		}
		n, err := unix.Poll(fds, 200)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n == 0 {
			continue
		}
		if fds[1].Revents&unix.POLLIN != 0 {
			t.drainWake()
			continue
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return 0, io.EOF
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			t.mu.Lock()
			if t.closed || t.paused {
				t.mu.Unlock()
				continue
			}
			t.mu.Unlock()
			nr, rerr := unix.Read(t.inFd, p)
			if rerr == unix.EINTR || rerr == unix.EAGAIN {
				continue
			}
			if nr == 0 && rerr == nil {
				return 0, io.EOF
			}
			return nr, rerr
		}
	}
}

func (t *pausableTTY) PauseForSubviewer() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return io.ErrClosedPipe
	}
	if !t.paused {
		t.paused = true
		t.resumeCh = make(chan struct{})
	}
	t.mu.Unlock()
	t.wake()
	select {
	case <-t.pauseAck:
	case <-time.After(300 * time.Millisecond):
	}
	_, _ = t.out.WriteString(modeKittyOff + modePasteOff)
	t.mu.Lock()
	if t.savedTerm != nil && t.rawActive {
		_ = term.Restore(t.inFd, t.savedTerm)
		t.rawActive = false
	}
	t.mu.Unlock()
	return nil
}

func (t *pausableTTY) ResumeFromSubviewer() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return io.ErrClosedPipe
	}
	if _, err := term.MakeRaw(t.inFd); err != nil {
		t.mu.Unlock()
		return err
	}
	t.rawActive = true
	if t.paused {
		t.paused = false
		if t.resumeCh != nil {
			close(t.resumeCh)
			t.resumeCh = nil
		}
	}
	t.mu.Unlock()
	_, _ = t.out.WriteString(modePasteOn + modeKittyOn)
	return nil
}

// Cancel interrupts any blocked Read and returns io.EOF without closing the
// wake pipe fds while Read may still be polling wakeRFd. Close closes the pipe
// fds once the reader goroutine has exited.
func (t *pausableTTY) Cancel() error {
	t.mu.Lock()
	t.closed = true
	if t.paused && t.resumeCh != nil {
		t.paused = false
		close(t.resumeCh)
		t.resumeCh = nil
	}
	t.mu.Unlock()
	t.wake()
	return nil
}

func (t *pausableTTY) Close() error {
	t.closeOnce.Do(func() {
		_ = t.Cancel()
		if t.wakeR != nil {
			_ = t.wakeR.Close()
		}
		if t.wakeW != nil {
			_ = t.wakeW.Close()
		}
	})
	return nil
}

// ternOSC emits direct-pane OSC 7501 lifecycle status and signed OSC 7577
// resume records solely to this Tern viewer's stdout, never to the shared PTY.
type ternOSC struct {
	out        *syncWriter
	id, run    string
	token      string
	app        string
	state      string
	registered bool
}

func newTernOSC(out *syncWriter, id, run string) *ternOSC {
	tok := os.Getenv("OSC7577_TOKEN")
	if !oscResumeTokenRe.MatchString(tok) || !oscRunIDRe.MatchString(run) {
		tok = ""
	}
	return &ternOSC{out: out, id: id, run: run, token: tok, app: "ax"}
}

func (o *ternOSC) SetSessionID(nextID string) {
	if o == nil || nextID == "" || nextID == o.id {
		return
	}
	if o.registered && o.token != "" && o.out != nil {
		_, _ = o.out.WriteString(o.resumeSeq(true))
		o.registered = false
	}
	o.id = nextID
}

func (o *ternOSC) Report(st string, verified, force, clearResume bool) {
	if o == nil || o.out == nil {
		return
	}
	if st == "" {
		if force || o.state != "" {
			_, _ = o.out.WriteString("\x1b]7501;state=clear:id=ax\x1b\\")
			o.state = ""
		}
		if clearResume && o.registered && o.token != "" {
			_, _ = o.out.WriteString(o.resumeSeq(true))
			o.registered = false
		}
		return
	}
	if force || st != o.state {
		_, _ = o.out.WriteString("\x1b]7501;state=" + st + ":app=" + o.app + ":id=ax\x1b\\")
		o.state = st
	}
	canResume := verified && !clearResume && o.token != "" && oscResumeIDRe.MatchString(o.id)
	if canResume {
		if force || !o.registered {
			_, _ = o.out.WriteString(o.resumeSeq(false))
			o.registered = true
		}
	} else if o.registered && o.token != "" {
		_, _ = o.out.WriteString(o.resumeSeq(true))
		o.registered = false
	}
}

func (o *ternOSC) resumeSeq(clear bool) string {
	body := fmt.Sprintf("pid=%d:time=%d:", os.Getpid(), time.Now().Unix())
	if clear {
		body += "clear=1"
	} else {
		enc := base64.StdEncoding.EncodeToString
		body += "argv=" + enc([]byte("ax")) + "," + enc([]byte("__ax_view")) + "," + enc([]byte(o.id)) + "," + enc([]byte(o.run))
	}
	mac := sha256.Sum256([]byte(body + ":" + o.token))
	return fmt.Sprintf("\x1b]7577;%s:mac=%x\x1b\\", body, mac)
}
