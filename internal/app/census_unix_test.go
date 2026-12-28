//go:build darwin || linux

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func censusList(t *testing.T, m mux.Multiplexer) wire.Report {
	t.Helper()
	out := captureStdout(t, func() { App{mux: m}.List([]string{"--all", "--json"}) })
	var report wire.Report
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("list JSON: %v: %s", err, out)
	}
	return report
}

// The mux fixture supplies foreground observations, not conversations. Exercise
// both public projections and the picker catalog across successive observations.
func TestCensusBuiltins(t *testing.T) {
	for _, name := range []string{"claude", "codex", "pi", "omp", "opencode", "grok", "agy"} {
		t.Run(name, func(t *testing.T) {
			home := isolate(t)
			cfg := config.Default()
			h, ok := harness.LookupConfig(cfg.Harnesses, name)
			if !ok {
				t.Fatal("missing built-in")
			}
			id := "10000000-0000-4000-8000-000000000041"
			if name == "opencode" {
				id = "ses_census"
			}
			loc := mux.Location{Instance: "fixture", SessionID: "$1", WindowID: "@2", Window: id}
			m := &currentMux{origin: loc}
			m.Multiplexer = mux.New("none")
			p := mux.Pane{ID: "%1", Locator: "work:2.0", Agent: name, Cmd: name, AgentStatus: "working", Location: loc, Cwd: home, Title: id, Tag: id}
			shell := mux.Pane{ID: "%2", Locator: "work:2.1", Cmd: "zsh", Agent: name, SessionID: id, Tag: id, Location: loc}
			helper := mux.Pane{ID: "%3", Locator: "work:2.2", Cmd: "ax", Start: "ax serve", Title: name, Location: loc}
			var indexed []session.Session
			svc := service.New(service.Options{LocalOnly: true, Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return slices.Clone(indexed) }})
			check := func(want string, routed bool) string {
				t.Helper()
				m.panes = []mux.Pane{p, shell, helper}
				inv, err := m.Inventory()
				u := finder.HostUpdate{Config: cfg, Sessions: slices.Clone(indexed)}
				u.DiscoverLocal(m, &inv, err, false)
				rep := listReport(finder.View{Config: cfg, Sessions: u.Sessions, Inventory: u.Inventory, Meta: u.Meta, Targets: u.Targets})
				if indexed == nil {
					rep = censusList(t, m)
				}
				snap, err := svc.Snapshot(t.Context(), service.ListOptions{State: state.Live, ExcludeNonAgent: true})
				if err != nil || len(snap.Sessions) != 1 || len(rep.Sessions) != 1 || len(u.Sessions) != 1 {
					t.Fatalf("inventory: list=%+v snapshot=%+v picker=%+v err=%v", rep.Sessions, snap.Sessions, u.Sessions, err)
				}
				cli, web := rep.Sessions[0], snap.Sessions[0]
				meta := u.Meta[u.Sessions[0].ID]
				if want == "" && !adopt.IsNativeID(cli.ID) || want != "" && cli.ID != want || cli.ID != web.Key || cli.Harness != name || web.Harness != name || cli.State != state.Live || meta.State != state.Live || cli.Activity != p.AgentStatus || web.Activity != cli.Activity || meta.Activity != cli.Activity || web.PaneID != p.ID || web.LocationKey != loc.Key() || meta.LocationKey != loc.Key() || cli.ObservedOnly || web.ObservedOnly {
					t.Fatalf("identity or activity: list=%+v snapshot=%+v picker=%+v", cli, web, meta)
				}
				if !slices.Equal(cli.LocationKeys, web.LocationKeys) || slices.Contains(cli.LocationKeys, loc.Key()) != routed || len(rep.Locations) != 1 || !slices.Equal(rep.Locations[0].Agents, []string{cli.ID}) {
					t.Fatalf("route mismatch: %+v %+v", rep, web)
				}
				return cli.ID
			}
			first := check("", false)
			p.ID, p.Locator, p.AgentStatus = "%9", "work:2.9", "idle"
			if next := check("", false); first == next {
				t.Fatal("restored pane reused old handle")
			}
			if name == "pi" || name == "omp" {
				p.PID = os.Getpid()
				start := live.StartPi
				if name == "omp" {
					start = live.StartOMP
				}
				if err := start(id, p.PID); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(axdir.State(name+"-tui"), fmt.Sprint(p.PID))
				report := func(stale bool) {
					t.Helper()
					if err := os.WriteFile(path, []byte(id+"\t"+id), 0600); err != nil {
						t.Fatal(err)
					}
					if stale {
						old := time.Now().Add(-time.Minute)
						if err := os.Chtimes(path, old, old); err != nil {
							t.Fatal(err)
						}
					}
					panes := []mux.Pane{p}
					mux.IdentifyPanes(panes, cfg.Harnesses)
					p = panes[0]
				}
				report(true)
				check("", false)
				report(false)
				check(id, true)
			} else {
				// A concrete identity need not carry independent input proof.
				p.SessionID, p.SessionVerified = id, name == "codex"
			}
			indexed = []session.Session{{Details: session.Details{ID: id, Harness: name, Dir: home}, Format: h.Format}}
			check(id, p.SessionVerified)
		})
	}
}

func TestCensusConcurrentWriters(t *testing.T) {
	home := isolate(t)
	cfg := config.Default()
	const id = "10000000-0000-4000-8000-000000000042"
	loc := mux.Location{Instance: "tmux:a", SessionID: "$1", WindowID: "@1"}
	m := &currentMux{origin: loc}
	m.Multiplexer = mux.New("none")
	a := mux.Pane{Location: loc, ID: "%1", Locator: "work:1.0", Cwd: home, Agent: "claude", Cmd: "claude", SessionID: id, SessionVerified: true}
	b := a
	b.ID, b.Locator = "%2", "work:1.1"
	rows := []session.Session{{Details: session.Details{ID: id, Harness: "claude", Dir: home}}}
	svc := service.New(service.Options{Mux: m, LocalOnly: true, IndexSessions: func(config.Config) []session.Session { return slices.Clone(rows) }})
	check := func(second mux.Pane, count int) finder.View {
		t.Helper()
		m.panes = []mux.Pane{a, second}
		inv, _ := m.Inventory()
		inv.Associate(a, id)
		u := finder.HostUpdate{Config: cfg, Sessions: slices.Clone(rows)}
		u.DiscoverLocal(m, &inv, nil, false)
		v := finder.View{Config: cfg, Sessions: u.Sessions, Inventory: u.Inventory, Meta: u.Meta, Targets: u.Targets}
		snap, err := svc.Snapshot(t.Context(), service.ListOptions{State: state.Live, ExcludeNonAgent: true})
		if err != nil || len(snap.Sessions) != count {
			t.Fatalf("writers: %+v %v", snap.Sessions, err)
		}
		seen := make(map[string]bool)
		for _, row := range snap.Sessions {
			if seen[row.ID] || count == 2 && (!adopt.IsNativeID(row.ID) || len(row.LocationKeys) != 0) || count == 1 && row.ID != id {
				t.Fatalf("spliced identity: %+v", row)
			}
			seen[row.ID] = true
		}
		for _, s := range listReport(v).Sessions {
			if s.State == state.Live {
				if !seen[s.ID] || count == 2 && len(s.LocationKeys) != 0 {
					t.Fatalf("unexpected live writer: %+v", s)
				}
				delete(seen, s.ID)
			}
		}
		if len(seen) != 0 {
			t.Fatalf("missing live rows: %v", seen)
		}
		return v
	}
	check(b, 2)
	b.ID = a.ID // one physical pane through two linked locators
	v := check(b, 1)
	v.InventoryErr = context.DeadlineExceeded
	if rep := listReport(v); len(rep.Locations) != 0 || len(rep.Sessions[0].LocationKeys) != 0 {
		t.Fatalf("failed inventory still exported a route: %+v", rep)
	}
}

func TestCensusManagedHeadless(t *testing.T) {
	home := isolate(t)
	writeAppCfg(t, "offline=true\nauto_stores=false\nmux='none'\n")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	m := mux.New("none")
	svc := service.New(service.Options{LocalOnly: true, Mux: m})
	helper := map[string][]string{
		"claude": {"mcp", "serve"}, "codex": {"app-server"}, "pi": {"--mode", "rpc"}, "omp": {"serve"},
		"opencode": {"serve"}, "grok": {"--prompt", "one-shot"}, "agy": {"--print", "one-shot"},
	}
	cfg := config.Default()
	for n, h := range cfg.Harnesses {
		t.Run(h.Name, func(t *testing.T) {
			args, ok := helper[h.Name]
			if !ok {
				t.Fatalf("add census coverage for %s", h.Name)
			}
			plan, err := harness.ManagedPlan(h, "", harness.CommandPlan{Argv: append([]string{h.Name}, args...)})
			if err != nil || plan.Managed() {
				t.Fatalf("helper became a managed Session: %+v %v", plan, err)
			}
			id := fmt.Sprintf("20000000-0000-4000-8000-%012d", n+1)
			info, err := broker.Start(t.Context(), broker.Spec{ID: id, Harness: h.Name, Format: h.Format, Dir: home, Argv: []string{"/bin/cat"}})
			if err != nil {
				t.Fatal(err)
			}
			route := filepath.Join(axdir.State("omp-tui"), fmt.Sprint(info.PID))
			t.Cleanup(func() {
				if h.Name == "omp" {
					_ = os.WriteFile(route, []byte(id+"\t"+id), 0600)
				}
				if err := broker.Stop(context.Background(), id, info.RunID); err != nil {
					t.Error(err)
				}
			})
			check := func(want string, observed bool) {
				t.Helper()
				cli := censusList(t, m)
				rep, err := svc.BuildLocalReport(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range []wire.Report{cli, rep} {
					if len(r.Sessions) != 1 || len(r.Locations) != 0 {
						t.Fatalf("lost or duplicated detached run: %+v", r)
					}
					s := r.Sessions[0]
					if s.ID != want || !s.Managed || s.ManagedRunID != info.RunID || s.Harness != h.Name || s.State != state.Live || len(s.LocationKeys) != 0 || s.ObservedOnly != observed || observed && s.Activity != "" {
						t.Fatalf("wrong generation or identity: %+v", s)
					}
				}
			}
			check(id, false)
			if h.Name == "omp" {
				if err := live.StartOMP(id, info.PID); err != nil {
					t.Fatal(err)
				}
				for _, active := range []string{id, "", id} {
					if err := os.WriteFile(route, []byte(id+"\t"+active), 0600); err != nil {
						t.Fatal(err)
					}
					if active != "" {
						check(id, false)
						continue
					}
					key := "proc-run-" + info.RunID
					check(key, true)
					if len(broker.List()) != 0 || len(session.Index(cfg)) != 0 {
						t.Fatal("unidentified run entered an action index")
					}
					got, err := svc.Inspect(t.Context(), key, service.InspectOptions{Terminal: true, Stage: true, Events: true, Draft: true})
					if err != nil || !got.ObservedOnly || got.Capabilities != (service.SessionCapabilities{}) {
						t.Fatalf("unverified managed owner: %+v %v", got, err)
					}
				}
			}
		})
	}
}
