package ternchat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/stencil-hq/tern/sdk/go/tern"
)

// tspWirePeer parses real program -> terminal TSP APC messages (and DA1) from
// ternchat's output stream and writes real terminal -> program TSP wire bytes
// onto ternchat's input stream.
type tspWirePeer struct {
	mu       sync.Mutex
	msgs     []tern.Message
	rawOut   bytes.Buffer
	da1Count int
	notify   chan struct{}

	inW     *io.PipeWriter
	outR    *io.PipeReader
	writeCh chan string
	wStop   chan struct{}
	done    chan struct{}
	wDone   chan struct{}
	once    sync.Once

	autoAck bool
}

func newTSPWirePeer(autoAck bool) (*tspWirePeer, *io.PipeReader, *io.PipeWriter) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &tspWirePeer{
		notify:  make(chan struct{}, 64),
		inW:     inW,
		outR:    outR,
		writeCh: make(chan string, 256),
		wStop:   make(chan struct{}),
		done:    make(chan struct{}),
		wDone:   make(chan struct{}),
		autoAck: autoAck,
	}
	go p.writeLoop()
	go p.readLoop()
	return p, inR, outW
}

func (p *tspWirePeer) writeLoop() {
	defer close(p.wDone)
	for {
		select {
		case s := <-p.writeCh:
			_, _ = io.WriteString(p.inW, s)
		case <-p.wStop:
			return
		}
	}
}

func (p *tspWirePeer) close() {
	p.once.Do(func() {
		close(p.wStop)
		_ = p.inW.Close()
		_ = p.outR.Close()
		<-p.wDone
		<-p.done
	})
}

func (p *tspWirePeer) readLoop() {
	defer close(p.done)
	var buf []byte
	tmp := make([]byte, 8192)
	for {
		n, err := p.outR.Read(tmp)
		if n > 0 {
			p.mu.Lock()
			p.rawOut.Write(tmp[:n])
			p.mu.Unlock()
			buf = append(buf, tmp[:n]...)
			buf = p.consume(buf)
		}
		if err != nil {
			return
		}
	}
}

func (p *tspWirePeer) consume(buf []byte) []byte {
	for len(buf) > 0 {
		idx := bytes.IndexByte(buf, 0x1b)
		if idx < 0 {
			return nil
		}
		buf = buf[idx:]
		if len(buf) < 2 {
			return buf
		}
		switch buf[1] {
		case '_':
			if len(buf) < len("\x1b_tsp;") {
				if bytes.HasPrefix([]byte("\x1b_tsp;"), buf) {
					return buf
				}
				buf = buf[2:]
				continue
			}
			if !bytes.HasPrefix(buf, []byte("\x1b_tsp;")) {
				buf = buf[2:]
				continue
			}
			end := bytes.Index(buf[6:], []byte("\x1b\\"))
			if end < 0 {
				return buf
			}
			inner := bytes.Clone(buf[6 : 6+end])
			buf = buf[6+end+2:]
			if m, ok := tern.SplitMessage(inner); ok {
				p.mu.Lock()
				p.msgs = append(p.msgs, m)
				p.mu.Unlock()
				p.wake()
				if p.autoAck && m.Verb == tern.VerbFrame {
					var f struct {
						SF string `json:"sf"`
						S  int64  `json:"s"`
					}
					if json.Unmarshal(m.Body, &f) == nil && f.SF != "" && f.S > 0 {
						p.sendEvent(fmt.Sprintf(`{"ev":"ack","sf":%q,"s":%d}`, f.SF, f.S))
					}
				}
			}
		case '[':
			if bytes.HasPrefix(buf, []byte("\x1b[c")) {
				p.mu.Lock()
				p.da1Count++
				p.mu.Unlock()
				p.wake()
				buf = buf[3:]
				continue
			}
			if len(buf) < 3 {
				return buf
			}
			buf = buf[2:]
		default:
			buf = buf[1:]
		}
	}
	return nil
}

func (p *tspWirePeer) wake() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *tspWirePeer) writeRaw(raw string) {
	select {
	case p.writeCh <- raw:
	case <-p.wStop:
	}
}

func (p *tspWirePeer) sendReply(jsonBody string) {
	p.writeRaw("\x1b_tsp;r;" + jsonBody + "\x1b\\")
}

func (p *tspWirePeer) sendEvent(jsonBody string) {
	p.writeRaw("\x1b_tsp;e;" + jsonBody + "\x1b\\")
}

func (p *tspWirePeer) sendTernHello(kinds, features []string, cols int) {
	if kinds == nil {
		kinds = tern.Kinds
	}
	if features == nil {
		features = []string{
			tern.TermFeatureDock, tern.TermFeatureSettle, tern.TermFeatureAdopt,
			tern.TermFeatureFont, tern.TermFeaturePace, tern.TermFeatureScroll,
		}
	}
	if cols <= 0 {
		cols = 120
	}
	body, _ := json.Marshal(map[string]any{
		"r":        "hello",
		"v":        1,
		"term":     "tern",
		"ver":      "1.0.4",
		"kinds":    kinds,
		"features": features,
		"apc":      65536,
		"credits":  2,
		"cols":     cols,
		"cell":     map[string]float64{"w": 8, "h": 17},
		"dark":     true,
	})
	p.sendReply(string(body))
	p.writeRaw("\x1b[?62;52;c")
}

func waitTernEvent[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for Tern fixture event")
		var zero T
		return zero
	}
}

func (p *tspWirePeer) waitFor(t *testing.T, desc string, pred func([]tern.Message) bool) []tern.Message {
	t.Helper()
	deadline := time.After(4 * time.Second)
	for {
		p.mu.Lock()
		snap := append([]tern.Message(nil), p.msgs...)
		p.mu.Unlock()
		if pred(snap) {
			return snap
		}
		select {
		case <-p.notify:
		case <-deadline:
			t.Fatalf("timed out waiting for %s (saw %d messages)", desc, len(snap))
		}
	}
}

func (p *tspWirePeer) messages() []tern.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]tern.Message(nil), p.msgs...)
}

// editorText replays TSP add/set/text (replace and append) ops for nodeID
// across frames so tests verify real incremental TSP text streaming.
func editorText(ms []tern.Message, nodeID string) string {
	var text string
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		if id, _ := n["id"].(string); id == nodeID {
			if props, ok := n["p"].(map[string]any); ok {
				if s, ok := props["text"].(string); ok {
					text = s
				} else {
					text = ""
				}
			} else {
				text = ""
			}
		}
		if kids, ok := n["c"].([]any); ok {
			for _, k := range kids {
				if km, ok := k.(map[string]any); ok {
					walk(km)
				}
			}
		}
	}
	for _, m := range ms {
		if m.Verb != tern.VerbFrame {
			continue
		}
		var f struct {
			Ops [][]any `json:"ops"`
		}
		if json.Unmarshal(m.Body, &f) != nil {
			continue
		}
		for _, op := range f.Ops {
			if len(op) < 2 {
				continue
			}
			kind, _ := op[0].(string)
			switch kind {
			case "add":
				if len(op) >= 5 {
					if node, ok := op[4].(map[string]any); ok {
						walk(node)
					}
				}
			case "text":
				if len(op) >= 4 && op[1] == nodeID {
					mode, _ := op[2].(string)
					val, _ := op[3].(string)
					switch mode {
					case "append":
						text += val
					case "replace":
						text = val
					}
				}
			case "set":
				if len(op) >= 3 && op[1] == nodeID {
					if props, ok := op[2].(map[string]any); ok {
						if raw, exists := props["text"]; exists {
							if s, ok := raw.(string); ok {
								text = s
							} else {
								text = ""
							}
						}
					}
				}
			}
		}
	}
	return text
}

type syntheticBackend struct {
	mu           sync.Mutex
	info         broker.Info
	turns        []session.Turn
	liveStatus   session.LiveStatus
	feedEvent    *FeedEvent
	readiness    service.ACPReadiness
	prompt       *service.SessionPrompt
	alive        bool
	runChanged   bool
	snapshotErr  error
	sendErr      error
	sendDelay    time.Duration
	interruptErr error

	sentTexts   []string
	sentSeqs    []uint64
	interrupts  []uint64
	sendCalls   atomic.Int32
	onSendStart chan struct{}
}

func newSyntheticBackend(id, runID, harness, format string) *syntheticBackend {
	return &syntheticBackend{
		info: broker.Info{
			ID:      id,
			RunID:   runID,
			Harness: harness,
			Format:  format,
			Dir:     "/workspace",
			PID:     4242,
		},
		alive: true,
		readiness: service.ACPReadiness{
			RunID:          runID,
			Dir:            "/workspace",
			Runtime:        state.Runtime{State: state.Live, Activity: state.Idle},
			PTYReady:       true,
			RawMode:        true,
			ForegroundOK:   true,
			BracketedPaste: true,
			HasOutput:      true,
			InputSeq:       7,
			HistoryReady:   true,
		},
	}
}

func (b *syntheticBackend) Lookup(_ context.Context, id, runID string) (broker.Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.alive || b.info.ID != id || b.info.RunID != runID {
		if b.runChanged {
			return broker.Info{}, service.ErrManagedChanged
		}
		return broker.Info{}, service.ErrNotFound
	}
	return b.info, nil
}

func (b *syntheticBackend) Snapshot(_ context.Context, id, runID string, limit int) (Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.snapshotErr != nil {
		return Snapshot{Alive: true}, b.snapshotErr
	}
	if !b.alive {
		return Snapshot{Alive: false, RunChanged: b.runChanged}, nil
	}
	turns := append([]session.Turn(nil), b.turns...)
	if limit > 0 && len(turns) > limit {
		turns = turns[len(turns)-limit:]
	}
	var fe *FeedEvent
	if b.feedEvent != nil {
		cp := *b.feedEvent
		fe = &cp
	}
	return Snapshot{
		Info:         b.info,
		Turns:        turns,
		LiveStatus:   b.liveStatus,
		FeedEvent:    fe,
		Readiness:    b.readiness,
		HasReadiness: true,
		Prompt:       b.prompt,
		Alive:        true,
	}, nil
}

func (b *syntheticBackend) Readiness(_ context.Context, id, runID string) (service.ACPReadiness, *service.SessionPrompt, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.alive || b.info.ID != id || b.info.RunID != runID {
		return service.ACPReadiness{}, nil, service.ErrManagedChanged
	}
	return b.readiness, b.prompt, nil
}

func (b *syntheticBackend) SendReady(ctx context.Context, id, runID, text string, expectInputSeq uint64) (uint64, error) {
	b.sendCalls.Add(1)
	b.mu.Lock()
	delay := b.sendDelay
	startCh := b.onSendStart
	b.mu.Unlock()
	if startCh != nil {
		select {
		case startCh <- struct{}{}:
		default:
		}
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sendErr != nil {
		return 0, b.sendErr
	}
	if b.info.ID != id || b.info.RunID != runID {
		return 0, service.ErrRunChanged
	}
	if b.readiness.InputSeq != expectInputSeq || b.readiness.UnsubmittedDraft || !b.readiness.PTYReady {
		return 0, service.ErrNotReady
	}
	b.readiness.InputSeq++
	b.readiness.LastInputAt = time.Now()
	b.sentTexts = append(b.sentTexts, text)
	b.sentSeqs = append(b.sentSeqs, expectInputSeq)
	return b.readiness.InputSeq, nil
}

func (b *syntheticBackend) InterruptReady(_ context.Context, id, runID string, expectInputSeq uint64) (uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.interruptErr != nil {
		return 0, b.interruptErr
	}
	if b.info.ID != id || b.info.RunID != runID || b.readiness.InputSeq != expectInputSeq {
		return 0, service.ErrNotReady
	}
	b.readiness.InputSeq++
	b.interrupts = append(b.interrupts, expectInputSeq)
	return b.readiness.InputSeq, nil
}

type fakePicker struct {
	mu       sync.Mutex
	selected broker.Info
	err      error
	opened   []string
	calls    int
}

func (p *fakePicker) PickViewer() (broker.Info, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.selected, p.err
}

func (p *fakePicker) ViewerOpened(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened = append(p.opened, id)
}

func TestEligibleEnvAndConfig(t *testing.T) {
	directTern := func(overrides map[string]string) func(string) string {
		env := map[string]string{
			"TERM_PROGRAM": "tern",
			"TERM":         "xterm-256color",
		}
		for k, v := range overrides {
			env[k] = v
		}
		return func(k string) string { return env[k] }
	}

	if ok, reason := EligibleEnv(directTern(nil), config.Default(), ""); !ok {
		t.Fatalf("direct local Tern should be eligible, got false (%s)", reason)
	}

	disabled := false
	if ok, _ := EligibleEnv(directTern(nil), config.Config{TernNativeChat: &disabled}, ""); ok {
		t.Fatal("tern_native_chat=false must opt out")
	}

	cases := []struct {
		name  string
		env   map[string]string
		popup string
	}{
		{"TERN_TSP=0", map[string]string{"TERN_TSP": "0"}, ""},
		{"AX_TERN_NATIVE_CHAT=0", map[string]string{EnvOptOut: "0"}, ""},
		{"AX_TERN_NATIVE_CHAT=false", map[string]string{EnvOptOut: "FALSE"}, ""},
		{"AX_TERN_NATIVE_CHAT=off", map[string]string{EnvOptOut: "off"}, ""},
		{"non-Tern terminal", map[string]string{"TERM_PROGRAM": "iTerm.app"}, ""},
		{"empty TERM_PROGRAM", map[string]string{"TERM_PROGRAM": ""}, ""},
		{"SSH_TTY remote", map[string]string{"SSH_TTY": "/dev/pts/1"}, ""},
		{"SSH_CONNECTION remote", map[string]string{"SSH_CONNECTION": "1.2.3.4 1 2.3.4.5 22"}, ""},
		{"SSH_CLIENT remote", map[string]string{"SSH_CLIENT": "1.2.3.4 1 22"}, ""},
		{"SSH popup source", nil, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		{"tmux nested", map[string]string{"TMUX": "/var/run/tmux-1000/default,1,0"}, ""},
		{"tmux pane", map[string]string{"TMUX_PANE": "%1"}, ""},
		{"screen nested", map[string]string{"STY": "1234.pts"}, ""},
		{"zellij nested", map[string]string{"ZELLIJ": "0"}, ""},
		{"rex nested", map[string]string{"REX_BLOCK": "block-1"}, ""},
		{"herdr nested", map[string]string{"HERDR_SOCKET_PATH": "/var/run/h.sock"}, ""},
		{"TERM=tmux-256color", map[string]string{"TERM": "tmux-256color"}, ""},
		{"TERM=screen", map[string]string{"TERM": "screen"}, ""},
		{"TERM=dumb", map[string]string{"TERM": "dumb"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if ok, _ := EligibleEnv(directTern(tc.env), config.Default(), tc.popup); ok {
				t.Fatalf("case %s unexpectedly eligible", tc.name)
			}
		})
	}
}

func TestVerifyCaps(t *testing.T) {
	full := tern.Caps{
		Term:     "tern",
		Ver:      "1.0.4",
		Kinds:    tern.Kinds,
		Features: []string{tern.TermFeatureDock, tern.TermFeatureFont, tern.TermFeatureSettle},
	}
	if err := VerifyCaps(full); err != nil {
		t.Fatalf("valid Tern caps rejected: %v", err)
	}

	minimal := tern.Caps{
		Term:     "tern",
		Kinds:    []string{tern.KindCol, tern.KindRow, tern.KindText, tern.KindMd, tern.KindEditor, tern.KindStatus, tern.KindSeg},
		Features: []string{tern.TermFeatureDock},
	}
	if err := VerifyCaps(minimal); err != nil {
		t.Fatalf("minimal Tern caps should pass with graceful kind fallback: %v", err)
	}

	for _, tc := range []struct {
		name string
		caps tern.Caps
	}{
		{"non-tern", tern.Caps{Term: "kitty", Kinds: tern.Kinds, Features: []string{tern.TermFeatureDock}}},
		{"empty-term", tern.Caps{Term: "", Kinds: tern.Kinds, Features: []string{tern.TermFeatureDock}}},
		{"no-dock", tern.Caps{Term: "tern", Kinds: tern.Kinds, Features: []string{tern.TermFeatureFont}}},
		{"no-editor", tern.Caps{Term: "tern", Kinds: []string{tern.KindCol, tern.KindRow, tern.KindText, tern.KindMd, tern.KindStatus, tern.KindSeg}, Features: []string{tern.TermFeatureDock}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyCaps(tc.caps)
			if err == nil || !IsCapabilityError(err) {
				t.Fatalf("VerifyCaps(%s) = %v, want CapabilityError", tc.name, err)
			}
		})
	}
}

func TestEditorStateAndValidation(t *testing.T) {
	var ed editorState
	// Include astral-plane musical symbol U+1D11E (2 UTF-16 code units, non-emoji).
	ed.Insert("a𝄞b")
	if got := ed.UTF16Len(); got != 4 {
		t.Fatalf("UTF16Len(a𝄞b) = %d, want 4", got)
	}
	if got := ed.CursorUTF16(); got != 4 {
		t.Fatalf("CursorUTF16 = %d, want 4", got)
	}
	// Stale Len must be ignored per TSP spec.
	if ed.ApplyEdit(&tern.Edit{From: 0, To: 1, Text: "X", Cursor: 1, Len: 3}) {
		t.Fatal("stale edit Len should be ignored")
	}
	// Replace astral rune at UTF-16 range [1, 3) with "XY".
	if !ed.ApplyEdit(&tern.Edit{From: 1, To: 3, Text: "XY", Cursor: 3, Len: 4}) {
		t.Fatal("expected edit to apply")
	}
	if ed.Text() != "aXYb" || ed.CursorUTF16() != 3 {
		t.Fatalf("after edit: text=%q cur=%d", ed.Text(), ed.CursorUTF16())
	}
	// Undo restores original astral text.
	if !ed.Undo() || ed.Text() != "a𝄞b" {
		t.Fatalf("after undo: text=%q", ed.Text())
	}
	// Mid-surrogate offset clamps safely without splitting UTF-8.
	ed.ApplyEdit(&tern.Edit{From: 2, To: 2, Text: "", Cursor: 2, Len: 4})
	if ed.cursor != 1 {
		t.Fatalf("mid-surrogate caret should clamp to rune index 1, got %d", ed.cursor)
	}
	// Multi-line editing with Shift+Enter, Up/Down, Ctrl+W.
	ed.Clear()
	ed.HandleKey(tern.Key{Name: "paste", Text: "first line"})
	ed.HandleKey(tern.Key{Name: "enter", Shift: true})
	ed.HandleKey(tern.Key{Name: "paste", Text: "second word"})
	if ed.Text() != "first line\nsecond word" {
		t.Fatalf("multiline text = %q", ed.Text())
	}
	ed.HandleKey(tern.Key{Name: "w", Ctrl: true})
	if ed.Text() != "first line\nsecond " {
		t.Fatalf("after Ctrl+W = %q", ed.Text())
	}

	// Prompt validation guards.
	if got, reason := validateComposerPrompt("  hello\nworld  "); reason != "" || got != "hello\nworld" {
		t.Fatalf("multiline prompt rejected: %q (%s)", got, reason)
	}
	for _, bad := range []struct {
		name string
		text string
	}{
		{"empty", "   "},
		{"slash command", "/model opus"},
		{"bang shell", "!git status"},
		{"raw escape", "hi \x1b_tsp;o;{}\"\\"},
		{"trailing backslash", "line continuation\\"},
		{"nul byte", "bad\x00byte"},
		{"invalid utf8", string([]byte{0xff, 0xfe})},
	} {
		t.Run(bad.name, func(t *testing.T) {
			if _, reason := validateComposerPrompt(bad.text); reason == "" {
				t.Fatalf("validateComposerPrompt(%s) unexpectedly accepted %q", bad.name, bad.text)
			}
		})
	}
}

func TestExtractStructuredDiff(t *testing.T) {
	axEdit := session.TraceItem{
		Kind:     "tool",
		Name:     "edit_file",
		Category: "edit",
		Summary:  "Editing main.go",
		Input:    "cmd/ax/main.go\n\n- oldLine()\n+ newLine()\n+ extraLine()",
	}
	d, ok := extractStructuredDiff(axEdit)
	if !ok {
		t.Fatal("expected structured diff for AX edit tool")
	}
	if d.Path != "cmd/ax/main.go" || d.Add != 2 || d.Del != 1 || !strings.Contains(d.Text, "@@ -1,1 +1,2 @@") {
		t.Fatalf("unexpected AX edit diff: %+v", d)
	}

	patch := session.TraceItem{
		Kind:     "tool",
		Name:     "apply_patch",
		Category: "edit",
		Input:    "*** Begin Patch\n*** Update File: pkg/a.go\n@@\n ctx\n-a\n+b\n*** End Patch",
	}
	dp, ok := extractStructuredDiff(patch)
	if !ok || dp.Path != "pkg/a.go" || dp.Add != 1 || dp.Del != 1 {
		t.Fatalf("unexpected apply_patch diff: ok=%v %+v", ok, dp)
	}

	plain := session.TraceItem{Kind: "tool", Name: "bash", Category: "cmd", Input: "$ echo hi", Output: "hi"}
	if _, ok := extractStructuredDiff(plain); ok {
		t.Fatal("plain command output must not fabricate a diff")
	}
}

func TestTSPWireProtocolAndRendering(t *testing.T) {
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	be := newSyntheticBackend("sess-12345678", "0123456789abcdef0123456789abcdef", "claude", "claude")
	now := time.Now()
	be.turns = []session.Turn{
		{Role: "user", Text: "Refactor the parser", Time: now.Add(-5 * time.Minute)},
		{Role: "trace", Time: now.Add(-4 * time.Minute), Trace: []session.TraceItem{
			{Kind: "thought", Summary: "Inspecting grammar", Text: "Check token boundaries first.", Duration: 1200},
		}},
		{Role: "trace", Time: now.Add(-3 * time.Minute), Trace: []session.TraceItem{
			{Kind: "tool", ID: "tool-edit-1", Name: "Edit", Category: "edit", Summary: "Editing parser.go", Input: "parser.go\n\n- oldTok\n+ newTok", Output: "updated", Status: "done", Duration: 420},
		}},
		{Role: "trace", Time: now.Add(-2 * time.Minute), Trace: []session.TraceItem{
			{Kind: "plan", ID: "plan-1", Summary: "Update tests", Steps: []session.StatusStep{{Title: "Edit parser", Status: "done"}, {Title: "Run go test", Status: "in_progress"}}},
		}},
		{Role: "assistant", Text: "Updated `parser.go` cleanly.", Model: "claude-opus-4-6", Time: now.Add(-1 * time.Minute)},
		{Role: "error", Text: "rate limit notice", Time: now.Add(-30 * time.Second)},
	}
	be.feedEvent = &FeedEvent{Source: "claude", Seq: 9, At: now.UnixMilli(), Phase: "working", Text: "Streaming partial reply"}
	be.liveStatus = session.LiveStatus{Phase: "working", Summary: "Running: go test ./...", Thinking: "Checking edge cases", StartedAt: now.Add(-2 * time.Second)}
	be.readiness.Runtime.Activity = state.Working

	picker := &fakePicker{}
	var oscMu sync.Mutex
	var oscStates []string

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})
	var res Result
	var runErr error
	go func() {
		defer close(done)
		res, runErr = Run(ctx, RunOptions{
			SessionID: "sess-12345678",
			RunID:     "0123456789abcdef0123456789abcdef",
			Backend:   be,
			Picker:    picker,
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			StatusReport: func(st string, _, _, _ bool) {
				oscMu.Lock()
				oscStates = append(oscStates, st)
				oscMu.Unlock()
			},
			PollInterval: 60 * time.Millisecond,
		})
	}()

	// Wait for hello query and answer as real Tern 1.0.4.
	peer.waitFor(t, "hello query", func(ms []tern.Message) bool {
		return len(ms) > 0 && ms[0].Verb == tern.VerbQuery && strings.Contains(string(ms[0].Body), `"q":"hello"`)
	})
	peer.sendTernHello(nil, nil, 120)

	// Wait for surface open + rich transcript + live streaming frame + settle op.
	msgs := peer.waitFor(t, "rich chat frames", func(ms []tern.Message) bool {
		var hasOpen, hasDiff, hasThought, hasStream, hasSettle, hasComposer bool
		for _, m := range ms {
			body := string(m.Body)
			if m.Verb == tern.VerbOpen && strings.Contains(body, `"chat":true`) && strings.Contains(body, `"mode":"inline"`) {
				hasOpen = true
			}
			if m.Verb == tern.VerbFrame {
				if strings.Contains(body, `"k":"diff"`) && strings.Contains(body, `+newTok`) {
					hasDiff = true
				}
				if strings.Contains(body, `"chatPart":"thought"`) && strings.Contains(body, `Check token boundaries first.`) {
					hasThought = true
				}
				if strings.Contains(body, `Streaming partial reply`) && strings.Contains(body, `"stream":true`) {
					hasStream = true
				}
				if strings.Contains(body, `["settle",`) {
					hasSettle = true
				}
				if strings.Contains(body, `"composerPart":"composer"`) && strings.Contains(body, `"k":"editor"`) {
					hasComposer = true
				}
			}
		}
		return hasOpen && hasDiff && hasThought && hasStream && hasSettle && hasComposer
	})

	// Confirm ViewerOpened acknowledged attention once.
	picker.mu.Lock()
	openedCount := len(picker.opened)
	picker.mu.Unlock()
	if openedCount != 1 {
		t.Fatalf("ViewerOpened count = %d, want 1", openedCount)
	}

	// Send malformed/unknown TSP input mid-session and ensure survival.
	peer.writeRaw("\x1b_tsp;e;{not-valid-json\x1b\\")
	peer.sendEvent(`{"ev":"future_unknown_ev","foo":123}`)
	peer.writeRaw("\x1b_tsp;z;unknown-verb\x1b\\")

	// Detach cleanly with Ctrl+] (0x1d).
	peer.writeRaw("\x1d")
	waitTernEvent(t, done)

	if runErr != nil || res.Action != ResultDetach {
		t.Fatalf("Run = (%+v, %v), want ResultDetach/nil", res, runErr)
	}
	// Verify close verb x was sent on detach.
	hasClose := false
	for _, m := range peer.messages() {
		if m.Verb == tern.VerbClose {
			hasClose = true
		}
	}
	if !hasClose || len(msgs) == 0 {
		t.Fatal("expected TSP close verb on Ctrl+] detach")
	}
	oscMu.Lock()
	gotOSC := append([]string(nil), oscStates...)
	oscMu.Unlock()
	if len(gotOSC) < 2 || gotOSC[len(gotOSC)-1] != "" {
		t.Fatalf("expected OSC status transitions ending in clear, got %v", gotOSC)
	}
}

func TestTSPHandshakeFallbacks(t *testing.T) {
	cases := []struct {
		name  string
		reply func(*tspWirePeer)
	}{
		{
			name: "plain terminal DA1 without hello",
			reply: func(p *tspWirePeer) {
				p.writeRaw("\x1b[?62;52;c")
			},
		},
		{
			name: "non-tern hello reply",
			reply: func(p *tspWirePeer) {
				p.sendReply(`{"r":"hello","v":1,"term":"otherterm","ver":"1.0","kinds":["col","row","text","md","editor","status","seg"],"features":["dock"],"apc":65536,"credits":2}`)
				p.writeRaw("\x1b[?62;52;c")
			},
		},
		{
			name: "tern missing dock feature",
			reply: func(p *tspWirePeer) {
				p.sendTernHello(tern.Kinds, []string{tern.TermFeatureFont}, 120)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer, inR, outW := newTSPWirePeer(true)
			defer peer.close()
			be := newSyntheticBackend("sess-fb", "abcdef0123456789abcdef0123456789", "codex", "codex")

			done := make(chan struct{})
			var res Result
			var err error
			go func() {
				defer close(done)
				res, err = Run(t.Context(), RunOptions{
					SessionID: "sess-fb",
					RunID:     "abcdef0123456789abcdef0123456789",
					Backend:   be,
					SessionOpts: tern.Options{
						In:         inR,
						Out:        outW,
						MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
						CancelRead: inR.Close,
						Timeout:    500 * time.Millisecond,
					},
				})
			}()

			peer.waitFor(t, "hello query", func(ms []tern.Message) bool {
				return len(ms) > 0 && ms[0].Verb == tern.VerbQuery
			})
			tc.reply(peer)
			waitTernEvent(t, done)

			if res.Action != ResultFallback || !IsCapabilityError(err) {
				t.Fatalf("case %s: got (%+v, %v), want ResultFallback + CapabilityError", tc.name, res, err)
			}
		})
	}
}

func TestGuardedSendNoDoubleSendAndInterrupt(t *testing.T) {
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	be := newSyntheticBackend("sess-guard", "11111111111111111111111111111111", "omp", "omp")
	be.sendDelay = 120 * time.Millisecond
	be.onSendStart = make(chan struct{}, 4)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Run(ctx, RunOptions{
			SessionID: "sess-guard",
			RunID:     "11111111111111111111111111111111",
			Backend:   be,
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			PollInterval: 60 * time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 100)
	peer.waitFor(t, "ready composer", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), `"sendable":true`) {
				return true
			}
		}
		return false
	})

	// 1. Slash command refused without calling SendReady; draft preserved!
	peer.writeRaw("/model\r")
	peer.waitFor(t, "slash refusal banner", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Slash and shell commands") {
				return true
			}
		}
		return false
	})
	if be.sendCalls.Load() != 0 {
		t.Fatalf("slash command must not call SendReady, got %d calls", be.sendCalls.Load())
	}

	// Clear draft via Ctrl+C (idle) and set PTY UnsubmittedDraft = true -> submit refused, local draft kept!
	peer.writeRaw("\x03")
	be.mu.Lock()
	be.readiness.UnsubmittedDraft = true
	be.mu.Unlock()
	peer.writeRaw("keep my local draft\r")
	peer.waitFor(t, "draft preserved refusal", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Not sent (draft preserved)") {
				return true
			}
		}
		return false
	})
	if be.sendCalls.Load() != 0 {
		t.Fatalf("SendReady must not be called when PTY has UnsubmittedDraft, got %d", be.sendCalls.Load())
	}

	// 2. Clear PTY UnsubmittedDraft and press Enter TWICE rapidly -> single-flight prevents double send!
	be.mu.Lock()
	be.readiness.UnsubmittedDraft = false
	be.mu.Unlock()
	peer.writeRaw("\r")
	waitTernEvent(t, be.onSendStart)
	peer.writeRaw("\r")
	peer.sendEvent(`{"ev":"send","sf":"ax-sess-gua-1","id":"dock.composer.ed","text":"duplicate"}`)

	peer.waitFor(t, "pending user echo", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "keep my local draft") && strings.Contains(string(m.Body), "waiting for harness echo") {
				return true
			}
		}
		return false
	})
	if got := be.sendCalls.Load(); got != 1 {
		t.Fatalf("expected single guarded send (no double send), got %d calls", got)
	}
	be.mu.Lock()
	sentTexts := append([]string(nil), be.sentTexts...)
	sentSeqs := append([]uint64(nil), be.sentSeqs...)
	be.mu.Unlock()
	if len(sentTexts) != 1 || sentTexts[0] != "keep my local draft" || sentSeqs[0] != 7 {
		t.Fatalf("unexpected sent record: texts=%v seqs=%v", sentTexts, sentSeqs)
	}

	// 3. Guarded interrupt when working via Ctrl+C.
	be.mu.Lock()
	be.readiness.Runtime.Activity = state.Working
	be.liveStatus.Phase = "working"
	be.mu.Unlock()
	peer.waitFor(t, "working state", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), `"chatPart":"working"`) {
				return true
			}
		}
		return false
	})
	peer.writeRaw("\x03")
	peer.waitFor(t, "interrupt confirmation", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Interrupt sent to harness") {
				return true
			}
		}
		return false
	})
	be.mu.Lock()
	gotInt := append([]uint64(nil), be.interrupts...)
	be.mu.Unlock()
	if len(gotInt) != 1 || gotInt[0] != 8 {
		t.Fatalf("expected guarded interrupt at seq 8, got %v", gotInt)
	}

	// 4. Ambiguous ErrStaged sets sendUncertain and blocks retry without double send!
	be.mu.Lock()
	be.readiness.Runtime.Activity = state.Idle
	be.liveStatus.Phase = "idle"
	be.readiness.Runtime.StoppedAt = time.Now().Add(time.Second)
	be.sendDelay = 0
	be.sendErr = mux.ErrTextStaged
	be.mu.Unlock()
	peer.waitFor(t, "idle again", func(ms []tern.Message) bool {
		for i := len(ms) - 1; i >= 0; i-- {
			if ms[i].Verb == tern.VerbFrame && strings.Contains(string(ms[i].Body), `"sendable":true`) {
				return true
			}
		}
		return false
	})
	peer.writeRaw("risky prompt\r")
	peer.waitFor(t, "unconfirmed delivery warning", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Delivery unconfirmed") {
				return true
			}
		}
		return false
	})
	callsBefore := be.sendCalls.Load()
	peer.writeRaw("retry attempt\r")
	peer.waitFor(t, "blocked retry warning", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Previous send was unconfirmed") {
				return true
			}
		}
		return false
	})
	if be.sendCalls.Load() != callsBefore {
		t.Fatal("ambiguous ErrStaged must block automatic or repeated sends until verified")
	}

	// The pending turn may still make Ctrl+C an interrupt. Delete only the
	// unsent retry, without issuing another command to the harness.
	peer.writeRaw("\x1d")
	peer.waitDraftGuard(t, "retry attempt")
	peer.writeRaw(strings.Repeat("\x7f", len("retry attempt")) + "\x1d")
	waitTernEvent(t, done)
}

func (p *tspWirePeer) waitDraftGuard(t *testing.T, draft string) {
	t.Helper()
	p.waitFor(t, "visible draft warning with intact composer", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Unsent draft:") {
				return editorText(ms, composerEditorID) == draft
			}
		}
		return false
	})
}

func TestDraftGuardNativeActions(t *testing.T) {
	const run = "11111111111111111111111111111111"
	be := newSyntheticBackend("session-a", run, "claude", "claude")
	for _, draft := range []string{"  ", "one\ntwo"} {
		c := client{id: "session-a", runID: run, editor: &editorState{}, opts: RunOptions{Backend: be}, sendCh: make(chan sendResultMsg, 1)}
		c.editor.Set(draft)
		for _, act := range []string{actDetach, actPicker} {
			c.notice = ""
			if _, done, err := c.handleInput(t.Context(), &tern.Action{Act: act}); done || err != nil || c.notice != draftExitNotice || c.editor.Text() != draft {
				t.Fatalf("%s did not protect draft: done=%v err=%v notice=%q", act, done, err, c.notice)
			}
		}
	}
	if be.sendCalls.Load() != 0 {
		t.Fatal("switch or detach sent the draft")
	}

	c := client{id: "session-a", runID: run, editor: &editorState{}, opts: RunOptions{Backend: be}, sendCh: make(chan sendResultMsg, 1)}
	c.editor.Set("first")
	for _, text := range []string{"other", "first"} {
		c.handleInput(t.Context(), &tern.Send{ID: composerEditorID, Text: text})
		c.applySendResult(waitTernEvent(t, c.sendCh))
		res, done, err := c.handleInput(t.Context(), &tern.Action{Act: actDetach})
		if err != nil || done != (text == "first") || (done && res.Action != ResultDetach) {
			t.Fatalf("detach after native send %q: done=%v err=%v result=%+v", text, done, err, res)
		}
	}
}

func TestTerminalSwitchPickerResizeRetentionAndReconnect(t *testing.T) {
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	be := newSyntheticBackend("sess-life", "22222222222222222222222222222222", "agy", "antigravity")
	base := time.Now().Add(-10 * time.Minute)
	for i := range 10 {
		be.turns = append(be.turns, session.Turn{
			Role: "user",
			Text: fmt.Sprintf("turn-%d", i),
			Time: base.Add(time.Duration(i) * time.Second),
		})
	}

	var termSwitched atomic.Int32
	var pausedCount, resumedCount atomic.Int32
	picker := &fakePicker{
		selected: broker.Info{ID: "sess-next", RunID: "33333333333333333333333333333333"},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})
	var res Result
	var runErr error
	go func() {
		defer close(done)
		res, runErr = Run(ctx, RunOptions{
			SessionID:        "sess-life",
			RunID:            "22222222222222222222222222222222",
			Backend:          be,
			Picker:           picker,
			MaxRetainedTurns: 4,
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			SwitchTerminal: func(_ context.Context, _ string) (broker.Info, error) {
				termSwitched.Add(1)
				return broker.Info{}, nil
			},
			PauseTTY: func() error {
				pausedCount.Add(1)
				return nil
			},
			ResumeTTY: func() error {
				resumedCount.Add(1)
				return nil
			},
			PollInterval: 60 * time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 120)

	// Verify bounded history trims to 4 turns + shows trimmed notice.
	peer.waitFor(t, "bounded history", func(ms []tern.Message) bool {
		for _, m := range ms {
			body := string(m.Body)
			if m.Verb == tern.VerbFrame && strings.Contains(body, "Showing latest 4 turns") && strings.Contains(body, "turn-9") && !strings.Contains(body, "turn-0") {
				return true
			}
		}
		return false
	})

	// Type local draft, resize, toggle visibility, and simulate surface Gone reconnect!
	peer.writeRaw("unsent draft")
	peer.waitFor(t, "draft rendered", func(ms []tern.Message) bool {
		return editorText(ms, composerEditorID) == "unsent draft"
	})
	peer.sendEvent(`{"ev":"resize","sf":"ax-sess-lif-1","cols":76,"cell":{"w":8,"h":17},"visible":true}`)
	peer.sendEvent(`{"ev":"visible","sf":"ax-sess-lif-1","visible":false}`)
	peer.sendEvent(`{"ev":"visible","sf":"ax-sess-lif-1","visible":true}`)

	// Surface Gone triggers clean reopen (ax-sess-lif-2) with draft intact!
	peer.sendEvent(`{"ev":"gone","sf":"ax-sess-lif-1","ids":["ax-sess-lif-1"]}`)
	peer.waitFor(t, "surface reopened after Gone", func(ms []tern.Message) bool {
		var reopened, restoredDraft bool
		for _, m := range ms {
			body := string(m.Body)
			if m.Verb == tern.VerbOpen && strings.Contains(body, `"id":"ax-sess-lif-2"`) {
				reopened = true
			}
			if reopened && m.Verb == tern.VerbFrame && strings.Contains(body, "unsent draft") {
				restoredDraft = true
			}
		}
		return reopened && restoredDraft
	})

	// Transient backend error -> reconnecting banner -> recovers cleanly.
	be.mu.Lock()
	be.snapshotErr = errors.New("temporary read hiccup")
	be.mu.Unlock()
	peer.waitFor(t, "reconnecting status", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Reconnecting to managed Session") {
				return true
			}
		}
		return false
	})
	be.mu.Lock()
	be.snapshotErr = nil
	be.mu.Unlock()

	// Explicit switch to real terminal via Ctrl+T (0x14): Remove -> SwitchTerminal -> Reopen!
	peer.writeRaw("\x14")
	peer.waitFor(t, "remove and reopen around terminal switch", func(ms []tern.Message) bool {
		var sawClose, sawReopen bool
		for _, m := range ms {
			body := string(m.Body)
			if m.Verb == tern.VerbClose && strings.Contains(body, `"id":"ax-sess-lif-2"`) {
				sawClose = true
			}
			if sawClose && m.Verb == tern.VerbOpen && strings.Contains(body, `"id":"ax-sess-lif-3"`) {
				sawReopen = true
			}
		}
		return sawClose && sawReopen && termSwitched.Load() == 1
	})
	if pausedCount.Load() != 1 || resumedCount.Load() != 1 {
		t.Fatalf("TTY pause/resume counts = (%d, %d), want (1, 1)", pausedCount.Load(), resumedCount.Load())
	}

	// A switch cannot replace this viewer while the composer holds a draft.
	peer.writeRaw("\x13a")
	peer.waitDraftGuard(t, "unsent draft")
	picker.mu.Lock()
	picks := picker.calls
	picker.mu.Unlock()
	if picks != 0 || pausedCount.Load() != 1 || be.sendCalls.Load() != 0 {
		t.Fatal("blocked switch opened the picker, suspended chat or submitted the draft")
	}
	peer.writeRaw("\r")
	peer.waitFor(t, "confirmed send clears composer", func(ms []tern.Message) bool {
		return be.sendCalls.Load() == 1 && editorText(ms, composerEditorID) == ""
	})
	peer.writeRaw("\x13a")
	waitTernEvent(t, done)

	if runErr != nil || res.Action != ResultSwitchSession || res.NextSession.ID != "sess-next" || res.NextSession.RunID != "33333333333333333333333333333333" {
		t.Fatalf("Ctrl+S a switch result = (%+v, %v), want ResultSwitchSession sess-next", res, runErr)
	}
}

// TestSupportedHarnessTranscriptsRenderRealTSP verifies real on-disk synthetic
// transcripts for OMP, agy (antigravity), Claude, and Codex parse through AX's
// real session.RecentTurnsWithTrace and render styled TSP turns, thinking, tool
// cards, and structured diffs.
func TestSupportedHarnessTranscriptsRenderRealTSP(t *testing.T) {
	dir := t.TempDir()
	now := "2026-12-26T07:00:00Z"

	claudePath := dir + "/claude.jsonl"
	writeFixtureFile(t, claudePath, strings.Join([]string{
		`{"type":"user","timestamp":"` + now + `","message":{"role":"user","content":"fix bug"}}`,
		`{"type":"assistant","timestamp":"` + now + `","message":{"role":"assistant","model":"claude-opus-4-6","content":[{"type":"thinking","thinking":"Inspecting bug"},{"type":"tool_use","id":"c1","name":"Edit","input":{"file_path":"app.go","old_string":"a := 1","new_string":"a := 2"}}]}}`,
		`{"type":"user","timestamp":"` + now + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"ok"}]}}`,
		`{"type":"assistant","timestamp":"` + now + `","message":{"role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"Fixed in app.go."}]}}`,
	}, "\n")+"\n")

	codexPath := dir + "/codex.jsonl"
	writeFixtureFile(t, codexPath, strings.Join([]string{
		`{"timestamp":"` + now + `","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"patch file"}]}}`,
		`{"timestamp":"` + now + `","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"Checking patch"}]}}`,
		`{"timestamp":"` + now + `","type":"response_item","payload":{"type":"custom_tool_call","call_id":"x1","name":"apply_patch","input":"*** Begin Patch\n*** Update File: main.go\n@@\n-old\n+new\n*** End Patch"}}`,
		`{"timestamp":"` + now + `","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"x1","output":"Success"}}`,
		`{"timestamp":"` + now + `","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Patched main.go."}]}}`,
	}, "\n")+"\n")

	ompPath := dir + "/omp.jsonl"
	writeFixtureFile(t, ompPath, strings.Join([]string{
		`{"type":"session","id":"omp-1","timestamp":"` + now + `","cwd":"` + strings.ReplaceAll(dir, `\`, `/`) + `"}`,
		`{"type":"message","timestamp":"` + now + `","message":{"role":"user","content":"run check"}}`,
		`{"type":"message","timestamp":"` + now + `","message":{"role":"assistant","model":"gpt-5.4","content":[{"type":"toolCall","id":"o1","name":"edit","intent":"Edit lib.go","arguments":{"intent":"Edit lib.go"}}]}}`,
		`{"type":"message","timestamp":"` + now + `","message":{"role":"toolResult","toolCallId":"o1","toolName":"edit","content":[{"type":"text","text":"edited lib.go"}]}}`,
		`{"type":"message","timestamp":"` + now + `","message":{"role":"assistant","model":"gpt-5.4","content":[{"type":"text","text":"OMP check passed."}]}}`,
	}, "\n")+"\n")

	agyPath := dir + "/agy.jsonl"
	writeFixtureFile(t, agyPath, strings.Join([]string{
		`{"type":"USER_INPUT","source":"USER_EXPLICIT","created_at":"` + now + `","content":"<USER_REQUEST>\ncheck agy\n</USER_REQUEST>\n<ADDITIONAL_METADATA>x</ADDITIONAL_METADATA>"}`,
		`{"type":"PLANNER_RESPONSE","created_at":"` + now + `","model":"gemini-3-pro","thinking":"Checking agy files","tool_calls":[{"name":"edit_file","args":{"Path":"agy.go","Target":"oldA","Replacement":"newA"}}]}`,
		`{"type":"GENERIC","created_at":"` + now + `","status":"DONE","content":"ok"}`,
		`{"type":"PLANNER_RESPONSE","created_at":"` + now + `","model":"gemini-3-pro","content":"AGY edit done."}`,
	}, "\n")+"\n")

	cases := []struct {
		name    string
		format  string
		path    string
		wantSub []string
	}{
		{"claude", "claude", claudePath, []string{`"chatPart":"prompt"`, `"chatPart":"thought"`, `"k":"tool"`, `"k":"diff"`, `Fixed in app.go.`}},
		{"codex", "codex", codexPath, []string{`"chatPart":"prompt"`, `"chatPart":"thought"`, `"k":"tool"`, `"k":"diff"`, `Patched main.go.`}},
		// OMP intentionally exposes public action labels and tool results (not raw thoughts/patches) in RecentOMPTrace.
		{"omp", "omp", ompPath, []string{`"chatPart":"prompt"`, `"k":"tool"`, `Edit lib.go`, `edited lib.go`, `OMP check passed.`}},
		{"agy", "antigravity", agyPath, []string{`"chatPart":"prompt"`, `"chatPart":"thought"`, `"k":"tool"`, `"k":"diff"`, `AGY edit done.`}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			turns := session.RecentTurnsWithTrace(tc.format, tc.name+"-1", tc.path, "", false, 50)
			if len(turns) == 0 {
				t.Fatalf("no turns parsed for %s", tc.name)
			}
			peer, inR, outW := newTSPWirePeer(true)
			defer peer.close()
			be := newSyntheticBackend(tc.name+"-1", "44444444444444444444444444444444", tc.name, tc.format)
			be.turns = turns

			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = Run(t.Context(), RunOptions{
					SessionID: tc.name + "-1",
					RunID:     "44444444444444444444444444444444",
					Backend:   be,
					SessionOpts: tern.Options{
						In:         inR,
						Out:        outW,
						MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
						CancelRead: inR.Close,
						Timeout:    2 * time.Second,
					},
					PollInterval: 60 * time.Millisecond,
				})
			}()

			peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
			peer.sendTernHello(nil, nil, 120)
			peer.waitFor(t, tc.name+" rendered TSP", func(ms []tern.Message) bool {
				var combined strings.Builder
				for _, m := range ms {
					if m.Verb == tern.VerbFrame {
						combined.Write(m.Body)
					}
				}
				all := combined.String()
				for _, sub := range tc.wantSub {
					if !strings.Contains(all, sub) {
						return false
					}
				}
				return true
			})
			peer.writeRaw("\x1d")
			waitTernEvent(t, done)
		})
	}
}

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

type stubCloser struct {
	mu     sync.Mutex
	closed int
}

func (s *stubCloser) Close() error {
	s.mu.Lock()
	s.closed++
	s.mu.Unlock()
	return nil
}

func (s *stubCloser) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func TestRegisterClientLifecycleAndFallback(t *testing.T) {
	t.Run("registered across Ctrl+T and closed on detach", func(t *testing.T) {
		peer, inR, outW := newTSPWirePeer(true)
		defer peer.close()

		be := newSyntheticBackend("sess-reg", "55555555555555555555555555555555", "claude", "claude")
		closer := &stubCloser{}
		var regCalls int
		var closedDuringTerm int

		done := make(chan struct{})
		var res Result
		var runErr error
		go func() {
			defer close(done)
			res, runErr = Run(t.Context(), RunOptions{
				SessionID: "sess-reg",
				RunID:     "55555555555555555555555555555555",
				Backend:   be,
				RegisterClient: func(_ context.Context, id, runID string) (io.Closer, error) {
					if id != "sess-reg" || runID != "55555555555555555555555555555555" {
						return nil, fmt.Errorf("unexpected id/run: %s/%s", id, runID)
					}
					regCalls++
					return closer, nil
				},
				SwitchTerminal: func(context.Context, string) (broker.Info, error) {
					closedDuringTerm = closer.count()
					return broker.Info{}, nil
				},
				SessionOpts: tern.Options{
					In:         inR,
					Out:        outW,
					MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
					CancelRead: inR.Close,
					Timeout:    2 * time.Second,
				},
				PollInterval: 60 * time.Millisecond,
			})
		}()

		peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
		peer.sendTernHello(nil, nil, 120)
		peer.waitFor(t, "initial frame", func(ms []tern.Message) bool {
			for _, m := range ms {
				if m.Verb == tern.VerbFrame {
					return true
				}
			}
			return false
		})

		// Ctrl+T must keep registration open during SwitchTerminal and after return.
		peer.writeRaw("\x14")
		peer.waitFor(t, "returned from terminal", func(ms []tern.Message) bool {
			for _, m := range ms {
				if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Returned from Terminal") {
					return true
				}
			}
			return false
		})
		if closedDuringTerm != 0 || closer.count() != 0 {
			t.Fatalf("registration closed prematurely during/after Ctrl+T: during=%d after=%d", closedDuringTerm, closer.count())
		}

		// Ctrl+] must close registration cleanly.
		peer.writeRaw("\x1d")
		waitTernEvent(t, done)
		if runErr != nil || res.Action != ResultDetach {
			t.Fatalf("Run = (%+v, %v), want ResultDetach/nil", res, runErr)
		}
		if regCalls != 1 || closer.count() != 1 {
			t.Fatalf("regCalls=%d closed=%d, want 1/1", regCalls, closer.count())
		}
	})

	t.Run("registration error falls back cleanly", func(t *testing.T) {
		peer, inR, outW := newTSPWirePeer(true)
		defer peer.close()

		be := newSyntheticBackend("sess-reg-err", "66666666666666666666666666666666", "claude", "claude")
		done := make(chan struct{})
		var res Result
		var runErr error
		go func() {
			defer close(done)
			res, runErr = Run(t.Context(), RunOptions{
				SessionID: "sess-reg-err",
				RunID:     "66666666666666666666666666666666",
				Backend:   be,
				RegisterClient: func(context.Context, string, string) (io.Closer, error) {
					return nil, errors.New("unverified terminal viewer")
				},
				SessionOpts: tern.Options{
					In:         inR,
					Out:        outW,
					MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
					CancelRead: inR.Close,
					Timeout:    2 * time.Second,
				},
				PollInterval: 60 * time.Millisecond,
			})
		}()

		peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
		peer.sendTernHello(nil, nil, 120)
		waitTernEvent(t, done)
		if res.Action != ResultFallback || runErr == nil || !strings.Contains(runErr.Error(), "unverified terminal viewer") {
			t.Fatalf("Run = (%+v, %v), want ResultFallback + unverified terminal viewer", res, runErr)
		}
	})
}

func TestHiddenSurfaceContinuesPollingTranscriptAndStatus(t *testing.T) {
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	be := newSyntheticBackend("sess-hidden", "77777777777777777777777777777777", "pi", "pi")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Run(t.Context(), RunOptions{
			SessionID: "sess-hidden",
			RunID:     "77777777777777777777777777777777",
			Backend:   be,
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			PollInterval: 50 * time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 100)
	peer.waitFor(t, "initial frame", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame {
				return true
			}
		}
		return false
	})

	// Simulate headless daemon or background tab sending visible:false.
	peer.sendEvent(`{"ev":"resize","sf":"ax-sess-hid-1","cols":80,"cell":{"w":8,"h":17},"visible":false}`)
	peer.sendEvent(`{"ev":"visible","sf":"ax-sess-hid-1","visible":false}`)

	// Append a new transcript turn while hidden; polling must still observe and render it.
	be.mu.Lock()
	be.turns = []session.Turn{
		{Role: "user", Text: "from tmux"},
		{Role: "assistant", Text: "receipt-from-tmux"},
	}
	be.mu.Unlock()

	peer.waitFor(t, "hidden surface renders polled reply", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "receipt-from-tmux") {
				return true
			}
		}
		return false
	})

	peer.writeRaw("\x1d")
	waitTernEvent(t, done)
}

func TestInitialRebindPropagatesToCtrlTFallbackAndOSC(t *testing.T) {
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	const provID = "11111111-1111-4111-8111-111111111111"
	const nativeID = "22222222-2222-4222-8222-222222222222"
	const runID = "88888888888888888888888888888888"

	be := newSyntheticBackend(provID, runID, "codex", "codex")
	be.info.LaunchID = provID
	be.info.InitialLaunch = false // direct ax codex / ax new without ExpectLaunch
	be.info.Switched = false
	be.info.NativeVerified = false

	var rebindMu sync.Mutex
	var reboundIDs []string
	var termIDs []string

	done := make(chan struct{})
	var res Result
	go func() {
		defer close(done)
		res, _ = Run(t.Context(), RunOptions{
			SessionID: provID,
			RunID:     runID,
			Backend:   be,
			OnRebind: func(id string) {
				rebindMu.Lock()
				reboundIDs = append(reboundIDs, id)
				rebindMu.Unlock()
			},
			SwitchTerminal: func(_ context.Context, curID string) (broker.Info, error) {
				rebindMu.Lock()
				termIDs = append(termIDs, curID)
				rebindMu.Unlock()
				return broker.Info{}, nil
			},
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			PollInterval:   50 * time.Millisecond,
			SubviewerDrain: time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 100)
	peer.waitFor(t, "initial frame", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame {
				return true
			}
		}
		return false
	})

	// Simulate Codex/agy/OpenCode publishing its first verified native ID with InitialLaunch==false.
	be.mu.Lock()
	be.info.ID = nativeID
	be.info.Switched = false
	be.info.NativeVerified = true
	be.turns = []session.Turn{{Role: "assistant", Text: "Rebound ok"}}
	be.mu.Unlock()

	peer.waitFor(t, "rebound turn rendered", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Rebound ok") {
				return true
			}
		}
		return false
	})

	// Ctrl+T must receive the rebound nativeID, not the stale provisional ID.
	peer.writeRaw("\x14")
	peer.waitFor(t, "returned from terminal", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Returned from Terminal") {
				return true
			}
		}
		return false
	})

	peer.writeRaw("\x1d")
	waitTernEvent(t, done)

	rebindMu.Lock()
	gotRebound := append([]string(nil), reboundIDs...)
	gotTermIDs := append([]string(nil), termIDs...)
	rebindMu.Unlock()
	if len(gotRebound) != 1 || gotRebound[0] != nativeID {
		t.Fatalf("OnRebind = %v, want [%s]", gotRebound, nativeID)
	}
	if len(gotTermIDs) != 1 || gotTermIDs[0] != nativeID {
		t.Fatalf("SwitchTerminal IDs = %v, want [%s]", gotTermIDs, nativeID)
	}
	if res.SessionID != nativeID {
		t.Fatalf("Result.SessionID = %q, want %q", res.SessionID, nativeID)
	}
}

func TestCtrlTNonTurnInputUnwedgesAndUIMirrorsGuard(t *testing.T) {
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	const sid = "sess-unwedge"
	const runID = "99999999999999999999999999999999"
	be := newSyntheticBackend(sid, runID, "claude", "claude")
	// Simulate another terminal pressing non-turn keys (LastInputAt set, StoppedAt zero).
	be.readiness.InputSeq = 9
	be.readiness.LastInputAt = time.Now()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Run(t.Context(), RunOptions{
			SessionID: sid,
			RunID:     runID,
			Backend:   be,
			SwitchTerminal: func(_ context.Context, _ string) (broker.Info, error) {
				// Simulate non-turn keys inside Ctrl+T (e.g. accepting trust prompt / /model).
				be.mu.Lock()
				be.readiness.InputSeq = 10
				be.readiness.LastInputAt = time.Now()
				be.readiness.UnsubmittedDraft = false
				be.mu.Unlock()
				return broker.Info{}, nil
			},
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			PollInterval:   50 * time.Millisecond,
			SubviewerDrain: time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 100)

	// UI MUST mirror the unconfirmed-input guard (not falsely show ready).
	peer.waitFor(t, "unconfirmed input banner", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Unconfirmed input from another terminal") {
				return true
			}
		}
		return false
	})

	// Typing and pressing Enter before Ctrl+T must refuse and preserve draft.
	peer.writeRaw("after trust\r")
	peer.waitFor(t, "refused before Ctrl+T", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Not sent (draft preserved)") {
				return true
			}
		}
		return false
	})
	if be.sendCalls.Load() != 0 {
		t.Fatalf("expected 0 sends before Ctrl+T confirmation, got %d", be.sendCalls.Load())
	}

	// Clean Ctrl+T return snapshots verified idle InputSeq=10 without time decay.
	peer.writeRaw("\x14")
	peer.waitFor(t, "returned and sendable", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Returned from Terminal") {
				return true
			}
		}
		return false
	})

	// Pressing Enter now delivers the preserved draft cleanly!
	peer.writeRaw("\r")
	peer.waitFor(t, "sent after Ctrl+T return", func(ms []tern.Message) bool {
		return be.sendCalls.Load() == 1 && editorText(ms, composerEditorID) == ""
	})

	peer.writeRaw("\x1d")
	waitTernEvent(t, done)
}

func TestEndedSessionClosesRegistrationAndCtrlTAfterNewPreservesDraft(t *testing.T) {
	t.Run("snapshot ended closes registration immediately before Ctrl+]", func(t *testing.T) {
		peer, inR, outW := newTSPWirePeer(true)
		defer peer.close()

		be := newSyntheticBackend("sess-endreg", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "omp", "omp")
		closer := &stubCloser{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = Run(t.Context(), RunOptions{
				SessionID: "sess-endreg",
				RunID:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Backend:   be,
				RegisterClient: func(context.Context, string, string) (io.Closer, error) {
					return closer, nil
				},
				SessionOpts: tern.Options{
					In:         inR,
					Out:        outW,
					MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
					CancelRead: inR.Close,
					Timeout:    2 * time.Second,
				},
				PollInterval: 50 * time.Millisecond,
			})
		}()

		peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
		peer.sendTernHello(nil, nil, 100)
		peer.waitFor(t, "initial frame", func(ms []tern.Message) bool {
			for _, m := range ms {
				if m.Verb == tern.VerbFrame {
					return true
				}
			}
			return false
		})

		// Simulate /new switching run away while tab stays open.
		be.mu.Lock()
		be.alive = false
		be.runChanged = true
		be.mu.Unlock()

		peer.waitFor(t, "ended view and closed registration", func(ms []tern.Message) bool {
			if closer.count() == 0 {
				return false
			}
			for _, m := range ms {
				if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Managed Session switched") {
					return true
				}
			}
			return false
		})

		peer.writeRaw("\x1d")
		waitTernEvent(t, done)
	})

	t.Run("Ctrl+T return after /new stays in view-only mode preserving draft", func(t *testing.T) {
		peer, inR, outW := newTSPWirePeer(true)
		defer peer.close()

		be := newSyntheticBackend("sess-ctnew", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "claude", "claude")
		closer := &stubCloser{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = Run(t.Context(), RunOptions{
				SessionID: "sess-ctnew",
				RunID:     "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				Backend:   be,
				RegisterClient: func(context.Context, string, string) (io.Closer, error) {
					return closer, nil
				},
				SwitchTerminal: func(context.Context, string) (broker.Info, error) {
					// Simulate /new during Ctrl+T.
					be.mu.Lock()
					be.alive = false
					be.runChanged = true
					be.mu.Unlock()
					return broker.Info{}, nil
				},
				SessionOpts: tern.Options{
					In:         inR,
					Out:        outW,
					MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
					CancelRead: inR.Close,
					Timeout:    2 * time.Second,
				},
				PollInterval:   50 * time.Millisecond,
				SubviewerDrain: time.Millisecond,
			})
		}()

		peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
		peer.sendTernHello(nil, nil, 100)
		peer.writeRaw("precious draft")
		peer.waitFor(t, "draft typed", func(ms []tern.Message) bool {
			return editorText(ms, composerEditorID) == "precious draft"
		})

		peer.writeRaw("\x14")
		peer.waitFor(t, "ended view preserves draft and closes reg", func(ms []tern.Message) bool {
			if closer.count() == 0 {
				return false
			}
			for _, m := range ms {
				body := string(m.Body)
				if m.Verb == tern.VerbFrame && strings.Contains(body, "switched via /new") && strings.Contains(body, "precious draft") {
					return true
				}
			}
			return false
		})

		peer.writeRaw("\x1d")
		peer.waitDraftGuard(t, "precious draft")
		peer.writeRaw("\x03\x1d")
		waitTernEvent(t, done)
	})

	t.Run("Ctrl+T -> Ctrl+S a returns ResultSwitchSession cleanly without leaking surface", func(t *testing.T) {
		peer, inR, outW := newTSPWirePeer(true)
		defer peer.close()

		be := newSyntheticBackend("sess-ctsw", "cccccccccccccccccccccccccccccccc", "claude", "claude")
		closer := &stubCloser{}
		nextInfo := broker.Info{ID: "sess-target", RunID: "dddddddddddddddddddddddddddddddd"}

		done := make(chan struct{})
		var res Result
		var runErr error
		go func() {
			defer close(done)
			res, runErr = Run(t.Context(), RunOptions{
				SessionID: "sess-ctsw",
				RunID:     "cccccccccccccccccccccccccccccccc",
				Backend:   be,
				RegisterClient: func(context.Context, string, string) (io.Closer, error) {
					return closer, nil
				},
				SwitchTerminal: func(context.Context, string) (broker.Info, error) {
					return nextInfo, nil
				},
				SessionOpts: tern.Options{
					In:         inR,
					Out:        outW,
					MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
					CancelRead: inR.Close,
					Timeout:    2 * time.Second,
				},
				PollInterval:   50 * time.Millisecond,
				SubviewerDrain: time.Millisecond,
			})
		}()

		peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
		peer.sendTernHello(nil, nil, 100)
		peer.waitFor(t, "initial frame", func(ms []tern.Message) bool {
			for _, m := range ms {
				if m.Verb == tern.VerbFrame {
					return true
				}
			}
			return false
		})

		peer.writeRaw("private text\x14")
		peer.waitDraftGuard(t, "private text")
		if closer.count() != 0 || be.sendCalls.Load() != 0 {
			t.Fatal("Terminal picker dropped the original registration or sent the draft")
		}
		peer.writeRaw("\x03\x14")
		waitTernEvent(t, done)
		if runErr != nil || res.Action != ResultSwitchSession || res.NextSession.ID != "sess-target" {
			t.Fatalf("Ctrl+T switch = (%+v, %v), want ResultSwitchSession sess-target", res, runErr)
		}
		if closer.count() == 0 {
			t.Fatal("registration not closed on Ctrl+T session switch")
		}
		sawClose := false
		for _, m := range peer.messages() {
			if m.Verb == tern.VerbClose {
				sawClose = true
			}
		}
		if !sawClose {
			t.Fatal("expected VerbClose before switching session from Ctrl+T")
		}
	})
}

func TestProviderErrorRecoveryAndFailClosedBrokerReadiness(t *testing.T) {
	// Finding #6: readinessFromBroker MUST NEVER synthesize PTYReady=true when
	// verified service ACPReadiness evidence is missing.
	r := readinessFromBroker(broker.ReadyStatus{
		Info:           broker.Info{ID: "s1", RunID: "r1"},
		RawMode:        true,
		ForegroundOK:   true,
		BracketedPaste: true,
		HasOutput:      true,
	})
	if r.PTYReady {
		t.Fatalf("readinessFromBroker synthesized PTYReady=true: %+v", r)
	}

	// Finding #5: FeedPhase == "error" shows amber warning and permits human retry.
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	be := newSyntheticBackend("sess-err", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "omp", "omp")
	be.readiness.FeedPhase = "error"
	be.feedEvent = &FeedEvent{Source: "omp", Seq: 3, At: time.Now().UnixMilli(), Phase: "error", Error: "rate"}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Run(t.Context(), RunOptions{
			SessionID: "sess-err",
			RunID:     "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
			Backend:   be,
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			PollInterval: 50 * time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 100)
	peer.waitFor(t, "provider error retry banner", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "provider error") {
				return true
			}
		}
		return false
	})

	peer.writeRaw("retry now\r")
	peer.waitFor(t, "retry sent despite error feed phase", func(ms []tern.Message) bool {
		return be.sendCalls.Load() == 1 && editorText(ms, composerEditorID) == ""
	})

	peer.writeRaw("\x1d")
	waitTernEvent(t, done)
}

func TestInterruptSingleFlightAndDoubleTapProtection(t *testing.T) {
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	be := newSyntheticBackend("sess-int", "ffffffffffffffffffffffffffffffff", "claude", "claude")
	be.readiness.Runtime.Activity = state.Working

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Run(t.Context(), RunOptions{
			SessionID: "sess-int",
			RunID:     "ffffffffffffffffffffffffffffffff",
			Backend:   be,
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			PollInterval: 50 * time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 100)
	peer.waitFor(t, "working state", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Working") {
				return true
			}
		}
		return false
	})

	// Rapid double Ctrl+C must deliver ONLY 1 InterruptReady (never kill the harness).
	peer.writeRaw("\x03")
	time.Sleep(15 * time.Millisecond)
	peer.writeRaw("\x03")
	peer.waitFor(t, "first interrupt confirmed", func(_ []tern.Message) bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		return len(be.interrupts) == 1
	})
	// Even a third Ctrl+C on the same InputSeq while waiting to stop must NOT send another 0x03.
	peer.writeRaw("\x03")
	peer.waitFor(t, "duplicate interrupt suppressed", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Interrupt already sent") {
				return true
			}
		}
		return false
	})
	be.mu.Lock()
	gotInt := len(be.interrupts)
	be.mu.Unlock()
	if gotInt != 1 {
		t.Fatalf("interrupt count = %d, want 1", gotInt)
	}

	peer.writeRaw("\x1d")
	waitTernEvent(t, done)
}

func TestTypingDoesNotStarvePollingAndCachesStayBounded(t *testing.T) {
	// Verify memoCache pruning keeps map bounded to MaxRetainedTurns.
	memo := map[string]memoSlot{}
	caps := tern.Caps{Term: "tern", Kinds: tern.Kinds, Features: []string{tern.TermFeatureDock}}
	var turns []session.Turn
	for i := range 50 {
		turns = append(turns, session.Turn{Role: "assistant", Text: fmt.Sprintf("msg-%d", i)})
	}
	rs := renderState{
		SessionID: "s-mem",
		RunID:     "1234567890abcdef1234567890abcdef",
		Caps:      caps,
		MaxTurns:  6,
		Turns:     turns[:20],
		Editor:    &editorState{},
		MemoCache: memo,
	}
	b1 := rs.build()
	if len(memo) > 6 || len(b1.ActiveKeys) > 6 {
		t.Fatalf("initial cache not bounded: memo=%d active=%d", len(memo), len(b1.ActiveKeys))
	}
	rs.Turns = turns
	b2 := rs.build()
	if len(memo) > 6 || len(b2.ActiveKeys) > 6 {
		t.Fatalf("pruned cache grew unbounded: memo=%d active=%d", len(memo), len(b2.ActiveKeys))
	}

	// Verify continuous typing does NOT starve polling.
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	be := newSyntheticBackend("sess-poll", "1234567890abcdef1234567890abcdef", "pi", "pi")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Run(t.Context(), RunOptions{
			SessionID: "sess-poll",
			RunID:     "1234567890abcdef1234567890abcdef",
			Backend:   be,
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			PollInterval: 60 * time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 100)
	peer.waitFor(t, "initial frame", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame {
				return true
			}
		}
		return false
	})

	be.mu.Lock()
	be.turns = []session.Turn{{Role: "assistant", Text: "streamed while typing"}}
	be.mu.Unlock()

	// Type continuously every 20ms (< 60ms poll interval) while waiting for the new turn!
	stopTyping := make(chan struct{})
	stoppedTyping := make(chan struct{})
	go func() {
		defer close(stoppedTyping)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopTyping:
				return
			case <-ticker.C:
				peer.writeRaw("a")
			}
		}
	}()
	peer.waitFor(t, "polled turn arrived during continuous typing", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "streamed while typing") {
				return true
			}
		}
		return false
	})
	close(stopTyping)
	waitTernEvent(t, stoppedTyping)
	peer.writeRaw("\x03\x1d")
	waitTernEvent(t, done)
}

func TestParallelToolPrefixCollisionAndPendingPromptClear(t *testing.T) {
	// Finding #10: two active tool calls sharing a 30-char prefix must not collide!
	caps := tern.Caps{Term: "tern", Kinds: tern.Kinds, Features: []string{tern.TermFeatureDock}}
	prefix := "call_abcdefghijklmnopqrstuvwx"
	rs := renderState{
		SessionID: "s-dup",
		RunID:     "abcdef0123456789abcdef0123456789",
		Caps:      caps,
		Editor:    &editorState{},
		LiveStatus: session.LiveStatus{
			Active: []session.TraceItem{
				{Kind: "tool", ID: prefix + "_1", Name: "bash", Summary: "first", Status: "running"},
				{Kind: "tool", ID: prefix + "_2", Name: "bash", Summary: "second", Status: "running"},
			},
		},
	}
	built := rs.build()
	// Render through real Tern SDK Surface to prove zero DuplicateKeyError!
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()
	sessDone := make(chan *tern.Session, 1)
	go func() {
		s, _ := tern.Connect(t.Context(), tern.Options{
			In:         inR,
			Out:        outW,
			MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
			CancelRead: inR.Close,
			Timeout:    2 * time.Second,
		})
		sessDone <- s
	}()
	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 100)
	s := <-sessDone
	if s == nil {
		t.Fatal("tern.Connect failed")
	}
	defer s.Close()
	sf, err := s.Open(tern.SurfaceOptions{ID: "dup-check", Mode: tern.Inline, Chat: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := sf.Render(built.View); err != nil {
		t.Fatalf("parallel tool prefix collision broke sf.Render: %v", err)
	}

	// Finding #10b: pendingPrompt clears even when harness normalizes user text.
	now := time.Now()
	c := &client{
		pendingPrompt:    "raw prompt text",
		pendingTurnCount: 1,
		pendingSentAt:    now,
		turns: []session.Turn{
			{Role: "user", Text: "older", Time: now.Add(-10 * time.Second)},
			{Role: "user", Text: "normalized prompt...", Time: now},
		},
	}
	if !c.shouldClearPendingPrompt() {
		t.Fatal("pendingPrompt did not clear on newer normalized user turn")
	}
}

func TestOSCForceReemitVerifiedGatingAndNoDraftWorking(t *testing.T) {
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	be := newSyntheticBackend("sess-osc", "0102030405060708090a0b0c0d0e0f10", "claude", "claude")
	be.info.NativeVerified = false

	type oscCall struct {
		st          string
		verified    bool
		force       bool
		clearResume bool
	}
	var oscMu sync.Mutex
	var calls []oscCall

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Run(t.Context(), RunOptions{
			SessionID: "sess-osc",
			RunID:     "0102030405060708090a0b0c0d0e0f10",
			Backend:   be,
			SwitchTerminal: func(context.Context, string) (broker.Info, error) {
				return broker.Info{}, nil
			},
			StatusReport: func(st string, verified, force, clearResume bool) {
				oscMu.Lock()
				calls = append(calls, oscCall{st, verified, force, clearResume})
				oscMu.Unlock()
			},
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			PollInterval:   50 * time.Millisecond,
			SubviewerDrain: time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
	peer.sendTernHello(nil, nil, 100)
	peer.writeRaw("typing draft")
	peer.waitFor(t, "draft typed", func(ms []tern.Message) bool {
		return editorText(ms, composerEditorID) == "typing draft"
	})

	oscMu.Lock()
	for _, call := range calls {
		if call.st == "working" {
			oscMu.Unlock()
			t.Fatalf("local draft fabricated OSC state=working: %+v", calls)
		}
		if call.verified {
			oscMu.Unlock()
			t.Fatalf("unverified session marked verified for OSC 7577: %+v", calls)
		}
	}
	oscMu.Unlock()

	// Verify native identity -> Ctrl+T return must force re-emit with verified=true.
	be.mu.Lock()
	be.info.NativeVerified = true
	be.mu.Unlock()
	peer.writeRaw("\x14")
	peer.waitFor(t, "forced verified OSC report after Ctrl+T", func(_ []tern.Message) bool {
		oscMu.Lock()
		defer oscMu.Unlock()
		for _, call := range calls {
			if call.force && call.verified && call.st == "idle" {
				return true
			}
		}
		return false
	})

	// Session ends -> must clear OSC 7577 immediately with verified=false, clearResume=true.
	be.mu.Lock()
	be.alive = false
	be.mu.Unlock()
	peer.waitFor(t, "ended revokes OSC 7577", func(_ []tern.Message) bool {
		oscMu.Lock()
		defer oscMu.Unlock()
		for _, call := range calls {
			if call.st == "done" && !call.verified && call.clearResume {
				return true
			}
		}
		return false
	})

	peer.writeRaw("\x03\x1d")
	waitTernEvent(t, done)
}
