package finder

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"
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
