//go:build darwin || linux

package service

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func TestFreshPiRun(t *testing.T) {
	_, root := managedFixture(t)
	id := uuid.NewString()
	info, err := broker.Start(t.Context(), broker.Spec{ID: id, Harness: "pi", Format: "pi", Dir: root, Env: os.Environ(), Argv: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
	if err := live.StartPi(id, info.PID); err != nil {
		t.Fatal(err)
	}
	route := axdir.StatePath("pi-tui", strconv.Itoa(info.PID))
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(route, id+"\t"+id)
	row := session.Session{Details: session.Details{ID: id, Harness: "pi"}, Managed: true, Format: "pi", ManagedRunID: info.RunID, ManagedRun: &info}
	journal := filepath.Join(root, "pi.jsonl")
	if FreshPiRun(row) {
		t.Fatal("accepted missing journal without positive evidence")
	}
	write(route+".fresh", id+"\told\t"+journal)
	if FreshPiRun(row) {
		t.Fatal("accepted evidence from another run")
	}
	write(route+".fresh", id+"\t"+info.RunID+"\t"+journal)
	if !FreshPiRun(row) {
		t.Fatal("rejected verified Pi before first save")
	}
	row.File = journal
	if FreshPiRun(row) {
		t.Fatal("accepted lost indexed journal")
	}
	row.File = ""
	write(journal, "saved")
	if FreshPiRun(row) {
		t.Fatal("accepted unindexed saved journal")
	}
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	write(route, id+"\t"+uuid.NewString())
	if FreshPiRun(row) {
		t.Fatal("accepted switched Pi")
	}
	write(route, id+"\t"+id)
}
