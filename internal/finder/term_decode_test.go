package finder

import (
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func decodeBytes(bytes <-chan byte, out chan<- ev, stop <-chan struct{}) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	decodeInput(func(timeout time.Duration) (byte, error) {
		var expired <-chan time.Time
		if timeout > 0 {
			timer.Reset(timeout)
			expired = timer.C
		}
		select {
		case b, ok := <-bytes:
			timer.Stop()
			if ok {
				return b, nil
			}
		case <-expired:
			return 0, os.ErrDeadlineExceeded
		case <-stop:
		}
		return 0, io.EOF
	}, out, stop)
}

func decodeString(t *testing.T, s string) []ev {
	t.Helper()
	bytes := make(chan byte, len(s))
	for i := 0; i < len(s); i++ {
		bytes <- s[i]
	}
	close(bytes)
	out := make(chan ev, len(s)+8)
	stop := make(chan struct{})
	decodeBytes(bytes, out, stop)
	close(out)
	var evs []ev
	for e := range out {
		evs = append(evs, e)
	}
	return evs
}

func TestDecodeSequences(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []ev
	}{
		{"held navigation ignores release and modifiers", "h\x1b[104;1:2u\x1b[104;1:3u\x1b[106;1:1u\x1b[106;1:2u\x1b[107;1:2u\x1b[108;1:2u\x1b[108;5:2u", []ev{{t: evRune, r: 'h'}, {t: evRune, r: 'h'}, {t: evRune, r: 'j'}, {t: evRune, r: 'j'}, {t: evRune, r: 'k'}, {t: evRune, r: 'l'}}},
		{"tsp hold on and off for j and k", "\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":\"j\",\"on\":true}\x1b\\\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":\"j\",\"on\":false}\x1b\\\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":\"k\",\"on\":true}\x1b\\\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":\"k\",\"on\":false}\x1b\\", []ev{
			{t: evHold, r: 'j', holdOn: true},
			{t: evHold, r: 'j', holdOn: false},
			{t: evHold, r: 'k', holdOn: true},
			{t: evHold, r: 'k', holdOn: false},
		}},
		{"ignores unrelated malformed and oversized apc", "\x1b_Gi=1;OK\x1b\\\x1b_ tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":\"j\",\"on\":true}\x1b\\\x1b_tsp;r;{\"ok\":true}\x1b\\\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"other\",\"id\":\"in\",\"key\":\"j\",\"on\":true}\x1b\\\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"other\",\"key\":\"j\",\"on\":true}\x1b\\\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":\"h\",\"on\":true}\x1b\\\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":\"j\"}\x1b\\\x1b_tsp;e;{\"ev\":\"focus\",\"sf\":\"ax\",\"id\":\"in\"}\x1b\\\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":\"j\",\"on\":true}\x07\x1b_tsp;e;" + strings.Repeat("a", maxTSPAPC+64) + "\x1b\\q", []ev{{t: evRune, r: 'q'}}},
		{"csi focus out cancels hold", "\x1b[Oq", []ev{{t: evHold, holdOn: false}, {t: evRune, r: 'q'}}},
		{"plain arrows", "\x1b[A\x1b[B\x1b[C\x1b[D", []ev{{t: evUp}, {t: evDown}, {t: evRight}, {t: evLeft}}},
		{"ss3 arrows", "\x1bOA\x1bOD", []ev{{t: evUp}, {t: evLeft}}},
		{"modified arrow leaks nothing", "\x1b[1;5A", []ev{{t: evUp}}},
		{"modified arrow then key", "\x1b[1;2Bq", []ev{{t: evDown}, {t: evRune, r: 'q'}}},
		{"delete drops whole", "\x1b[3~x", []ev{{t: evRune, r: 'x'}}},
		{"tilde navigation keys drop", "\x1b[1~\x1b[4~\x1b[5~\x1b[6~\x1b[7~\x1b[8~", nil},
		{"f-key drops", "\x1b[15~a", []ev{{t: evRune, r: 'a'}}},
		{"HF home end drop", "\x1b[H\x1b[Fq", []ev{{t: evRune, r: 'q'}}},
		{"paste markers drop, body passes", "\x1b[200~hi\r\x1b[201~", []ev{{t: evRune, r: 'h'}, {t: evRune, r: 'i'}, {t: evEnter}}},
		{"sgr mouse press and release", "\x1b[<0;12;4M\x1b[<0;12;4mq", []ev{{t: evMouse, m: mouseEvent{x: 11, y: 3, action: mouseDown}}, {t: evMouse, m: mouseEvent{x: 11, y: 3, action: mouseUp}}, {t: evRune, r: 'q'}}},
		{"x10 mouse payload", "\x1b[M !!z", []ev{{t: evMouse, m: mouseEvent{action: mouseDown}}, {t: evRune, r: 'z'}}},
		{"sgr drag with ctrl", "\x1b[<48;301;44M", []ev{{t: evMouse, m: mouseEvent{x: 300, y: 43, mods: 16, action: mouseDrag}}}},
		{"sgr shift wheel", "\x1b[<69;7;9M", []ev{{t: evMouse, m: mouseEvent{x: 6, y: 8, button: 1, mods: 4, action: mouseWheel}}}},
		{"x10 release", "\x1b[M#!!", []ev{{t: evMouse, m: mouseEvent{button: 3, action: mouseUp}}}},
		{"invalid mouse consumes whole", "\x1b[<0;0;5M\x1b[<0;4m\x1b[<999;2;3M\x1b[<0;99999999999999999999999;2Mq", []ev{{t: evRune, r: 'q'}}},
		{"oversized mouse consumes whole", "\x1b[<" + strings.Repeat("0", 100) + ";4;5Mq", []ev{{t: evRune, r: 'q'}}},
		{"osc drops to bel", "\x1b]0;title\x07k", []ev{{t: evRune, r: 'k'}}},
		{"osc drops to st", "\x1b]0;title\x1b\\k", []ev{{t: evRune, r: 'k'}}},
		{"dcs drops to st", "\x1bPq#0\x1b\\k", []ev{{t: evRune, r: 'k'}}},
		{"alt key is esc plus rune", "\x1bf", []ev{{t: evEsc}, {t: evRune, r: 'f'}}},
		{"plain keys unchanged", "\r\t\x7f\x03\x0ea", []ev{{t: evEnter}, {t: evTab}, {t: evBack}, {t: evCtrlC}, {t: evCtrl, r: 'n'}, {t: evRune, r: 'a'}}},
		{"utf8 rune", "é", []ev{{t: evRune, r: 'é'}}},
		{"wide utf8 runes", "界\U0001f642", []ev{{t: evRune, r: '界'}, {t: evRune, r: '\U0001f642'}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decodeString(t, tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("event %d: got %v, want %v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestDecodeStopsDuringIncompleteUTF8(t *testing.T) {
	bytes := make(chan byte)
	defer close(bytes)
	out := make(chan ev, 1)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		decodeBytes(bytes, out, stop)
	}()
	bytes <- 0xc3
	close(stop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("decoder ignored shutdown while waiting for the rest of a UTF-8 character")
	}
	if len(out) != 0 {
		t.Fatal("incomplete character produced an input event")
	}
}

func TestDecodePreservesSlowFragmentedUTF8(t *testing.T) {
	bytes, out := make(chan byte), make(chan ev, 4)
	stop, done := make(chan struct{}), make(chan struct{})
	defer close(stop)
	go func() {
		defer close(done)
		decodeBytes(bytes, out, stop)
	}()
	for _, r := range "é\U0001f642" {
		for _, b := range []byte(string(r)) {
			bytes <- b
			time.Sleep(3 * escSeqTimeout)
		}
		if e := recvEv(t, out); e != (ev{t: evRune, r: r}) {
			t.Fatalf("fragmented %q produced %v", r, e)
		}
	}
	close(bytes)
	<-done
	if len(out) != 0 {
		t.Fatalf("fragmented characters leaked %d events", len(out))
	}
}

func recvEv(t *testing.T, out <-chan ev) ev {
	t.Helper()
	select {
	case e := <-out:
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("no event within 2s")
		return ev{}
	}
}

func TestDecodeTruncatedCSIDoesNotEatNextKey(t *testing.T) {
	bytes := make(chan byte, 8)
	out := make(chan ev, 8)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		decodeBytes(bytes, out, stop)
	}()
	bytes <- 0x1b
	bytes <- '['
	time.Sleep(3 * escSeqTimeout)
	bytes <- 'q'
	if e := recvEv(t, out); e.t != evRune || e.r != 'q' {
		t.Fatalf("got %v, want rune q", e)
	}
	close(bytes)
	<-done
	if len(out) != 0 {
		t.Fatalf("leaked events: %v", <-out)
	}
}

func TestDecodeLoneEsc(t *testing.T) {
	bytes := make(chan byte, 8)
	out := make(chan ev, 8)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		decodeBytes(bytes, out, stop)
	}()
	bytes <- 0x1b
	if e := recvEv(t, out); e.t != evEsc {
		t.Fatalf("got %v, want esc", e)
	}
	close(bytes)
	<-done
}

func TestDecodeRecoversAfterRepeatedTimeouts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bytes, out := make(chan byte), make(chan ev, 8)
		stop, done := make(chan struct{}), make(chan struct{})
		go func() { defer close(done); decodeBytes(bytes, out, stop) }()
		defer func() { close(stop); <-done }()
		for _, prefix := range []string{"\x1b", "\x1b[1;", "\x1bO", "\x1b]title", "\x1b[M!"} {
			for _, b := range []byte(prefix) {
				bytes <- b
			}
			time.Sleep(3 * escSeqTimeout)
			if prefix == "\x1b" {
				if got := recvEv(t, out); got.t != evEsc {
					t.Fatalf("lone escape = %v", got)
				}
			}
			for _, b := range []byte("\x1b[1;5C") {
				bytes <- b
				time.Sleep(escSeqTimeout / 4)
			}
			if got := recvEv(t, out); got.t != evRight {
				t.Fatalf("arrow after %q timeout = %v", prefix, got)
			}
			bytes <- 'x'
			if got := recvEv(t, out); got != (ev{t: evRune, r: 'x'}) {
				t.Fatalf("text after %q timeout = %v", prefix, got)
			}
		}
	})
}

func TestPickerHeldPlainJKRepeatsAcrossSessionsLocationsAndFilter(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sessions := []session.Session{
		{Details: session.Details{ID: "s0", Name: "alpha"}},
		{Details: session.Details{ID: "s1", Name: "bravo"}},
		{Details: session.Details{ID: "s2", Name: "charlie"}},
		{Details: session.Details{ID: "s3", Name: "delta"}},
		{Details: session.Details{ID: "s4", Name: "echo"}},
		{Details: session.Details{ID: "s5", Name: "foxtrot"}},
	}
	p := newTestPicker(sessions, nil)
	p.Config.DefaultLocation = "all"
	p.sc = &screen{rows: 24, cols: 100, events: make(chan ev, 64), tsp: true}
	defer p.stopHold()

	l1 := mux.Location{Instance: "tern:win1", SessionID: "1", Session: "main", WindowID: "10", Window: "one"}
	l2 := mux.Location{Instance: "tern:win1", SessionID: "1", Session: "main", WindowID: "11", Window: "two"}
	l3 := mux.Location{Instance: "tern:win1", SessionID: "1", Session: "main", WindowID: "12", Window: "three"}
	inv := mux.Inventory{
		Scope: "tern:win1",
		Windows: map[string]mux.LocationRecord{
			l1.Key(): {Location: l1, Agents: []string{"s0", "s1"}},
			l2.Key(): {Location: l2, Agents: []string{"s2", "s3"}},
			l3.Key(): {Location: l3, Agents: []string{"s4", "s5"}},
		},
	}
	p.applyLocations(&inv, nil)
	p.recompute()

	tspHold := func(key string, on bool) string {
		state := "false"
		if on {
			state = "true"
		}
		return "\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":\"" + key + "\",\"on\":" + state + "}\x1b\\"
	}
	feed := func(raw string) {
		t.Helper()
		evs := decodeString(t, raw)
		if len(evs) == 0 {
			return
		}
		for _, e := range evs[1:] {
			p.sc.events <- e
		}
		if p.handleInputBatch(evs[0]) {
			t.Fatalf("unexpected picker exit while handling %q", raw)
		}
	}

	// Ordinary tap moves exactly once and does not start hold repeat.
	feed("j")
	if p.cursor != 1 || p.holdKey != 0 || p.holdTimerCh() != nil {
		t.Fatalf("single tap j: cursor=%d holdKey=%q", p.cursor, p.holdKey)
	}

	// Explicit TSP hold ON advances immediately and drives cancellable ticks until OFF.
	feed(tspHold("j", true))
	if p.cursor != 2 || p.holdKey != 'j' || p.holdTimerCh() == nil {
		t.Fatalf("hold j on: cursor=%d holdKey=%q", p.cursor, p.holdKey)
	}
	now := time.Now()
	for want := 3; want <= 5; want++ {
		if !p.handleHoldTick(now) || p.cursor != want {
			t.Fatalf("hold j tick: cursor=%d want=%d", p.cursor, want)
		}
	}
	feed(tspHold("j", false))
	if p.holdKey != 0 || p.holdTimerCh() != nil {
		t.Fatalf("hold j off left timer active: holdKey=%q", p.holdKey)
	}
	if p.handleHoldTick(time.Now()) || p.cursor != 5 {
		t.Fatalf("fired after keyup: cursor=%d", p.cursor)
	}

	// Same-batch ON followed by OFF emits zero steps after keyup.
	feed(tspHold("k", true) + tspHold("k", false))
	if p.cursor != 5 || p.holdKey != 0 {
		t.Fatalf("same-batch on+off moved cursor=%d holdKey=%q", p.cursor, p.holdKey)
	}

	// Held k moves continuously up Sessions and stops on any other real input.
	feed(tspHold("k", true))
	if p.cursor != 4 || p.holdKey != 'k' {
		t.Fatalf("hold k on: cursor=%d holdKey=%q", p.cursor, p.holdKey)
	}
	if !p.handleHoldTick(time.Now()) || p.cursor != 3 {
		t.Fatalf("hold k tick: cursor=%d want 3", p.cursor)
	}
	feed("l") // real input cancels hold
	if p.holdKey != 0 || p.holdTimerCh() != nil {
		t.Fatalf("other real input did not stop hold: holdKey=%q", p.holdKey)
	}

	// Timeout safety stops a stuck hold if OFF is never received.
	feed(tspHold("k", true))
	if p.cursor != 2 || p.holdKey != 'k' {
		t.Fatalf("hold k on before timeout: cursor=%d", p.cursor)
	}
	if p.handleHoldTick(p.holdUntil.Add(time.Millisecond)) || p.holdKey != 0 || p.cursor != 2 {
		t.Fatalf("timeout did not stop hold: cursor=%d holdKey=%q", p.cursor, p.holdKey)
	}

	// Focus loss CSI O cancels active hold.
	feed(tspHold("k", true))
	if p.cursor != 1 || p.holdKey != 'k' {
		t.Fatalf("hold k before focus loss: cursor=%d", p.cursor)
	}
	feed("\x1b[O")
	if p.holdKey != 0 || p.holdTimerCh() != nil {
		t.Fatalf("focus loss did not cancel hold: holdKey=%q", p.holdKey)
	}

	// Focus Locations sidebar: tap moves once, TSP hold j/k move continuously down and up.
	feed("H")
	if !p.locations.focused {
		t.Fatal("H did not focus Locations")
	}
	startIdx := p.locations.index()
	feed("j")
	if got := p.locations.index(); got != startIdx+1 || p.holdKey != 0 {
		t.Fatalf("single tap j in Locations = %d, want %d", got, startIdx+1)
	}
	feed(tspHold("j", true))
	if got := p.locations.index(); got != startIdx+2 || p.holdKey != 'j' {
		t.Fatalf("hold j on in Locations = %d, want %d", got, startIdx+2)
	}
	if !p.handleHoldTick(time.Now()) || p.locations.index() != startIdx+3 {
		t.Fatalf("hold j tick in Locations = %d, want %d", p.locations.index(), startIdx+3)
	}
	feed(tspHold("j", false))
	if p.holdKey != 0 || p.handleHoldTick(time.Now()) || p.locations.index() != startIdx+3 {
		t.Fatalf("Locations moved after hold j off: %d", p.locations.index())
	}
	feed(tspHold("k", true))
	if !p.handleHoldTick(time.Now()) || p.locations.index() != startIdx+1 {
		t.Fatalf("hold k in Locations = %d, want %d", p.locations.index(), startIdx+1)
	}
	feed(tspHold("k", false))

	// Filter mode ignores TSP holds while preserving ordinary taps/typing.
	feed("l")
	feed("i")
	if p.mode != mFilter {
		t.Fatalf("i did not enter filter mode: mode=%d", p.mode)
	}
	feed("j" + tspHold("j", true) + tspHold("j", false) + "k")
	if p.query != "jk" || p.holdKey != 0 {
		t.Fatalf("filter query = %q holdKey = %q, want %q and 0", p.query, p.holdKey, "jk")
	}
	feed("\x1b")

	// Popups/menus drive TSP hold-to-scroll in Normal mode and ignore it in Insert mode.
	menu := &menuState{filter: filterNormal, cursor: 1}
	defer menu.stopHold()
	p.sc.events <- ev{t: evHold, r: 'j', holdOn: true}
	if e, handled := menu.next(p.sc, 4, true, ev{t: evEnter}); !handled || e.t != evHold || menu.cursor != 2 || menu.holdKey != 'j' {
		t.Fatalf("menu did not step TSP hold j: e=%+v handled=%v cursor=%d holdKey=%q", e, handled, menu.cursor, menu.holdKey)
	}
	if !menu.handleHoldTick(4, time.Now()) || menu.cursor != 3 {
		t.Fatalf("menu hold tick did not advance: cursor=%d", menu.cursor)
	}
	p.sc.events <- ev{t: evHold, r: 'j', holdOn: false}
	if e, handled := menu.next(p.sc, 4, true, ev{t: evEnter}); !handled || e.t != evHold || menu.holdKey != 0 {
		t.Fatalf("menu did not stop hold on keyup: e=%+v handled=%v holdKey=%q", e, handled, menu.holdKey)
	}
	p.sc.events <- ev{t: evHold, r: 'k', holdOn: true}
	if e, handled := menu.next(p.sc, 4, false, ev{t: evEnter}); !handled || e.t != evHold || menu.cursor != 3 || menu.holdKey != 0 {
		t.Fatalf("insert/plain menu did not ignore evHold: e=%+v handled=%v cursor=%d holdKey=%q", e, handled, menu.cursor, menu.holdKey)
	}

	// Non-TSP (manual / tmux / other terminal) picker ignores TSP holds entirely.
	p.sc.tsp = false
	before := p.cursor
	feed(tspHold("j", true))
	if p.cursor != before || p.holdKey != 0 || p.holdTimerCh() != nil {
		t.Fatalf("non-TSP picker accepted hold: cursor=%d (was %d) holdKey=%q", p.cursor, before, p.holdKey)
	}
}

func decodeEditorString(t *testing.T, s string, editorOn bool) []ev {
	t.Helper()
	bytes := make(chan byte, len(s))
	for i := 0; i < len(s); i++ {
		bytes <- s[i]
	}
	close(bytes)
	out := make(chan ev, len(s)+8)
	stop := make(chan struct{})
	var pasteOn atomic.Bool
	pasteOn.Store(editorOn)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	decodeInputWithPaste(func(timeout time.Duration) (byte, error) {
		var expired <-chan time.Time
		if timeout > 0 {
			timer.Reset(timeout)
			expired = timer.C
		}
		select {
		case b, ok := <-bytes:
			timer.Stop()
			if ok {
				return b, nil
			}
		case <-expired:
			return 0, os.ErrDeadlineExceeded
		case <-stop:
		}
		return 0, io.EOF
	}, out, stop, &pasteOn)
	close(out)
	var evs []ev
	for e := range out {
		evs = append(evs, e)
	}
	return evs
}

func TestDecodeAXQLEditorShiftEnterKittyModifyOtherKeysAndNoRepeatRelease(t *testing.T) {
	ctrlPunctuation := []ev{{t: evCtrl, r: '@'}, {t: evCtrl, r: '\\'}, {t: evCtrl, r: ']'}, {t: evCtrl, r: '^'}, {t: evCtrl, r: '_'}}
	cases := []struct {
		name     string
		editorOn bool
		in       string
		want     []ev
	}{
		{
			name:     "legacy control punctuation",
			editorOn: true,
			in:       "\x00\x1c\x1d\x1e\x1f",
			want:     ctrlPunctuation,
		},
		{
			name:     "CSI-u control punctuation including lock bits repeat and release",
			editorOn: true,
			in:       "\x1b[64;5u\x1b[92;5u\x1b[93;69u\x1b[94;5:2u\x1b[94;5:3u\x1b[95;133u",
			want:     ctrlPunctuation,
		},
		{
			name:     "modifyOtherKeys control punctuation and shifted symbols",
			editorOn: true,
			in:       "\x1b[27;5;32~\x1b[27;5;92~\x1b[27;5;93~\x1b[27;6;94~\x1b[27;6;95~",
			want:     ctrlPunctuation,
		},
		{
			name:     "shifted Ctrl keys prefer explicit layout over ASCII fallback",
			editorOn: true,
			in:       "\x1b[50;6u\x1b[54;6u\x1b[45;6u\x1b[54:95;6u\x1b[45:94;6u\x1b[54:38;6u",
			want:     []ev{{t: evCtrl, r: '@'}, {t: evCtrl, r: '^'}, {t: evCtrl, r: '_'}, {t: evCtrl, r: '_'}, {t: evCtrl, r: '^'}},
		},
		{
			name:     "Esc before a control prefix and adjacent keys remain separate",
			editorOn: true,
			in:       "\x1b\x1c\x0e\x1b[91;5u\t\r\x03\x1b[A\xf0\x1eq",
			want:     []ev{{t: evEsc}, {t: evCtrl, r: '\\'}, {t: evCtrl, r: 'n'}, {t: evCtrl, r: '['}, {t: evTab}, {t: evEnter}, {t: evCtrlC}, {t: evUp}, {t: evCtrl, r: '^'}, {t: evRune, r: 'q'}},
		},
		{
			name:     "ordinary punctuation stays text and alt control does not alias Ctrl",
			editorOn: true,
			in:       "@[\\]^_\x1b[54:94;2u\x1b[27;1;95~\x1b[94;7u\x1b[27;7;95~",
			want:     []ev{{t: evRune, r: '@'}, {t: evRune, r: '['}, {t: evRune, r: '\\'}, {t: evRune, r: ']'}, {t: evRune, r: '^'}, {t: evRune, r: '_'}, {t: evRune, r: '^'}, {t: evRune, r: '_'}},
		},
		{
			name:     "outside editor ignore control punctuation only",
			editorOn: false,
			in:       "\x00\x1c\x1d\x1e\x1f\x1b[94;5u\x1b[27;5;95~\x0e^",
			want:     []ev{{t: evCtrl, r: 'n'}, {t: evRune, r: '^'}},
		},
		{
			name:     "ordinary CR and LF never misclassified as shift-enter",
			editorOn: true,
			in:       "\r\n",
			want:     []ev{{t: evEnter}, {t: evCtrl, r: 'j'}},
		},
		{
			name:     "csi-u plain enter press and repeat emit evEnter, release ignored",
			editorOn: true,
			in:       "\x1b[13u\x1b[13;1u\x1b[13;1:1u\x1b[13;1:2u\x1b[13;1:3u\x1b[13;129u",
			want:     []ev{{t: evEnter}, {t: evEnter}, {t: evEnter}, {t: evEnter}, {t: evEnter}},
		},
		{
			name:     "csi-u shift-enter press (incl lock bits and kp_enter) emits evShiftEnter, repeat and release ignored",
			editorOn: true,
			in:       "\x1b[13;2u\x1b[13;2:1u\x1b[13;2:2u\x1b[13;2:3u\x1b[13;130u\x1b[57414;2u\x1b[57414;2:2u\x1b[57414;2:3u",
			want:     []ev{{t: evShiftEnter}, {t: evShiftEnter}, {t: evShiftEnter}, {t: evShiftEnter}},
		},
		{
			name:     "modifyOtherKeys shift-enter and ctrl-enter press only",
			editorOn: true,
			in:       "\x1b[27;2;13~\x1b[27;2:1;13~\x1b[27;2:2;13~\x1b[27;2:3;13~\x1b[27;5;13~\x1b[27;5:2;13~\x1b[27;5:3;13~",
			want:     []ev{{t: evShiftEnter}, {t: evShiftEnter}, {t: evCtrl, r: 'r'}},
		},
		{
			name:     "kitty flag-1 esc, ctrl-r (no repeat), ctrl-c (no repeat), ctrl-j, tab, backspace",
			editorOn: true,
			in:       "\x1b[27u\x1b[27;1:3u\x1b[114;5u\x1b[114;5:2u\x1b[114;5:3u\x1b[99;5u\x1b[99;5:2u\x1b[106;5u\x1b[9u\x1b[127u",
			want: []ev{
				{t: evEsc},
				{t: evCtrl, r: 'r'},
				{t: evCtrlC},
				{t: evCtrl, r: 'j'},
				{t: evTab},
				{t: evBack},
			},
		},
		{
			name:     "ctrl-x raw, kitty and modifyOtherKeys press only; ctrl-e unchanged",
			editorOn: true,
			in:       "\x18\x1b[120;5u\x1b[120;5:2u\x1b[120;5:3u\x1b[27;5;120~\x05",
			want:     []ev{{t: evCtrl, r: 'x'}, {t: evCtrl, r: 'x'}, {t: evCtrl, r: 'x'}, {t: evCtrl, r: 'e'}},
		},
		{
			name:     "other enter modifier combos (alt-enter, shift-ctrl-enter) ignored safely",
			editorOn: true,
			in:       "\x1b[13;3u\x1b[13;6u\x1b[27;3;13~\x1b[27;6;13~",
			want:     nil,
		},
		{
			name:     "outside AXQL editor, shift-enter CSI-u and modifyOtherKeys are ignored",
			editorOn: false,
			in:       "\x1b[13;2u\x1b[27;2;13~j",
			want:     []ev{{t: evRune, r: 'j'}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decodeEditorString(t, tc.in, tc.editorOn)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("event %d: got %v, want %v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestDecodeAXQLEditor4ByteUnicodeAndPasteInteractions(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []ev
	}{
		{
			name: "4-byte UTF-8 raw runes inside bracketed paste",
			in:   "\x1b[200~'𠮷𐍈'\x1b[201~",
			want: []ev{
				{t: evPasteStart},
				{t: evRune, r: '\''},
				{t: evRune, r: '𠮷'},
				{t: evRune, r: '𐍈'},
				{t: evRune, r: '\''},
				{t: evPasteEnd},
			},
		},
		{
			name: "4-byte Unicode via Kitty CSI-u including 7-digit codepoint and shifted alternate key",
			in:   "\x1b[134071u\x1b[66376u\x1b[1048576u\x1b[59:58;2u\x1b[97:65;2u",
			want: []ev{
				{t: evRune, r: '𠮷'},
				{t: evRune, r: '𐍈'},
				{t: evRune, r: rune(0x100000)},
				{t: evRune, r: ':'},
				{t: evRune, r: 'A'},
			},
		},
		{
			name: "Kitty PUA functional keys, surrogates, and C1 controls remain rejected",
			in:   "\x1b[57344u\x1b[57441u\x1b[55296u\x1b[155u\x1b[134071;1:3u",
			want: nil,
		},
		{
			name: "truncated 4-byte UTF-8 before paste end does not swallow paste-end escape",
			in:   "\x1b[200~ok\xf0\xa0\x1b[201~x",
			want: []ev{
				{t: evPasteStart},
				{t: evRune, r: 'o'},
				{t: evRune, r: 'k'},
				{t: evPasteEnd},
				{t: evRune, r: 'x'},
			},
		},
		{
			name: "Esc immediately followed by 4-byte UTF-8 preserves both Esc and rune",
			in:   "\x1b𠮷",
			want: []ev{
				{t: evEsc},
				{t: evRune, r: '𠮷'},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decodeEditorString(t, tc.in, true)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("event %d: got %v, want %v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func BenchmarkDecodeInput(b *testing.B) {
	for _, tc := range []struct{ name, input string }{
		{"text", "x"}, {"unicode", "界"}, {"arrow", "\x1b[A"}, {"drag", "\x1b[<32;120;40M"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			bytes, out := make(chan byte, 128), make(chan ev)
			stop, done := make(chan struct{}), make(chan struct{})
			go func() { defer close(done); decodeBytes(bytes, out, stop) }()
			b.Cleanup(func() { close(stop); <-done })
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.input)))
			b.ResetTimer()
			for b.Loop() {
				for _, value := range []byte(tc.input) {
					bytes <- value
				}
				<-out
			}
		})
	}
}
