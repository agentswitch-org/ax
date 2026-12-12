package finder

import (
	"os"
	"reflect"
	"testing"
)

func TestChooseInteractions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		events     []ev
		vim, reset bool
		acceptCtrl []string
		want, key  string
		accepted   bool
		queries    []string
	}{
		{name: "retain cursor after filter", events: []ev{{t: evDown}, {t: evRune, r: 'x'}, {t: evEnter}}, want: "xb", accepted: true, queries: []string{"", "x"}},
		{name: "jump resets cursor", events: []ev{{t: evDown}, {t: evRune, r: 'x'}, {t: evEnter}}, reset: true, want: "xa", accepted: true, queries: []string{"", "x"}},
		{name: "vim navigation", events: []ev{{t: evTab}, {t: evRune, r: 'G'}, {t: evRune, r: 'k'}, {t: evRune, r: 'g'}, {t: evRune, r: 'j'}, {t: evEnter}}, vim: true, want: "b", accepted: true, queries: []string{""}},
		{name: "edit preserved filter", vim: true, events: []ev{{t: evRune, r: 'i'}, {t: evRune, r: 'j'}, {t: evEsc}, {t: evRune, r: 'j'}, {t: evRune, r: 'x'}, {t: evRune, r: 'i'}, {t: evRune, r: 'k'}, {t: evEnter}}, want: "jkb", accepted: true, queries: []string{"", "j", "jk"}},
		{name: "fresh list escape cancels", vim: true, events: []ev{{t: evEsc}}, queries: []string{""}},
		{name: "empty edit escape stays open", vim: true, events: []ev{{t: evRune, r: 'i'}, {t: evEsc}, {t: evRune, r: 'j'}, {t: evEnter}}, want: "b", accepted: true, queries: []string{""}},
		{name: "leave edited filter with selection intact", vim: true, events: []ev{{t: evRune, r: 'a'}, {t: evDown}, {t: evEsc}, {t: evEnter}}, want: "ab", accepted: true, queries: []string{"", "a"}},
		{name: "no matches can edit again", vim: true, events: []ev{{t: evRune, r: '?'}, {t: evEsc}, {t: evRune, r: 'i'}, {t: evBack}, {t: evEnter}}, want: "a", accepted: true, queries: []string{"", "?", ""}},
		{name: "directory absolute path", vim: true, events: []ev{{t: evRune, r: '/'}, {t: evRune, r: 'k'}, {t: evEsc}, {t: evEnter}}, want: "/ka", accepted: true, queries: []string{"", "/", "/k"}},
		{name: "ctrl-c from edit", vim: true, events: []ev{{t: evRune, r: 'a'}, {t: evCtrlC}}, queries: []string{"", "a"}},
		{name: "normal escape cancels", vim: true, events: []ev{{t: evRune, r: 'a'}, {t: evEsc}, {t: evEsc}}, queries: []string{"", "a"}},
		{name: "plain escape cancels", events: []ev{{t: evRune, r: 'j'}, {t: evEsc}}, queries: []string{"", "j"}},
		{name: "directory query", events: []ev{{t: evRune, r: 'j'}, {t: evRune, r: 'k'}, {t: evRune, r: 'g'}, {t: evRune, r: 'G'}, {t: evEnter}}, want: "jkgGa", accepted: true, queries: []string{"", "j", "jk", "jkg", "jkgG"}},
		{name: "unicode backspace", events: []ev{{t: evRune, r: 'é'}, {t: evBack}, {t: evEnter}}, want: "a", accepted: true, queries: []string{"", "é", ""}},
		{name: "subdirectory action", events: []ev{{t: evTab}, {t: evDown}, {t: evCtrl, r: 'n'}}, acceptCtrl: []string{"ctrl-n"}, want: "b", key: "ctrl-n", accepted: true, queries: []string{""}},
		{name: "tab ignored", events: []ev{{t: evTab}, {t: evDown}, {t: evEnter}}, want: "b", accepted: true, queries: []string{""}},
		{name: "normal i resumes filter with navigation key", events: []ev{{t: evTab}, {t: evRune, r: 'i'}, {t: evRune, r: 'j'}, {t: evEnter}}, vim: true, want: "ja", accepted: true, queries: []string{"", "j"}},
		{name: "empty selection ignored", events: []ev{{t: evRune, r: '?'}, {t: evDown}, {t: evEnter}, {t: evEsc}}, queries: []string{"", "?"}},
		{name: "cancel", events: []ev{{t: evCtrlC}}, queries: []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := os.CreateTemp(t.TempDir(), "terminal")
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			sc := &screen{out: out, rows: 24, cols: 80, events: make(chan ev, len(tc.events)+1)}
			sc.events <- ev{t: evResize}
			for _, e := range tc.events {
				sc.events <- e
			}
			var queries []string
			got, key, accepted := chooseItems(sc, func(q string) []string {
				queries = append(queries, q)
				if q == "?" {
					return nil
				}
				return []string{q + "a", q + "b", q + "c"}
			}, func(q string, items []string, menu *menuState) []string {
				cursor := menu.cursor
				if cursor < 0 || cursor >= max(1, len(items)) {
					t.Fatalf("cursor %d, items %v", cursor, items)
				}
				return chooseBox(sc, "", "", q, items, nil, menu)
			}, chooseOptions{vim: tc.vim, resetOnQuery: tc.reset, acceptCtrl: tc.acceptCtrl})
			if got != tc.want || key != tc.key || accepted != tc.accepted {
				t.Fatalf("got (%q, %q, %t), want (%q, %q, %t)", got, key, accepted, tc.want, tc.key, tc.accepted)
			}
			if !reflect.DeepEqual(queries, tc.queries) {
				t.Fatalf("queries %v, want %v", queries, tc.queries)
			}
		})
	}
}
