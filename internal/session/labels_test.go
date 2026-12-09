package session

import (
	"reflect"
	"testing"
)

func TestLabelValue(t *testing.T) {
	labels := []string{"pinned", "workstream=blog", "area=lan302"}
	if v := LabelValue(labels, "workstream"); v != "blog" {
		t.Fatalf("workstream = %q", v)
	}
	if v := LabelValue(labels, "area"); v != "lan302" {
		t.Fatalf("area = %q", v)
	}
	if v := LabelValue(labels, "pinned"); v != "" {
		t.Fatalf("bare label should have no value, got %q", v)
	}
	if v := LabelValue(labels, "missing"); v != "" {
		t.Fatalf("missing key should be empty, got %q", v)
	}
}

func TestLabelKeys(t *testing.T) {
	ss := []Session{
		{Details: Details{Labels: []string{"workstream=a", "pinned"}}},
		{Details: Details{Labels: []string{"area=x", "workstream=b"}}},
	}
	got := LabelKeys(ss)
	want := []string{"workstream", "area"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
}

func TestEditLabels(t *testing.T) {
	cases := []struct {
		in   []string
		edit string
		want []string
	}{
		{nil, "workstream=hd", []string{"workstream=hd"}},
		{[]string{"workstream=hd"}, "workstream=video", []string{"workstream=video"}},
		{[]string{"workstream=hd", "pinned"}, "-workstream", []string{"pinned"}},
		{[]string{"workstream=hd", "pinned"}, "-pinned", []string{"workstream=hd"}},
		{[]string{"workstream=hd"}, "workstream=", nil},
		{[]string{"pinned"}, "pinned", []string{"pinned"}},
		{[]string{"a=1"}, "  b = 2 ", []string{"a=1", "b=2"}},
		{[]string{"a=1"}, "", []string{"a=1"}},
	}
	for _, c := range cases {
		got := EditLabels(c.in, c.edit)
		if len(got) == 0 && len(c.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("EditLabels(%v, %q) = %v, want %v", c.in, c.edit, got, c.want)
		}
	}
}

func TestHasLabel(t *testing.T) {
	labels := []string{"pinned", "workstream=blog"}
	for _, want := range []string{"pinned", "workstream=blog", "workstream"} {
		if !HasLabel(labels, want) {
			t.Fatalf("HasLabel(%q) = false", want)
		}
	}
	for _, not := range []string{"workstream=other", "area", "blog"} {
		if HasLabel(labels, not) {
			t.Fatalf("HasLabel(%q) = true", not)
		}
	}
}

func TestEditLabelsReplacesOnAdd(t *testing.T) {
	got := EditLabels([]string{"ws=a"}, "ws=b")
	if len(got) != 1 || got[0] != "ws=b" {
		t.Fatalf("re-tag = %v, want [ws=b]", got)
	}
}

func TestLabelEditsPreserveSharedLabels(t *testing.T) {
	original := []string{"phase", "phase=old", "phase=other", "phaseful", "=emptykey", "blank=", "pair=a=b"}
	for _, tc := range []struct {
		edit string
		want []string
	}{
		{"phase=new", []string{"phase", "phaseful", "=emptykey", "blank=", "pair=a=b", "phase=new"}},
		{"-phase", []string{"phaseful", "=emptykey", "blank=", "pair=a=b"}},
		{"-phase=old", []string{"phase", "phase=other", "phaseful", "=emptykey", "blank=", "pair=a=b"}},
		{"blank=", []string{"phase", "phase=old", "phase=other", "phaseful", "=emptykey", "pair=a=b"}},
	} {
		t.Run(tc.edit, func(t *testing.T) {
			shared := append([]string(nil), original...)
			got := EditLabels(shared, tc.edit)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("labels = %v, want %v", got, tc.want)
			}
			if !reflect.DeepEqual(shared, original) {
				t.Fatalf("edit changed a shared session's labels: %v", shared)
			}
		})
	}
}
