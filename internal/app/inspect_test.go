package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestSessionInspectionCommands(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: "exact", Harness: "claude"}}}
	}})
	var buf bytes.Buffer
	if err := runSessionCommand(t.Context(), svc, "inspect", []string{"--json", "--host", "local", "exact"}, &buf); err != nil {
		t.Fatal(err)
	}
	var got service.SessionInspection
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil || got.ID != "exact" || got.Harness != "claude" || got.Lifecycle != "dormant" || !got.Capabilities.Turns || got.Capabilities.Events || got.Capabilities.Draft {
		t.Fatalf("%v: %s", err, buf.String())
	}
	buf.Reset()
	if err := runSessionCommand(t.Context(), svc, "inspect", []string{"--host", "local", "exact"}, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "Locations:") || strings.Contains(buf.String(), "Target") {
		t.Fatalf("inspect text output used legacy Target label: %s", buf.String())
	}
	for _, args := range [][]string{{"--host", "alpha", "beta/exact"}, {"exact", "second"}, {"exact", "--unknown"}, {"ex"}} {
		if err := runSessionCommand(t.Context(), svc, "inspect", args, &buf); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
	args := []string{"--run-id", "old", "--prompt-id", "per_1", "--challenge", "abc", "--choice", "once", "exact", "--json"}
	if err := runSessionCommand(t.Context(), svc, "respond", args, &buf); !errors.Is(err, service.ErrPromptChanged) {
		t.Fatalf("stale challenge: %v", err)
	}
}
