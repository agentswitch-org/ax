package wire

import (
	"encoding/json"
	"github.com/agentswitch-org/ax/internal/session"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCapabilityRoundTrips(t *testing.T) {
	in := Report{
		SchemaVersion: SchemaVersion,
		Hostname:      "box",
		Capability: &Capability{
			AxVersion:    "1.2.0+abc1234",
			WireVersion:  SchemaVersion,
			Harnesses:    []string{"claude", "pi"},
			OS:           "linux",
			Shell:        "zsh -lic",
			Mux:          "tmux",
			Headless:     true,
			AgentFeed:    true,
			StageDraft:   true,
			RexLocations: true,
		},
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out Report
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Capability == nil {
		t.Fatal("capability block dropped on round-trip")
	}
	got := *out.Capability
	if got.AxVersion != "1.2.0+abc1234" || got.WireVersion != SchemaVersion ||
		got.OS != "linux" || got.Shell != "zsh -lic" || got.Mux != "tmux" ||
		!got.Headless || !got.RexLocations || !got.AgentFeed || !got.StageDraft ||
		strings.Join(got.Harnesses, ",") != "claude,pi" {
		t.Fatalf("capability field mismatch after round-trip: %+v", got)
	}
}

func TestOlderReportTolerated(t *testing.T) {
	old := `{"schema_version":4,"hostname":"old","generated_at":"2020-01-01T00:00:00Z","sessions":[]}`
	var rep Report
	if err := json.Unmarshal([]byte(old), &rep); err != nil {
		t.Fatalf("older report should decode: %v", err)
	}
	if rep.SchemaVersion != 4 {
		t.Fatalf("schema version misread: %d", rep.SchemaVersion)
	}
	if rep.Capability != nil {
		t.Fatalf("older report must yield a nil capability, got %+v", rep.Capability)
	}
}

func TestRetentionFieldsRoundTrip(t *testing.T) {
	at := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	in := Report{
		SchemaVersion: SchemaVersion,
		Sessions:      []Session{{Details: session.Details{ID: "s1", Archived: true, ArchivedAt: at}, Lifecycle: "concluded", Ephemeral: true}},
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Report
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	got := out.Sessions[0]
	if got.Lifecycle != "concluded" || !got.Archived || !got.ArchivedAt.Equal(at) || !got.Ephemeral {
		t.Fatalf("retention fields lost: %+v", got)
	}
}

func TestNewerReportTolerated(t *testing.T) {
	newer := `{"schema_version":99,"hostname":"future","capability":{"ax_version":"9.9","wire_version":99,"os":"plan9","future_field":42},"sessions":[]}`
	var rep Report
	if err := json.Unmarshal([]byte(newer), &rep); err != nil {
		t.Fatalf("newer report should decode, ignoring unknown fields: %v", err)
	}
	if rep.Capability == nil || rep.Capability.AxVersion != "9.9" || rep.Capability.OS != "plan9" {
		t.Fatalf("known capability fields should still decode from a newer report: %+v", rep.Capability)
	}
	if rep.Capability.AgentFeed || rep.Capability.StageDraft {
		t.Fatal("missing capabilities must not enable optional peer methods")
	}
}

func TestLegacySessionJSONRetainsPickerFields(t *testing.T) {
	const fixture = `{"harness":"fixture","store":"secondary","id":"session-1","dir":"/projects/demo","model":"fixture-model","title":"title","last":"2026-12-08T01:02:03Z","in_tok":11,"out_tok":12,"cache_read_tok":13,"cache_write_tok":14,"ctx_tok":15,"ctx_window":16,"cost":1.5,"has_cost":true,"name":"name","task":"task","group":"group","parent":"parent","origin":"origin","mode":"mode","labels":["project=demo"],"state":"live","activity":"idle","lifecycle":"live","archived":true,"archived_at":"2026-12-08T01:02:03Z","ephemeral":true,"dir_exists":true,"yolo":true,"waiting":"input","done":true,"failed":true,"fail_reason":"reason","terminal_at":"2026-12-08T01:02:03Z","idle_since":"2026-12-08T01:02:03Z","launch_id":"launch-1"}`
	var s Session
	if err := json.Unmarshal([]byte(fixture), &s); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var want, got map[string]any
	if err := json.Unmarshal([]byte(fixture), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	for _, retired := range []string{"task", "origin", "fail_reason", "launch_id"} {
		if _, exists := got[retired]; exists {
			t.Fatalf("retired coordinator field %q remains in the report", retired)
		}
		delete(want, retired)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("picker fields changed:\ngot %v\nwant %v", got, want)
	}
}
