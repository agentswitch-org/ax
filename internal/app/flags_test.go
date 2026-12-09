package app

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestFlagsPreserveValuesAndInterspersedPositionals(t *testing.T) {
	var text string
	var explicit *string
	var enabled bool
	var repeated []string
	var limit int
	var timeout time.Duration
	pos, err := parseFlags([]string{"session", "--text", "a'b; $(literal)\n日本語", "--explicit", "", "--on", "--add", "one", "--alias", "two", "tail", "--limit", "12", "--timeout", "250ms"}, map[string]any{
		"--text": &text, "--explicit": &explicit, "--on": &enabled, "--add": &repeated, "--alias": &repeated, "--limit": &limit, "--timeout": &timeout,
	}, true)
	if err != nil || !reflect.DeepEqual(pos, []string{"session", "tail"}) || text != "a'b; $(literal)\n日本語" || explicit == nil || *explicit != "" || !enabled || !reflect.DeepEqual(repeated, []string{"one", "two"}) || limit != 12 || timeout != 250*time.Millisecond {
		t.Fatalf("parsed flags: %q, %q, %v, %t, %q, %d, %v, %v", pos, text, explicit, enabled, repeated, limit, timeout, err)
	}
}

func TestFlagsRejectInvalidValues(t *testing.T) {
	var number int
	var duration time.Duration
	for _, args := range [][]string{{"--number"}, {"--number", "typo"}, {"--duration", "typo"}, {"--unknown"}} {
		_, err := parseFlags(args, map[string]any{"--number": &number, "--duration": &duration}, true)
		if err == nil || !strings.Contains(err.Error(), args[0]) {
			t.Fatalf("accepted invalid %q: %v", args, err)
		}
	}
	pos, err := parseFlags([]string{"--literal", "prompt"}, nil, false)
	if err != nil || !reflect.DeepEqual(pos, []string{"--literal", "prompt"}) {
		t.Fatalf("literal arguments: %q %v", pos, err)
	}
}
