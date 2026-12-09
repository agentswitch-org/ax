package view

import "testing"

func TestHighlightUnicodeByteBoundaries(t *testing.T) {
	for _, tc := range []struct{ text, query, want string }{
		{"İstanbul next", "next", "İstanbul \x1b[7mnext\x1b[0m"},
		{"İİ", "i", "\x1b[7mİ\x1b[0m\x1b[7mİ\x1b[0m"},
		{"i i", "İ", "\x1b[7mi\x1b[0m \x1b[7mi\x1b[0m"},
		{"界 AB ab", "aB", "界 \x1b[7mAB\x1b[0m \x1b[7mab\x1b[0m"},
		{"a.b", ".", "a\x1b[7m.\x1b[0mb"},
	} {
		t.Run(tc.text+tc.query, func(t *testing.T) {
			if got := Highlight(tc.text, tc.query); got != tc.want {
				t.Fatalf("highlight = %q, want %q", got, tc.want)
			}
		})
	}
}
