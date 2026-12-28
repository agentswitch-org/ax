package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestPickerPeerEditsPartialFailure(t *testing.T) {
	if log := os.Getenv("AX_TEST_PEER_EDIT_LOG"); log != "" {
		args := os.Args[slices.Index(os.Args, "--")+1:]
		f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(f, strings.Join(args, " "))
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		// The owner processed the command, but the reply was lost. A
		// second stop could now kill a replacement with the same ID.
		if slices.Contains(args, "lost") {
			fmt.Fprintln(os.Stderr, "reply lost")
			os.Exit(1)
		}
		return
	}
	isolatedStatusCfg(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "edits")
	t.Setenv("AX_TEST_PEER_EDIT_LOG", log)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	transport := testcmd.Arg(exe) + " -test.run=^TestPickerPeerEditsPartialFailure$ --"
	cfg := fmt.Sprintf("[[host]]\nname = 'peer'\ntransport = %q\nraw_argv = true\nax = 'peer-ax'\n", transport)
	if err := os.WriteFile(os.Getenv("AX_CONFIG"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	h := config.Host{Name: "peer", Transport: transport, RawArgv: true, Ax: "peer-ax"}
	good := session.Session{Host: h.Name, Details: session.Details{ID: "good"}}
	lost := session.Session{Host: h.Name, Details: session.Details{ID: "lost"}}
	fed := newFederation([]config.Host{h})
	fed.record(h.Name, hostResult{source: h, state: view.HostOnline, sessions: []session.Session{good, lost}})
	app := App{}
	err = app.killSessions(fed.hostMap(), []session.Session{good, lost, good})
	if err == nil || !strings.Contains(err.Error(), "peer/lost") || !strings.Contains(err.Error(), "reply lost") || strings.Contains(err.Error(), "peer/good") {
		t.Fatalf("incorrect stop results: %v", err)
	}
	changes := []finder.ArchiveChange{{Session: good, Archived: true}, {Session: lost, Archived: true}}
	failed := app.applyArchiveChanges(fed.hostMap(), fed, changes)
	if len(failed) != 1 || failed["peer/lost"] == nil || !strings.Contains(failed["peer/lost"].Error(), "reply lost") {
		t.Fatalf("incorrect archive results: %v", failed)
	}
	rows := fed.got[h.Name].sessions
	if !rows[0].Archived || rows[1].Archived || meta.Load(good.ID).Archived {
		t.Fatalf("archive crossed owners or changed a failed row: %+v", rows)
	}
	if err := os.WriteFile(os.Getenv("AX_CONFIG"), []byte(strings.ReplaceAll(cfg, "peer-ax", "new-ax")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := app.killSessions(fed.hostMap(), []session.Session{good}); err == nil || !strings.Contains(err.Error(), "host changed") {
		t.Fatalf("stopped on a repointed host: %v", err)
	}
	if failed := app.applyArchiveChanges(fed.hostMap(), fed, changes); len(failed) != 2 {
		t.Fatalf("archive followed a repointed host: %v", failed)
	}
	const want = "peer-ax kill good\npeer-ax kill lost\npeer-ax archive --force good lost\npeer-ax archive --force good\npeer-ax archive --force lost\n"
	if got, err := os.ReadFile(log); err != nil || string(got) != want {
		t.Fatalf("unexpected peer commands (stops must never replay): %q, %v", got, err)
	}
}
