package service

import (
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestRemoteTransportFieldsPreservesModeAndTimeoutDifferences(t *testing.T) {
	sshHost := config.Host{Name: "box", Transport: "ssh -t box", Shell: "posix"}

	// Interactive allocates/keeps -t without BatchMode or ConnectTimeout.
	fields, isSSH, err := RemoteTransportFields(sshHost, true, false, 8)
	if err != nil || !isSSH || !slices.Equal(fields, []string{"ssh", "-t", "box"}) {
		t.Fatalf("interactive = (%v, %t, %v)", fields, isSSH, err)
	}

	// Non-interactive strips -t and applies the caller's ConnectTimeout (4 vs 8).
	fields4, isSSH4, err := RemoteTransportFields(sshHost, false, false, 4)
	if err != nil || !isSSH4 || !slices.Equal(fields4, []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=4", "box"}) {
		t.Fatalf("noninteractive(4) = (%v, %t, %v)", fields4, isSSH4, err)
	}
	fields8, isSSH8, err := RemoteTransportFields(sshHost, false, false, 8)
	if err != nil || !isSSH8 || !slices.Equal(fields8, []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "box"}) {
		t.Fatalf("noninteractive(8) = (%v, %t, %v)", fields8, isSSH8, err)
	}

	// Streaming strips -t/-tt without injecting BatchMode or ConnectTimeout.
	streamHost := config.Host{Name: "box", Transport: "ssh -tt box"}
	streamFields, isSSHStream, err := RemoteTransportFields(streamHost, false, true, 8)
	if err != nil || !isSSHStream || !slices.Equal(streamFields, []string{"ssh", "box"}) {
		t.Fatalf("stream = (%v, %t, %v)", streamFields, isSSHStream, err)
	}

	// RawArgv preserves transport verbatim across modes.
	rawHost := config.Host{Name: "pod", Transport: "kubectl exec -t pod --", RawArgv: true}
	rawFields, isSSHRaw, err := RemoteTransportFields(rawHost, false, false, 4)
	if err != nil || isSSHRaw || !slices.Equal(rawFields, []string{"kubectl", "exec", "-t", "pod", "--"}) {
		t.Fatalf("raw = (%v, %t, %v)", rawFields, isSSHRaw, err)
	}
}

func TestSharedFederationValidationAndUnpacking(t *testing.T) {
	if ValidPeerReportVersion(wire.Report{SchemaVersion: wire.MinSchemaVersion - 1}) ||
		ValidPeerReportVersion(wire.Report{SchemaVersion: wire.SchemaVersion + 1}) ||
		!ValidPeerReportVersion(wire.Report{SchemaVersion: wire.SchemaVersion}) {
		t.Fatal("ValidPeerReportVersion bounds mismatch")
	}

	rep := wire.Report{
		SchemaVersion: wire.SchemaVersion,
		Sessions: []wire.Session{
			{Details: session.Details{ID: "local-1", Harness: "codex"}, Runtime: state.Runtime{State: state.Live}},
			{Details: session.Details{ID: "hop/forwarded", Harness: "codex"}},
			{Details: session.Details{ID: "", Harness: "codex"}},
		},
	}
	ss, rt := UnpackPeerSessions("worker", rep)
	if len(ss) != 1 || ss[0].ID != "local-1" || ss[0].Host != "worker" || rt["worker/local-1"].State != state.Live {
		t.Fatalf("UnpackPeerSessions = %+v / %+v", ss, rt)
	}

	if _, _, ok := UnpackPeerLocation("worker", wire.Location{}); ok {
		t.Fatal("accepted empty peer location")
	}
	loc, agents, ok := UnpackPeerLocation("worker", wire.Location{
		Session: "work",
		Agents:  []string{"s1", "", "other/s2"},
	})
	if !ok || loc.Instance != "worker::mux" || loc.SessionID != "work" || !slices.Equal(agents, []string{"worker/s1"}) {
		t.Fatalf("UnpackPeerLocation = (%+v, %v, %t)", loc, agents, ok)
	}

	hosts := []config.Host{{Name: "self-alias"}, {Name: "offline-dup"}, {Name: "online-canon"}, {Name: "second-online"}}
	nodes := map[string]struct {
		id     string
		online bool
	}{
		"self-alias":    {"local-node", true},
		"offline-dup":   {"peer-node", false},
		"online-canon":  {"peer-node", true},
		"second-online": {"peer-node", true},
	}
	suppressed := ClassifyPeerNodeIDs(hosts, "local-node", func(name string) (string, bool) {
		n := nodes[name]
		return n.id, n.online
	})
	if suppressed["self-alias"] != "self" || suppressed["offline-dup"] != "duplicate" || suppressed["online-canon"] != "" || suppressed["second-online"] != "duplicate" {
		t.Fatalf("ClassifyPeerNodeIDs = %+v", suppressed)
	}

	// validatePeerLocation rejects mismatched host, control chars, and missing parent when required.
	if _, err := validatePeerLocation("worker", &TargetLocation{Instance: "other::tmux", SessionID: "$1"}, true); err == nil {
		t.Fatal("accepted foreign host location")
	}
	if _, err := validatePeerLocation("worker", &TargetLocation{Instance: "worker::tmux", SessionID: "$1\n"}, false); err == nil {
		t.Fatal("accepted control char in location")
	}
	if _, err := validatePeerLocation("worker", &TargetLocation{Instance: "worker::tmux"}, true); err == nil {
		t.Fatal("accepted missing parent for launch")
	}
	if got, err := validatePeerLocation("worker", &TargetLocation{Instance: "worker::tmux"}, false); err != nil || got != nil {
		t.Fatalf("optional parent on resume = (%+v, %v)", got, err)
	}
	got, err := validatePeerLocation("worker", &TargetLocation{Instance: "worker::tmux:default", SessionID: " $1 ", WindowID: " @2 "}, true)
	if err != nil || got == nil || got.Instance != "tmux:default" || got.SessionID != "$1" || got.WindowID != "@2" {
		t.Fatalf("valid peer location = (%+v, %v)", got, err)
	}
}
