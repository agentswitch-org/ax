//go:build darwin || linux

package broker

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

const (
	maxFrame  = 8 << 20
	ioTimeout = 5 * time.Second
)

var errStale = errors.New("managed Session identity or generation changed")

func Available() bool { return true }

// sun_path is only 104 bytes on Darwin. Keep the directory independent of
// per-client TMPDIR, but scoped to this user and AX state root.
func runtimeDir(create bool) (string, error) {
	root, err := filepath.Abs(axdir.StatePath())
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(root))
	dir := fmt.Sprintf("/tmp/ax-%d-%x", os.Geteuid(), sum[:12])
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !st.IsDir() || st.Mode().Perm() != 0700 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return "", errors.New("insecure AgentSwitch runtime directory")
	}
	return dir, nil
}

// A mux can restore the original command long after /new. A plan's key
// protects that invocation, not a conversation that may now be idle.
func claimInvocation(dir, key string) (func(), error) {
	path := filepath.Join(dir, fmt.Sprintf("%x.plan", sha256.Sum256([]byte(key))))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := axdir.Lock(f, false); err != nil {
		f.Close()
		return nil, fmt.Errorf("managed launch is already active: %w", err)
	}
	// An exiting supervisor may have unlinked the file after our open.
	locked, err := f.Stat()
	current, statErr := os.Lstat(path)
	if err != nil || statErr != nil || !os.SameFile(locked, current) {
		f.Close()
		return nil, errStale
	}
	return func() { _ = os.Remove(path); _ = f.Close() }, nil
}

func peerPID(c *net.UnixConn) int {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0
	}
	var pid int
	if raw.Control(func(fd uintptr) { pid = localPID(int(fd)) }) != nil {
		return 0
	}
	return pid
}

func validRun(run string) bool {
	return ValidRunID(run)
}

// One request and reply per connection, except for a viewer which switches
// to framed PTY output and serialized input/resize requests after the reply.
type request struct {
	Op, ID, RunID      string
	Cols, Rows         uint16
	Viewport           bool `json:",omitempty"`
	Mouse              bool `json:",omitempty"`
	Lines              int  `json:",omitempty"`
	Data               []byte
	Enter, Interrupt   bool
	AllowErrorRecovery bool         `json:",omitempty"`
	ExpectedPID        int          `json:",omitempty"`
	ExpectInputSeq     uint64       `json:",omitempty"`
	Event              *AgentEvent  `json:",omitempty"`
	Origin             ClientOrigin `json:",omitzero"`
	PopupSource        string       `json:",omitempty"`
}

// Viewers need only the pinned identity and negotiated capabilities. Keep
// the field names compatible with owners and clients that used a full reply.
type viewerReply struct {
	Info        struct{ ID, RunID string }
	Viewport    bool   `json:",omitempty"`
	Mouse       bool   `json:",omitempty"`
	PopupSource string `json:",omitempty"`
	Error       string
}

type reply struct {
	Viewport      bool `json:",omitempty"`
	Mouse         bool `json:",omitempty"`
	Info          Info
	LaunchKey     string
	Error         string
	Staged        bool
	NotReady      bool            `json:",omitempty"`
	Invalid       bool            `json:",omitempty"`
	Stopped       bool            `json:",omitempty"`
	StopNotExited bool            `json:",omitempty"`
	Ready         *ReadyStatus    `json:",omitempty"`
	InputSeq      uint64          `json:",omitempty"`
	Registry      *ClientRegistry `json:",omitempty"`
}

func result(info Info, err error) reply {
	r := reply{Info: info, LaunchKey: info.LaunchKey}
	if err != nil {
		r.Error = err.Error()
		r.Staged = errors.Is(err, ErrStaged)
		r.NotReady = errors.Is(err, ErrNotReady)
		r.StopNotExited = errors.Is(err, ErrStopNotExited)
		r.Invalid = errors.Is(err, ErrInvalidInput)
	}
	return r
}

func (r reply) err() error {
	if r.Staged {
		return fmt.Errorf("%w: %s", ErrStaged, r.Error)
	}
	if r.NotReady {
		return fmt.Errorf("%w: %s", ErrNotReady, r.Error)
	}
	if r.StopNotExited {
		return fmt.Errorf("%w: %s", ErrStopNotExited, r.Error)
	}
	if r.Invalid {
		return fmt.Errorf("%w: %s", ErrInvalidInput, strings.TrimPrefix(r.Error, ErrInvalidInput.Error()+": "))
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}

func writeFrame(w io.Writer, b []byte) error {
	if len(b) > maxFrame {
		return errors.New("AgentSwitch PTY frame too large")
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(b)))
	if _, err := w.Write(header[:]); err != nil || len(b) == 0 {
		return err
	}
	_, err := w.Write(b)
	return err
}

func readFrame(r io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size > maxFrame {
		return nil, errors.New("AgentSwitch PTY frame too large")
	}
	b := make([]byte, size)
	_, err := io.ReadFull(r, b)
	return b, err
}

func writeMessage(w io.Writer, msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return writeFrame(w, b)
}

func readMessage(r io.Reader, msg any) error {
	b, err := readFrame(r)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, msg)
}

// The request frame has been written. Only an explicit, matching result
// can confirm a send. A lost or malformed reply is not evidence of staging.
func readSendReply(c io.Reader, req request, r *reply) error {
	var ack struct {
		Info     Info
		Error    *string
		Staged   *bool
		NotReady bool
		Invalid  bool
		InputSeq uint64
	}
	if err := readMessage(c, &ack); err != nil {
		return fmt.Errorf("%w: %v", ErrDeliveryUnknown, err)
	}
	if ack.Error == nil || ack.Staged == nil {
		return ErrDeliveryUnknown
	}
	// A switch before the write reports the new identity with this refusal.
	if !*ack.Staged && !ack.NotReady && !ack.Invalid && *ack.Error == errStale.Error() {
		return errStale
	}
	if ack.Info.RunID != req.RunID || ack.Info.ID != req.ID ||
		*ack.Staged && (*ack.Error == "" || len(req.Data) == 0) ||
		ack.NotReady && (*ack.Staged || ack.Invalid || *ack.Error == "" || req.Op == "send") ||
		ack.Invalid && (*ack.Staged || ack.NotReady || *ack.Error == "") {
		return ErrDeliveryUnknown
	}
	if (req.Op == "send_ready" || req.Op == "interrupt_ready") &&
		*ack.Error == "" && !*ack.Staged && !ack.NotReady && !ack.Invalid && ack.InputSeq <= req.ExpectInputSeq {
		return ErrDeliveryUnknown
	}
	*r = reply{Info: ack.Info, Error: *ack.Error, Staged: *ack.Staged, NotReady: ack.NotReady, Invalid: ack.Invalid, InputSeq: ack.InputSeq}
	return nil
}

// Once a guarded stop request has been written, only an explicit matching
// reply confirms whether the supervisor refused or completed the stop. A lost
// or malformed reply must never be treated as either safe refusal or clean exit.
func readGuardedStopReply(c io.Reader, req request, r *reply) error {
	var ack struct {
		Info          Info
		Error         *string
		NotReady      bool
		Stopped       bool
		StopNotExited bool
	}
	if err := readMessage(c, &ack); err != nil {
		return fmt.Errorf("%w: %v", ErrStopUnknown, err)
	}
	if ack.Error == nil {
		return ErrStopUnknown
	}
	if !ack.Stopped && !ack.NotReady && !ack.StopNotExited && *ack.Error == errStale.Error() {
		return errStale
	}
	if !ack.Stopped && !ack.NotReady && !ack.StopNotExited && *ack.Error == "unknown AgentSwitch PTY request" {
		return fmt.Errorf("%w: running supervisor lacks %s; nothing stopped", ErrNotReady, req.Op)
	}
	if ack.Info.RunID != req.RunID || ack.Info.ID != req.ID || ack.Info.PID != req.ExpectedPID {
		return ErrStopUnknown
	}
	if ack.NotReady {
		if *ack.Error == "" || ack.Stopped || ack.StopNotExited {
			return ErrStopUnknown
		}
		*r = reply{Info: ack.Info, Error: *ack.Error, NotReady: true}
		return nil
	}
	if ack.StopNotExited {
		if *ack.Error == "" || ack.Stopped {
			return ErrStopUnknown
		}
		*r = reply{Info: ack.Info, Error: *ack.Error, StopNotExited: true}
		return nil
	}
	if *ack.Error == "" {
		if !ack.Stopped {
			return ErrStopUnknown
		}
		*r = reply{Info: ack.Info, Stopped: true}
		return nil
	}
	*r = reply{Info: ack.Info, Error: *ack.Error}
	return nil
}

// readStopOMPReadyReply strictly verifies replies from Op:"stop_omp_ready"
// (including older supervisors that predate Stopped/NotReady booleans).
// A dropped or malformed reply returns ErrStopUnknown; never assume exit.
func readStopOMPReadyReply(c io.Reader, req request, r *reply) error {
	var ack struct {
		Info  Info
		Error *string
	}
	if err := readMessage(c, &ack); err != nil {
		return fmt.Errorf("%w: %v", ErrStopUnknown, err)
	}
	if ack.Error == nil {
		return ErrStopUnknown
	}
	msg := *ack.Error
	if msg == errStale.Error() {
		return errStale
	}
	if msg == "unknown AgentSwitch PTY request" {
		return fmt.Errorf("%w: running supervisor predates guarded stop_omp_ready; nothing stopped", ErrNotReady)
	}
	if ack.Info.RunID != req.RunID || ack.Info.ID != req.ID || (req.ExpectedPID > 0 && ack.Info.PID != req.ExpectedPID) {
		return ErrStopUnknown
	}
	if msg == "" {
		*r = reply{Info: ack.Info, Stopped: true}
		return nil
	}
	if strings.Contains(msg, "nothing stopped") {
		*r = reply{Info: ack.Info, Error: msg, NotReady: true}
		return nil
	}
	if strings.Contains(msg, "did not exit cleanly") {
		*r = reply{Info: ack.Info, Error: msg, StopNotExited: true}
		return nil
	}
	*r = reply{Info: ack.Info, Error: msg}
	return nil
}

func connectReply(ctx context.Context, dir string, req request) (*net.UnixConn, reply, error) {
	if !validRun(req.RunID) || req.Op != "info" && axdir.ValidateSessionID(req.ID) != nil {
		return nil, reply{}, errStale
	}
	path := filepath.Join(dir, req.RunID+".sock")
	st, err := os.Lstat(path)
	if err != nil {
		return nil, reply{}, err
	}
	if st.Mode()&os.ModeSocket == 0 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return nil, reply{}, errStale
	}
	d := net.Dialer{Timeout: ioTimeout}
	raw, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		// Generation names are random and never reused. A refused socket
		// is left behind only by an unclean supervisor exit.
		if errors.Is(err, syscall.ECONNREFUSED) {
			if current, statErr := os.Lstat(path); statErr == nil && os.SameFile(st, current) {
				_ = os.Remove(path)
			}
		}
		return nil, reply{}, err
	}
	c := raw.(*net.UnixConn)
	peer := peerPID(c)
	if peer <= 0 {
		c.Close()
		return nil, reply{}, errors.New("unverified AgentSwitch supervisor")
	}
	switch req.Op {
	case "tty", "native_client":
		req.Origin = requestOrigin(ctx, "tty")
	case "open":
		req.Origin = requestOrigin(ctx, "local")
	case "send", "send_ready", "interrupt_ready":
		req.Origin = requestOrigin(ctx, "cli")
	}
	cancel := context.AfterFunc(ctx, func() { c.Close() })
	defer cancel()
	_ = c.SetDeadline(time.Now().Add(ioTimeout))
	var r reply
	if err = writeMessage(c, req); err == nil {
		switch req.Op {
		case "send", "send_ready", "interrupt_ready":
			err = readSendReply(c, req, &r)
		case "stop_upgrade", "stop_permissions":
			err = readGuardedStopReply(c, req, &r)
		case "stop_omp_ready":
			err = readStopOMPReadyReply(c, req, &r)
		case "tty", "open", "native_client":
			var ack viewerReply
			err = readMessage(c, &ack)
			r.Info.ID, r.Info.RunID = ack.Info.ID, ack.Info.RunID
			r.Viewport, r.Mouse, r.Error = ack.Viewport, ack.Mouse, ack.Error
			if err == nil && ack.Error == "" && ack.PopupSource != req.PopupSource {
				err = errStale
			}
		default:
			err = readMessage(c, &r)
		}
	}
	// observe reports a live child with an empty ID during an identity
	// gap. Keep only a matching generation for display, never a connection
	// or a successful lookup. An exited child returns no Info.
	if err == nil && req.Op == "info" && r.Error == errStale.Error() && r.Info.RunID == req.RunID &&
		r.Info.ID == "" && r.Info.PID > 1 && r.Info.Harness != "" {
		if r.Info.SupervisorPID == 0 {
			r.Info.SupervisorPID = peer
		} else if r.Info.SupervisorPID != peer {
			c.Close()
			return nil, reply{}, errStale
		}
		c.Close()
		return nil, reply{Info: r.Info}, errStale
	}
	if err == nil {
		err = r.err()
	}
	if err == nil {
		if r.Info.SupervisorPID == 0 {
			r.Info.SupervisorPID = peer
		} else if r.Info.SupervisorPID != peer {
			err = errStale
		}
	}
	if err == nil && (r.Info.RunID != req.RunID || r.Info.ID == "" || req.Op != "info" && r.Info.ID != req.ID) {
		err = errStale
	}
	if err != nil {
		c.Close()
		return nil, reply{}, err
	}
	_ = c.SetDeadline(time.Time{})
	r.Info.LaunchKey = r.LaunchKey
	return c, r, nil
}

func connect(ctx context.Context, dir string, req request) (*net.UnixConn, Info, error) {
	c, r, err := connectReply(ctx, dir, req)
	return c, r.Info, err
}

func callSupervisor(ctx context.Context, req request) (reply, error) {
	dir, err := runtimeDir(false)
	if err != nil {
		return reply{}, err
	}
	c, r, err := connectReply(ctx, dir, req)
	if err != nil {
		return reply{}, err
	}
	c.Close()
	return r, nil
}

func action(ctx context.Context, req request) error {
	_, err := callSupervisor(ctx, req)
	return err
}

func Send(ctx context.Context, id, runID, text string, enter, interrupt bool) error {
	return action(ctx, request{Op: "send", ID: id, RunID: runID, Data: []byte(text), Enter: enter, Interrupt: interrupt})
}

func Stop(ctx context.Context, id, runID string) error {
	return action(ctx, request{Op: "stop", ID: id, RunID: runID})
}

// PhysicalViewers returns possible terminal owners for native stream exclusion.
// Do not observe every harness (which can require process and journal discovery)
// on every frame. A missing or unreadable index is not proof of an empty run.
func PhysicalViewers(ctx context.Context) ([]int, error) {
	dir, err := runtimeDir(false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var clients []int
	for _, entry := range entries {
		run, ok := strings.CutSuffix(entry.Name(), ".sock")
		if !ok || !validRun(run) {
			continue
		}
		if entry.Type()&os.ModeSocket == 0 {
			return nil, errStale
		}
		markers, err := os.ReadDir(filepath.Join(dir, run+".tty"))
		if errors.Is(err, os.ErrNotExist) {
			c, info, err := connect(ctx, dir, request{Op: "info", RunID: run})
			if err == nil {
				c.Close()
			} else if err != errStale || info.RunID != run {
				return nil, err
			}
			clients = append(clients, info.Clients...)
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, m := range markers {
			raw, nonce, _ := strings.Cut(m.Name(), "-")
			pid, err := strconv.Atoi(raw)
			if err != nil || pid <= 1 || nonce == "" || !m.Type().IsRegular() {
				return nil, errStale
			}
			clients = append(clients, pid)
		}
	}
	return clients, ctx.Err()
}

// List asks only this user's supervisors, concurrently, under one budget.
// No command-line census, persistent PID index, or fallback to a saved ID.
func List() []Info { return list(false) }

// Census also includes live runs without a current Session ID. They cannot
// be looked up, attached, or used to resolve a launch alias.
func Census() []Info { return list(true) }

func socketRuns(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var runs []string
	for _, e := range entries {
		run, ok := strings.CutSuffix(e.Name(), ".sock")
		if ok && validRun(run) && e.Type()&os.ModeSocket != 0 {
			runs = append(runs, run)
		}
	}
	return runs
}

func list(includeUnidentified bool) []Info {
	dir, err := runtimeDir(false)
	if err != nil {
		return nil
	}
	return listRuns(dir, socketRuns(dir), includeUnidentified)
}

func listRuns(dir string, runs []string, includeUnidentified bool) []Info {
	if len(runs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	probe := func(run string) Info {
		c, info, err := connect(ctx, dir, request{Op: "info", RunID: run})
		if err == nil {
			c.Close()
			return info
		}
		if includeUnidentified && err == errStale && info.RunID == run {
			return info
		}
		return Info{}
	}
	if len(runs) == 1 {
		if info := probe(runs[0]); info.RunID != "" {
			return []Info{info}
		}
		return nil
	}
	infos := make([]Info, len(runs))
	var wg sync.WaitGroup
	for i, run := range runs {
		wg.Go(func() {
			infos[i] = probe(run)
		})
	}
	wg.Wait()
	return slices.DeleteFunc(infos, func(i Info) bool { return i.RunID == "" })
}
