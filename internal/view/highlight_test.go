package view

import "testing"

func TestHighlightUnicodeByteBoundaries(t *testing.T) {
	for _, tc := range []struct{ text, query, want string }{
		{"İstanbul next", "next", "İstanbul \x1b[7mnext\x1b[0m"},
		{"İİ", "i", "\x1b[7mİ\x1b[0m\x1b[7mİ\x1b[0m"},
		{"i i", "İ", "\x1b[7mi\x1b[0m \x1b[7mi\x1b[0m"},
		{"界 AB ab", "aB", "界 \x1b[7mAB\x1b[0m \x1b[7mab\x1b[0m"},
		{"a.b", ".", "a\x1b[7m.\x1b[0mb"},
		{"\x1b[36mfoo 36 bar\x1b[0m", "36", "\x1b[36mfoo \x1b[7m36\x1b[0m bar\x1b[0m"},
	} {
		t.Run(tc.text+tc.query, func(t *testing.T) {
			if got := Highlight(tc.text, tc.query); got != tc.want {
				t.Fatalf("highlight = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPadANSIWideEmojiDoesNotPanic(t *testing.T) {
	got := Pad("\x1b[32m\U0001f468\u200d\U0001f469\u200d\U0001f467abc\x1b[0m", 4)
	if Width(got) != 4 {
		t.Fatalf("Pad ZWJ width = %d (%q), want 4", Width(got), got)
	}
}
