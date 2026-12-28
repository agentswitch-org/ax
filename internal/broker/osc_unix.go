//go:build darwin || linux

package broker

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

var (
	resumeToken   = regexp.MustCompile(`^[a-zA-Z0-9_-]{22,64}$`)
	resumeID      = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,131}$`)
	programStates = map[string]string{
		"idle": "idle", "stop": "idle", "working": "working", "tool": "working",
		"blocked": "blocked", "waiting": "blocked", "input": "blocked", "auth": "blocked:kind=auth",
		"done": "done", "failed": "error", "error": "error",
	}
)

type viewerProgram struct {
	id, run, token string
	continued      chan struct{}
	state          string
	app            string
	emittedApp     string
	registered     bool
}

// Report on the physical viewer's own terminal only. No escape tunnelling
// through a nested mux, forwarding over SSH, or queries on the input stream.
func terminalProgram(id, run string) *viewerProgram {
	term := os.Getenv("TERM")
	if term == "dumb" || strings.HasPrefix(term, "screen") || strings.HasPrefix(term, "tmux") ||
		os.Getenv("TMUX") != "" || os.Getenv("TMUX_PANE") != "" || os.Getenv("STY") != "" ||
		os.Getenv("ZELLIJ") != "" || os.Getenv("ZELLIJ_SESSION_NAME") != "" || os.Getenv("SSH_TTY") != "" {
		return nil
	}
	token := os.Getenv("OSC7577_TOKEN")
	if !resumeToken.MatchString(token) {
		token = ""
	}
	if host := os.Getenv("TERM_PROGRAM"); token == "" && host != "rex" && host != "tern" {
		return nil
	}
	in, err := os.Stdin.Stat()
	out, outErr := os.Stdout.Stat()
	if err != nil || outErr != nil || !os.SameFile(in, out) || !validRun(run) || !resumeID.MatchString(id) {
		return nil
	}
	return &viewerProgram{id: id, run: run, token: token, continued: make(chan struct{}, 1)}
}

// OSC 7577 covers the exact body before :mac=, a colon and the terminal
// token. The only possible argv is a new viewer for this exact generation.
func (p *viewerProgram) resume(pid int, now int64, clear bool) string {
	body := fmt.Sprintf("pid=%d:time=%d:", pid, now)
	if clear {
		body += "clear=1"
	} else {
		encode := base64.StdEncoding.EncodeToString
		body += "argv=" + encode([]byte("ax")) + "," + encode([]byte("__ax_view")) + "," + encode([]byte(p.id)) + "," + encode([]byte(p.run))
	}
	mac := sha256.Sum256([]byte(body + ":" + p.token))
	return fmt.Sprintf("\x1b]7577;%s:mac=%x\x1b\\", body, mac)
}

func (p *viewerProgram) clear(w io.Writer, resume bool) {
	if p.state != "" {
		_, _ = io.WriteString(w, "\x1b]7501;state=clear:id=ax\x1b\\")
		p.state = ""
		p.emittedApp = ""
	}
	if resume && p.registered {
		_, _ = io.WriteString(w, p.resume(os.Getpid(), time.Now().Unix(), true))
		p.registered = false
	}
}

func (p *viewerProgram) report(w io.Writer, state string, ok, force bool) {
	if !ok {
		p.clear(w, true)
		return
	}
	app := programReportApp(p.app)
	if state == "" {
		p.clear(w, false)
	} else if force || state != p.state || app != p.emittedApp {
		_, _ = io.WriteString(w, "\x1b]7501;state="+state+":app="+app+":id=ax\x1b\\")
		p.state = state
		p.emittedApp = app
	}
	if p.token != "" && (force || !p.registered) {
		_, _ = io.WriteString(w, p.resume(os.Getpid(), time.Now().Unix(), false))
		p.registered = true
	}
}

func (p *viewerProgram) refresh() {
	select {
	case p.continued <- struct{}{}:
	default:
	}
}

type programUpdate struct {
	state string
	app   string
	ok    bool
	force bool
}

func (p *viewerProgram) watch(ctx context.Context, updates chan<- programUpdate) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	force := false
	for {
		state, app, ok := p.probeInfo(ctx)
		update := programUpdate{state: state, app: app, ok: ok, force: force}
		select {
		case updates <- update:
		case <-ctx.Done():
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			force = false
		case <-p.continued:
			force = true
		}
	}
}

func (c *Client) trackScreen(cmd ansi.Cmd, params ansi.Params) {
	if cmd.Prefix() != '?' || cmd.Intermediate() != 0 || cmd.Final() != 'h' && cmd.Final() != 'l' {
		return
	}
	for _, p := range params {
		if p.HasMore() {
			continue
		}
		switch ansi.DECMode(p.Param(-1)) {
		case ansi.ModeAltScreen, ansi.ModeAltScreenSaveCursor:
			if cmd.Final() == 'l' {
				c.altSince.Store(nil)
			} else if c.altSince.Load() == nil {
				now := time.Now()
				c.altSince.Store(&now)
			}
			return
		}
	}
}

// One writer owns both the PTY stream and reports. A frame can end in the
// middle of UTF-8, OSC or DCS, so wait for a real terminal boundary.
func (p *viewerProgram) copy(ctx context.Context, w io.Writer, c *Client) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var updates chan programUpdate
	if p != nil {
		updates = make(chan programUpdate)
		go p.watch(ctx, updates)
	}
	var files fileFilter
	var paint terminalPaint
	paint.boundary.SetParamsSize(parser.MaxParamsSize)
	paint.boundary.SetDataSize(16)
	paint.boundary.SetHandler(ansi.Handler{
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
			c.trackScreen(cmd, params)
			paint.csi(cmd, params)
		},
		HandleEsc: func(cmd ansi.Cmd) {
			if cmd.Final() == 'c' || cmd.Final() == 'Z' { // RIS or DECID
				paint.syncing = false
			}
			if cmd.Final() == 'c' && cmd.Intermediate() == 0 {
				c.altSince.Store(nil)
			}
			if p != nil && cmd.Final() == 'c' { // RIS clears status, not resume.
				p.state = ""
				p.emittedApp = ""
			}
		},
		// String protocols can request replies too. Only hold known metadata.
		HandleOsc: func(cmd int, _ []byte) {
			switch cmd {
			case 0, 1, 2, 7, 8, 7501, 7577:
			default:
				paint.syncing = false
			}
		},
		HandleDcs: func(ansi.Cmd, ansi.Params, []byte) { paint.syncing = false },
		HandleApc: func([]byte) { paint.syncing = false },
	})
	var pending programUpdate
	var changed bool
	for {
		select {
		case update := <-updates:
			pending, changed = update, true
		case <-paint.deadline:
			paint.syncing = false
			if err := paint.flush(w, nil); err != nil {
				return err
			}
		case data, ok := <-c.data:
			if !ok {
				if err := paint.flush(w, nil); err != nil {
					return err
				}
				if errors.Is(c.err, io.EOF) {
					return nil
				}
				return c.err
			}
			if !c.viewport { // older supervisors still forward raw file requests
				data = files.filter(data)
			}
			if err := paint.write(w, data); err != nil {
				return err
			}
		}
		if changed && paint.deadline == nil && paint.boundary.State() == parser.GroundState {
			p.app = pending.app
			p.report(w, pending.state, pending.ok, pending.force)
			changed = false
		}
	}
}

// A raw primary receives PTY reads, not necessarily complete redraws. Join
// fragments at the last writer, including for older supervisors. Never block
// the socket reader, ACKs or resize loop on a missing DECRST.
const maxTerminalPaint = viewerRawSlots * viewerRawChunk

type terminalPaint struct {
	boundary ansi.Parser
	syncing  bool
	intro    int // latest introducer in the filtered chunk
	start    int // start of the still-open update, or zero for a continuation
	held     []byte
	timer    *time.Timer
	deadline <-chan time.Time
}

func (p *terminalPaint) csi(cmd ansi.Cmd, params ansi.Params) {
	switch cmd.Final() {
	case 'h', 'l':
		if cmd.Prefix() == '?' && cmd.Intermediate() == 0 {
			for _, param := range params {
				if param.HasMore() {
					continue
				}
				switch ansi.DECMode(param.Param(-1)) {
				case ansi.ModeSynchronizedOutput:
					if !p.syncing {
						p.start = p.intro
					}
					p.syncing = cmd.Final() == 'h'
				case modeInBandResize:
					if cmd.Final() == 'h' {
						// An initial size report can gate the rest of the
						// update, regardless of DECSET parameter order.
						p.syncing = false
						return
					}
				}
			}
		}
	case 'c', 'n', 'p', 't', 'x', 'y':
		p.syncing = false // device queries and soft reset
	case 'q':
		if cmd.Intermediate() != ' ' { // DECSCUSR is a paint operation
			p.syncing = false
		}
	case 'u', 'm':
		if cmd.Prefix() == '?' {
			p.syncing = false
		}
	}
}

func (p *terminalPaint) write(w io.Writer, data []byte) error {
	data = p.filter(data)
	if !p.syncing {
		// Retain a split introducer, not any ordinary output preceding it.
		switch p.boundary.State() {
		case parser.EscapeState, parser.CsiEntryState, parser.CsiParamState:
			p.start = p.intro
		default:
			return p.flush(w, data)
		}
	}
	if p.start > 0 {
		if err := p.flush(w, data[:p.start]); err != nil {
			return err
		}
		data = data[p.start:]
	}
	if len(p.held)+len(data) > maxTerminalPaint {
		p.syncing = false
		return p.flush(w, data)
	}
	if p.deadline == nil {
		// The queue transfers ownership; retain the first slice without a copy.
		p.held = data
		if p.timer == nil {
			p.timer = time.NewTimer(syncIdleTimeout)
		} else {
			p.timer.Reset(syncIdleTimeout)
		}
		p.deadline = p.timer.C
	} else {
		p.held = append(p.held, data...)
	}
	return nil
}

func (p *terminalPaint) flush(w io.Writer, data []byte) error {
	if p.deadline != nil {
		p.timer.Stop()
		p.deadline = nil
		if len(p.held)+len(data) <= maxTerminalPaint {
			data = append(p.held, data...)
		} else if _, err := w.Write(p.held); err != nil {
			return err
		}
		p.held = nil
	}
	if len(data) != 0 {
		_, err := w.Write(data)
		return err
	}
	return nil
}

// The primary viewer receives raw PTY output. Suppress the delimiter and
// entire body of embedded program records, including fragmented ones. Keep
// the terminator so the host parser returns to ground without ringing BEL.
func (p *terminalPaint) filter(data []byte) []byte {
	p.intro, p.start = 0, 0
	n := 0
	for i, b := range data {
		if b == ansi.ESC || b == ansi.CSI {
			p.intro = n
		}
		p.boundary.Advance(b)
		if p.boundary.State() == parser.OscStringState && (p.boundary.Command() == 7501 || p.boundary.Command() == 7577) {
			continue
		}
		if n != i {
			data[n] = b
		}
		n++
	}
	return data[:n]
}
