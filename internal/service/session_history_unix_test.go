//go:build darwin || linux

package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/google/uuid"
)

func TestSessionHistoryFreshManagedPi(t *testing.T) {
	_, root := managedFixture(t)
	ctx := t.Context()
	id := uuid.NewString()
	cfg := config.Config{Mux: "none", Harnesses: []config.Harness{{Name: "pi", Format: "pi", Glob: config.StringList{filepath.Join(root, "*.jsonl")}, IDRe: `/(?P<id>[^/]+)\.jsonl$`}}}
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }})
	run, err := broker.Start(ctx, broker.Spec{ID: id, Format: "pi", Harness: "pi", Dir: root, Argv: []string{"/bin/cat"}, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, run.RunID) })
	inspect := func(readOnly bool) SessionInspection {
		t.Helper()
		out, err := svc.Inspect(ctx, id, InspectOptions{ReadOnly: readOnly, RunInput: true, Events: true, HistoryPages: true})
		if err != nil || out.RunID != run.RunID || !out.Managed || out.ID != id {
			t.Fatalf("run identity: %+v %v", out, err)
		}
		return out
	}
	if caps := inspect(false).Capabilities; caps.RunInput || caps.Send || caps.HistoryPages || caps.Events {
		t.Fatalf("provisional launch granted capabilities: %+v", caps)
	}
	if err := live.StartPi(id, run.PID); err != nil {
		t.Fatal(err)
	}
	route := axdir.StatePath("pi-tui", strconv.Itoa(run.PID))
	path := filepath.Join(root, id+".jsonl")
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(route, id+"\t"+id)
	if p, err := svc.ReadHistoryPage(ctx, id, "0", 10); err == nil || p.Cursor != "" {
		t.Fatalf("invented an empty journal: %+v %v", p, err)
	}
	write(route+".fresh", id+"\t"+run.RunID+"\t"+path)
	for _, ro := range []bool{false, true} {
		caps := inspect(ro).Capabilities
		if !caps.HistoryPages || !caps.Events || caps.Send == ro || caps.RunInput == ro || caps.Terminal || caps.Stage {
			t.Fatalf("readOnly=%t: %+v", ro, caps)
		}
	}
	start, err := svc.ReadHistoryPage(ctx, id, "0", 10)
	if err != nil || start.Cursor == "" || start.Turns == nil || len(start.Turns) != 0 || start.More {
		t.Fatalf("pre-save page: %+v %v", start, err)
	}
	r := eventReader{svc: svc, id: id, key: id}
	before, err := r.readLocal(ctx, nil)
	if err != nil || before.RunID != run.RunID || before.Turns == nil || len(before.Turns) != 0 {
		t.Fatalf("pre-save events: %+v %v", before, err)
	}
	waiting := r
	write(path, fmt.Sprintf(`{"type":"session","id":%q,"cwd":%q}
{"type":"message","message":{"role":"user","content":"first save"}}
`, id, root))
	if err := os.Remove(route + ".fresh"); err != nil {
		t.Fatal(err)
	}
	after, err := r.readLocal(ctx, before)
	if err != nil || after.RunID != run.RunID || !after.Covers(before.Cursor) || len(after.Turns) != 1 || after.Turns[0].Text != "first save" {
		t.Fatalf("first save events: %+v %v", after, err)
	}
	page, err := svc.ReadHistoryPage(ctx, id, start.Cursor, 10)
	if err != nil || page.Reset || len(page.Turns) != 1 || page.Turns[0].Text != "first save" {
		t.Fatalf("first save recovery: %+v %v", page, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.refresh = time.Time{}
	if h, err := r.readLocal(ctx, after); err == nil || h != nil {
		t.Fatalf("lost journal became a fresh Session: %+v %v", h, err)
	}
	if p, err := svc.ReadHistoryPage(ctx, id, "0", 10); err == nil || p.Cursor != "" {
		t.Fatalf("lost journal became an empty page: %+v %v", p, err)
	}
	// A stream awaiting its first save must also notice agent_end when
	// no durable journal ever materializes.
	if h, err := waiting.readLocal(ctx, before); err == nil || h != nil {
		t.Fatalf("stale pre-save proof survived turn end: %+v %v", h, err)
	}
}
