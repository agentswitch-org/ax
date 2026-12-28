package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

func stubFetchHostReport(t *testing.T, fn func(config.Host) (wire.Report, string, time.Duration)) {
	t.Helper()
	orig := fetchHostReportFn
	fetchHostReportFn = fn
	t.Cleanup(func() { fetchHostReportFn = orig })
}

func onlineReport() wire.Report {
	return wire.Report{
		SchemaVersion: wire.SchemaVersion,
		Capability: &wire.Capability{
			AxVersion:   "test-1.0",
			WireVersion: wire.SchemaVersion,
			Harnesses:   []string{"claude"},
			OS:          "linux",
			Shell:       "sh -c",
		},
	}
}

func TestStatusOfflineHostGraceful(t *testing.T) {
	isolatedStatusCfg(t, "dead", "live")
	stubFetchHostReport(t, func(h config.Host) (wire.Report, string, time.Duration) {
		if h.Name == "dead" {
			return wire.Report{}, view.HostOffline, 0
		}
		return onlineReport(), view.HostOnline, 3 * time.Millisecond
	})

	out := captureStdout(t, func() {
		App{mux: inactiveMux{}}.Config([]string{"status", "--json"})
	})
	var rep statusReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("status --json not parseable: %v\n%s", err, out)
	}
	byName := map[string]hostStatus{}
	for _, h := range rep.Hosts {
		byName[h.Host] = h
	}
	if d := byName["dead"]; d.Reachable || d.State != view.HostOffline {
		t.Fatalf("offline host mishandled: %+v", d)
	}
	if l := byName["live"]; !l.Reachable || l.State != view.HostOnline {
		t.Fatalf("live host should still be reported online alongside a dead one: %+v", l)
	}
}

func TestStatusHostVsAllTargeting(t *testing.T) {
	isolatedStatusCfg(t, "a", "b", "c")
	var mu sync.Mutex
	seen := map[string]int{}
	stubFetchHostReport(t, func(h config.Host) (wire.Report, string, time.Duration) {
		mu.Lock()
		seen[h.Name]++
		mu.Unlock()
		return onlineReport(), view.HostOnline, time.Millisecond
	})

	captureStdout(t, func() {
		App{mux: inactiveMux{}}.Config([]string{"status", "--host", "b", "--json"})
	})
	if seen["a"] != 0 || seen["c"] != 0 || seen["b"] != 1 {
		t.Fatalf("--host b must contact only b, saw %v", seen)
	}

	seen = map[string]int{}
	captureStdout(t, func() {
		App{mux: inactiveMux{}}.Config([]string{"status", "--json"})
	})
	for _, h := range []string{"a", "b", "c"} {
		if seen[h] != 1 {
			t.Fatalf("default status must contact every host once, saw %v", seen)
		}
	}
}

func TestStatusOlderHostCompatibility(t *testing.T) {
	isolatedStatusCfg(t, "oldbox")
	stubFetchHostReport(t, func(config.Host) (wire.Report, string, time.Duration) {
		return wire.Report{SchemaVersion: 4}, view.HostOnline, 2 * time.Millisecond
	})

	out := captureStdout(t, func() {
		App{mux: inactiveMux{}}.Config([]string{"status", "--json"})
	})
	var rep statusReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("status --json not parseable: %v\n%s", err, out)
	}
	if len(rep.Hosts) != 1 {
		t.Fatalf("expected one host row, got %d", len(rep.Hosts))
	}
	h := rep.Hosts[0]
	if !h.Reachable || h.Compat != "older" {
		t.Fatalf("pre-v5 host should be reachable/older-compat, got %+v", h)
	}
}

func TestGatherHostStatusRows(t *testing.T) {
	isolatedStatusCfg(t, "alpha", "bravo")
	stubFetchHostReport(t, func(h config.Host) (wire.Report, string, time.Duration) {
		if h.Name == "bravo" {
			return wire.Report{}, view.HostOffline, 0
		}
		return onlineReport(), view.HostOnline, 9 * time.Millisecond
	})

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	rows := gatherHostStatus(cfg.Hosts)
	if len(rows) != 2 {
		t.Fatalf("want a row per host (2), got %d", len(rows))
	}
	if rows[0].Host != "alpha" || rows[1].Host != "bravo" {
		t.Fatalf("rows must keep target order, got %q then %q", rows[0].Host, rows[1].Host)
	}
	if a := rows[0]; !a.Reachable || a.State != view.HostOnline ||
		a.LatencyMS != 9 || a.AxVersion != "test-1.0" || a.Compat != "ok" {
		t.Fatalf("online host folded wrong: %+v", a)
	}
	if b := rows[1]; b.Reachable || b.State != view.HostOffline {
		t.Fatalf("offline host must be an unreachable row, not a gap: %+v", b)
	}
}

func TestListJSONIncludesCapability(t *testing.T) {
	isolatedIndex(t, "box01")
	calls := 0
	stubFetchHost(t, func(config.Host) ([]session.Session, map[string]state.Runtime, string) {
		calls++
		return nil, nil, view.HostOnline
	})
	out := captureStdout(t, func() { App{mux: inactiveMux{}}.List([]string{"--json"}) })
	if calls != 0 {
		t.Fatalf("building the capability block must not fan out to a host, saw %d", calls)
	}
	var rep wire.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("list --json not a wire.Report: %v\n%s", err, out)
	}
	if rep.Capability == nil {
		t.Fatalf("local self-report is missing its capability block:\n%s", out)
	}
	if rep.Capability.WireVersion != wire.SchemaVersion {
		t.Fatalf("capability block underpopulated: %+v", rep.Capability)
	}
	if !rep.Capability.RemoteAXQL || rep.Capability.AXQLSchema != wire.AXQLSchemaVersion || !rep.Capability.RemoteLocations || len(rep.Capability.PeerScopes) == 0 {
		t.Fatalf("local capability block missing remote AXQL/location/scopes advertisement: %+v", rep.Capability)
	}
	if rep.Capability.Shell != strings.Join(shell.Prefix(), " ") || rep.Capability.Mux != mux.EffectiveName("") {
		t.Fatalf("capability defaults = shell %q mux %q, want shell %q mux %q",
			rep.Capability.Shell, rep.Capability.Mux, strings.Join(shell.Prefix(), " "), mux.EffectiveName(""))
	}
	if strings.Contains(out, "\"profile_hash\"") {
		t.Fatalf("retired profile hash must not be serialized:\n%s", out)
	}
}

func isolatedStatusCfg(t *testing.T, hosts ...string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var b strings.Builder
	b.WriteString("default_harness = \"claude\"\n")
	for _, h := range hosts {
		b.WriteString("\n[[host]]\nname = \"" + h + "\"\ntransport = \"ssh " + h + "\"\n")
	}
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
}

func TestConfigRejectsRetiredFleetCommands(t *testing.T) {
	oldExit := exitFn
	t.Cleanup(func() { exitFn = oldExit })
	path := filepath.Join(t.TempDir(), "config.toml")
	const original = "offline = true\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	for _, command := range []string{"sync", "rollback", "export-profile", "apply-profile"} {
		t.Run(command, func(t *testing.T) {
			code := 0
			exitFn = func(c int) { code = c }
			stderr := captureStderr(t, func() { App{}.Config([]string{command, "--all", "--yes"}) })
			if code != 2 || !strings.Contains(stderr, "retired") {
				t.Fatalf("code=%d, error=%q", code, stderr)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != original {
				t.Fatalf("configuration changed: %q, %v", data, err)
			}
		})
	}
}
