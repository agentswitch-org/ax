package app

import (
	"reflect"
	"testing"
)

func TestReadRoute(t *testing.T) {
	cases := []struct {
		name          string
		args          []string
		wantHost      string
		wantRest      []string
		wantStreaming bool
	}{
		{"host/id one-shot", []string{"box01/abc"}, "box01", []string{"abc"}, false},
		{"host/id --follow streams", []string{"box01/abc", "--follow"}, "box01", []string{"abc", "--follow"}, true},
		{"value flag before host/id does not shadow id", []string{"--limit", "1", "box01/abc"}, "box01", []string{"--limit", "1", "abc"}, false},
		{"bare local id does not route", []string{"abc"}, "", []string{"abc"}, false},
		{"local --follow does not route", []string{"abc", "--follow"}, "", []string{"abc", "--follow"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, rest, streaming := readRoute(tc.args)
			if host != tc.wantHost {
				t.Errorf("host = %q, want %q", host, tc.wantHost)
			}
			if !reflect.DeepEqual(rest, tc.wantRest) {
				t.Errorf("rest = %#v, want %#v", rest, tc.wantRest)
			}
			if streaming != tc.wantStreaming {
				t.Errorf("streaming = %v, want %v", streaming, tc.wantStreaming)
			}
		})
	}
}

func TestTagRoute(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantHost string
		wantRest []string
	}{
		{"host/id routes", []string{"box01/abc", "--outcome", "success"}, "box01", []string{"abc", "--outcome", "success"}},
		{"leading id then --host routes", []string{"abc", "--host", "box01", "--outcome", "success"}, "box01", []string{"abc", "--outcome", "success"}},
		{"bare local id does not route", []string{"abc", "--outcome", "success"}, "", []string{"abc", "--outcome", "success"}},

		{"self-tag with slashed --task stays local", []string{"--task", "fix internal/app/x.go"}, "", []string{"--task", "fix internal/app/x.go"}},
		{"self-tag --run stays local", []string{"--run", "R", "--outcome", "success"}, "", []string{"--run", "R", "--outcome", "success"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, rest := tagRoute(tc.args)
			if host != tc.wantHost {
				t.Errorf("host = %q, want %q", host, tc.wantHost)
			}
			if !reflect.DeepEqual(rest, tc.wantRest) {
				t.Errorf("rest = %#v, want %#v", rest, tc.wantRest)
			}
		})
	}
}

func TestResultAndKillRouteViaDehost(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantHost string
		wantRest []string
	}{
		{"host/id routes", []string{"box01/abc"}, "box01", []string{"abc"}},
		{"--host routes", []string{"--host", "box01", "abc"}, "box01", []string{"abc"}},
		{"result --json after host/id", []string{"box01/abc", "--json"}, "box01", []string{"abc", "--json"}},
		{"bare local id does not route", []string{"abc"}, "", []string{"abc"}},
		{"kill multiple ids forwarded to host", []string{"box01/id1", "id2"}, "box01", []string{"id1", "id2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, rest := dehost(tc.args)
			if host != tc.wantHost {
				t.Errorf("host = %q, want %q", host, tc.wantHost)
			}
			if !reflect.DeepEqual(rest, tc.wantRest) {
				t.Errorf("rest = %#v, want %#v", rest, tc.wantRest)
			}
		})
	}
}
