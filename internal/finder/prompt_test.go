package finder

import (
	"os"
	"testing"
)

func TestTextEditorInteractions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		events   []ev
		want     string
		accepted bool
	}{
		{"single line", []ev{{t: evBack}, {t: evRune, r: 'é'}, {t: evCtrl, r: 'd'}, {t: evEnter}}, "pré", true},
		{"escape", []ev{{t: evEsc}}, "", false},
		{"interrupt", []ev{{t: evCtrlC}}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := os.CreateTemp(t.TempDir(), "terminal")
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			sc := &screen{out: out, cols: 12, rows: 3, events: make(chan ev, len(tc.events)+1)}
			sc.events <- ev{t: evResize}
			for _, e := range tc.events {
				sc.events <- e
			}
			var rendered []string
			got, accepted := sc.editText("pre", func(text string) []string {
				rendered = append(rendered, text)
				return []string{text}
			})
			if got != tc.want || accepted != tc.accepted {
				t.Fatalf("got (%q, %t), want (%q, %t)", got, accepted, tc.want, tc.accepted)
			}
			if sc.cols != 80 || sc.rows != 24 || len(rendered) < 2 {
				t.Fatalf("resize was not applied: %dx%d, %d renders", sc.cols, sc.rows, len(rendered))
			}
		})
	}
}
