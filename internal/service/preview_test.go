package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type switchingPreviewMux struct{ *fakeMux }

func (m switchingPreviewMux) ReadScreen(target string) (string, error) {
	m.inv.Panes[0].SessionID = "switched"
	return "replacement body", nil
}

func TestPreviewUsesSavedHistoryOrExactTerminal(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	cfg := config.Default()
	loc := mux.Location{Instance: "tmux::fixture", SessionID: "$0", WindowID: "@1"}
	pane := mux.Pane{ID: "%1", PID: 123456789, Location: loc, Locator: "test:1.0", Cmd: "claude"}
	m := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:fixture", Panes: []mux.Pane{pane}}, screens: map[string]string{"%1": "terminal body"}}
	rows, _, inv, err := adopt.Discover(m, nil, cfg.HarnessNames())
	if err != nil || len(rows) != 1 {
		t.Fatalf("discover terminal: %+v %v", rows, err)
	}
	terminal := rows[0]
	saved := session.Session{Details: session.Details{ID: "saved", Harness: "claude"}, File: filepath.Join(root, "saved.jsonl")}
	if err := os.WriteFile(saved.File, []byte(`{"type":"user","message":{"role":"user","content":"saved body"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadLocalPreview(cfg, m, inv, saved, loc.Key(), false)
	if err != nil || got.Kind != PreviewTurns || len(got.Turns) != 1 || got.Turns[0].Role != "user" || got.Turns[0].Text != "saved body" {
		t.Fatalf("saved history: %+v %v", got, err)
	}
	got, err = ReadLocalPreview(cfg, m, inv, terminal, loc.Key(), false)
	if err != nil || got.Kind != PreviewScreen || got.Text != "terminal body" || len(got.Turns) != 0 {
		t.Fatalf("terminal: %+v %v", got, err)
	}
	refuse := func(row session.Session) {
		t.Helper()
		got, err := ReadLocalPreview(cfg, m, nil, row, loc.Key(), false)
		if err == nil || got.Text != "" || len(got.Turns) != 0 {
			t.Fatalf("crossed Session boundary: %+v %v", got, err)
		}
	}
	foreign := terminal
	foreign.Host = "peer"
	refuse(foreign)
	foreign = terminal
	foreign.LivePane = "%2"
	refuse(foreign)
	foreign = terminal
	foreign.ID, foreign.File = saved.ID, saved.File
	refuse(foreign)
	m.inv.Panes[0].Location.WindowID = "@2"
	refuse(terminal)
	m.inv.Panes[0] = pane
	m.inv.Panes[0].SessionID = "replacement"
	refuse(terminal)
	m.inv.Panes[0] = pane
	if got, err := ReadLocalPreview(cfg, switchingPreviewMux{m}, nil, terminal, loc.Key(), false); !errors.Is(err, ErrNotFound) || got.Text != "" {
		t.Fatalf("switch during capture: %+v %v", got, err)
	}
}

func TestPreviewPeerIdentityAndPartialSearch(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
	write := func(endpoint string) {
		t.Helper()
		body := fmt.Sprintf("[[host]]\nname='one'\ntransport='ssh %s'\n[[host]]\nname='two'\ntransport='ssh unavailable'\n", endpoint)
		if err := os.WriteFile(config.Path(), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("original")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	h := cfg.Hosts[0]
	row := session.Session{Details: session.Details{ID: "shared"}, Host: h.Name}
	var response string
	var switchPeer bool
	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		if slices.Contains(argv, "unavailable") {
			return nil, errors.New("offline")
		}
		if !slices.Contains(argv, "original") {
			t.Errorf("unexpected endpoint %v", argv)
			return nil, errors.New("unrecognized endpoint")
		}
		if strings.Contains(strings.Join(argv, " "), "search") {
			return []byte(`{"results":[{"id":"shared","hits":4}],"ids":["shared","legacy","other/foreign","-bad"]}`), nil
		}
		if switchPeer {
			write("replacement")
		}
		return []byte(response), nil
	}))
	for _, bad := range []string{
		`{"id":"other","turns":[{"role":"assistant","text":"wrong"}]}`,
		`{"id":"shared","resolved_id":"other","turns":[{"role":"assistant","text":"wrong"}]}`,
		`{"id":"shared","turns":[{"role":"screen","text":"wrong"}]}`,
	} {
		response = bad
		if got, err := ReadPeerPreview(t.Context(), h, row); !errors.Is(err, ErrNotFound) || len(got.Turns) != 0 || got.Text != "" {
			t.Fatalf("wrong peer identity: %+v, %v", got, err)
		}
	}
	response = `{"id":"shared","turns":[{"role":"trace","trace":[{"name":"Bash","output":"saved output"}]}]}`
	got, err := ReadPeerPreview(t.Context(), h, row)
	if err != nil || len(got.Turns) != 1 || len(got.Turns[0].Trace) != 1 || got.Turns[0].Trace[0].Output != "saved output" {
		t.Fatalf("lost peer trace: %+v %v", got, err)
	}
	peers := map[string]config.Host{"one": h, "two": cfg.Hosts[1]}
	statuses := []view.HostStatus{{Name: "one", State: view.HostOnline}, {Name: "two", State: view.HostOnline}}
	hits, err := SearchPeerTranscripts(t.Context(), peers, statuses, "needle")
	if err == nil || len(hits) != 2 || hits[0].Host != "one" || hits[0].ID != "shared" || hits[0].Matches != 4 || hits[1].ID != "legacy" {
		t.Fatalf("partial peer results: %+v %v", hits, err)
	}
	switchPeer = true
	if got, err := ReadPeerPreview(t.Context(), h, row); !errors.Is(err, ErrNotFound) || len(got.Turns) != 0 {
		t.Fatalf("accepted reply after endpoint change: %+v %v", got, err)
	}
	if hits, err := SearchPeerTranscripts(t.Context(), peers, statuses[:1], "needle"); !errors.Is(err, ErrNotFound) || len(hits) != 0 {
		t.Fatalf("searched replacement endpoint: %+v %v", hits, err)
	}
}

func TestPreviewSearchSharesVisibleTextAndSkipsForeignRows(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	row := session.Session{Details: session.Details{ID: "local", Harness: "claude"}, File: filepath.Join(root, "local.jsonl")}
	if err := os.WriteFile(row.File, []byte(`{"type":"user","metadata":"hidden","message":{"role":"user","content":"visible needle"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	peer, pane := row, row
	peer.Host = "one"
	pane.ID, pane.LivePane = "pane-100000000000000000000001", "%1"
	rows := []session.Session{peer, row, pane}
	opts := TranscriptSearch{PerFile: 1}
	got := slices.Collect(SearchTranscripts(cfg, rows, "needle", opts))
	if len(got) != 1 || got[0].Row != &rows[1] || !slices.Equal(got[0].Lines, []int{1}) {
		t.Fatalf("unexpected transcript hits: %+v", got)
	}
	body, err := ReadLocalPreview(cfg, nil, nil, row, "", true)
	if err != nil || body.Kind != PreviewText || strings.TrimSpace(body.Text) != "visible needle" {
		t.Fatalf("search projection: %+v %v", body, err)
	}
	if hits := slices.Collect(SearchTranscripts(cfg, rows, "hidden", opts)); len(hits) != 0 {
		t.Fatalf("metadata leaked into visible transcript: %+v", hits)
	}
}
