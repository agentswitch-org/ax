package view

import (
	"strings"
	"testing"

	terminal "github.com/charmbracelet/x/ansi"
)

func TestSafeWidth1RunesMatchTerminalStringWidth(t *testing.T) {
	safe := []rune{'·', '…', '↻', '─', '│', '╭', '╮', '╰', '╯', '▌', '●', '▸', '▴', '▾', '✓', '✗', '❯'}
	for r := rune(0x2800); r <= 0x28FF; r++ {
		safe = append(safe, r)
	}
	for _, r := range safe {
		if !isSafeWidth1Rune(r) {
			t.Fatalf("expected isSafeWidth1Rune(%q) to be true", r)
		}
		if got := terminal.StringWidth(string(r)); got != 1 {
			t.Fatalf("terminal.StringWidth(%q U+%04X) = %d, want 1", r, r, got)
		}
	}
}

func TestFastWidthTruncateClipAndWindowMatchTerminal(t *testing.T) {
	samples := []string{
		"",
		"plain ascii text",
		"  leading and   double  spaces \t\n ",
		"\x1b[38;5;215mclaude\x1b[0m",
		"\x1b[38;5;215mclaude\x1b[0m\x1b[2m·work\x1b[0m",
		"\x1b[90m│\x1b[0m \x1b[1;32m⠋ working\x1b[0m  ~/src/ax/main.go",
		"a\U0001f469\u200d\U0001f4bbZ",
		"\x1b[32ma\U0001f469\u200d\U0001f4bbZ\x1b[0m",
		"e\u0301xy",
		"a界b",
		"☠︎ yolo",
		"\x1b]8;;https://example.com\x07link\x1b]8;;\x07",
		"foo\x1b[31mbar",
	}
	for _, s := range samples {
		if got, want := Width(s), terminal.StringWidth(s); got != want {
			t.Errorf("Width(%q) = %d, want %d", s, got, want)
		}
		for _, n := range []int{0, 1, 2, 3, 5, 10, 40} {
			gotFit := Fit(s, n)
			wantFit := terminal.Truncate(s, n, "")
			if Width(s) > n && n > 0 && strings.ContainsRune(s, '\x1b') {
				wantFit += "\x1b[0m"
			}
			if Width(s) <= n {
				wantFit = s
			}
			if StripANSI(gotFit) != StripANSI(wantFit) || Width(gotFit) > n {
				t.Errorf("Fit(%q, %d) = %q (plain=%q w=%d), want plain=%q", s, n, gotFit, StripANSI(gotFit), Width(gotFit), StripANSI(wantFit))
			}

			gotTrunc := Truncate(s, n, "…")
			if Width(gotTrunc) > n {
				t.Errorf("Truncate(%q, %d, …) overflowed: w=%d (%q)", s, n, Width(gotTrunc), gotTrunc)
			}

			gotClip := Clip(s, n)
			collapsed := strings.Join(strings.Fields(s), " ")
			wantClip := collapsed
			if n <= 0 {
				wantClip = ""
			} else if terminal.StringWidth(collapsed) > n {
				wantClip = terminal.Truncate(collapsed, n-1, "") + "…"
			}
			if StripANSI(gotClip) != StripANSI(wantClip) || Width(gotClip) > n {
				t.Errorf("Clip(%q, %d) = %q (plain=%q w=%d), want plain=%q", s, n, gotClip, StripANSI(gotClip), Width(gotClip), StripANSI(wantClip))
			}

			gotPad := Pad(s, n)
			if Width(gotPad) != n {
				t.Errorf("Pad(%q, %d) width = %d, want %d", s, n, Width(gotPad), n)
			}
		}
		for _, off := range []int{0, 1, 3, 10} {
			gotWin := CellWindow(s, off, 5)
			if Width(gotWin) > 5 {
				t.Errorf("CellWindow(%q, %d, 5) overflowed: w=%d (%q)", s, off, Width(gotWin), gotWin)
			}
		}
	}
}
