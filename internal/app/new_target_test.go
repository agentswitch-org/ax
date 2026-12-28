package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/view"
)

type targetDialog struct {
	finder.Finder
	t          *testing.T
	steps      []string
	dir        string
	childLabel string
}

func (f *targetDialog) step() string {
	f.t.Helper()
	if len(f.steps) == 0 {
		f.t.Fatal("unexpected dialog")
	}
	s := f.steps[0]
	f.steps = f.steps[1:]
	return s
}
func (f *targetDialog) Choose(_, heading string, items, _ []string) (string, string, error) {
	f.t.Helper()
	step := f.step()
	want, response, _ := strings.Cut(step, "|")
	if !strings.Contains(want, " / ") {
		want = "Orchard / " + want
	}
	if heading != "New session in "+want {
		f.t.Fatalf("wrong heading: %q", heading)
	}
	if response == "cancel" {
		return "", "", context.Canceled
	}
	if !slices.Contains(items, response) {
		f.t.Fatalf("missing %q in %v", response, items)
	}
	actions := 0
	for _, row := range items {
		if row == finder.NewTargetLabel {
			actions++
		}
		if strings.HasPrefix(row, "+ New ") {
			f.t.Fatal("extra creation action", row)
		}
	}
	if items[0] == finder.NewTargetLabel || (want == "Orchard / seed" && actions != 1) {
		f.t.Fatal("expected one New Location after the regular choices", items)
	}
	return response, "", nil
}
func (f *targetDialog) PromptPath(label, prefix string) (string, error) {
	f.t.Helper()
	r := f.step()
	expect := "Orchard / "
	if first, value, ok := strings.Cut(r, "|"); ok {
		expect, r = first, value
	}
	child := f.childLabel
	if child == "" {
		child = "tab"
	}
	if prefix != expect || (label != child+" name" && label != "space name" && label != "space name (Enter for Orchard)") || (prefix == "❯ ") != strings.HasPrefix(label, "space name") {
		f.t.Fatal(label, prefix, expect)
	}
	if r == "cancel" {
		return "", context.Canceled
	}
	return r, nil
}
func (f *targetDialog) ChooseDir(string, string, func(string) []string, []string) (string, string, error) {
	if f.step() == "cancel" {
		return "", "", context.Canceled
	}
	return f.dir, "", nil
}

type targetLaunch struct {
	recordingWindowMux
	splits, parents []mux.Location
	launches        []mux.AgentPlacement
	err             error
}

func (m *targetLaunch) NewPane(dst mux.Location, cmd string) error {
	m.splits = append(m.splits, dst)
	return m.err
}
func (m *targetLaunch) LaunchInParent(dst mux.Location, p mux.AgentPlacement) error {
	m.parents = append(m.parents, dst)
	m.launches = append(m.launches, p)
	return m.err
}
func (m *targetLaunch) FocusLocation(mux.Location) (string, error) { panic("unexpected focus") }

func TestNewTargetNeverGuessesBetweenSpacesWithTheSameName(t *testing.T) {
	one := mux.Location{Instance: "mx", SessionID: "one", Session: "Design"}
	two := one
	two.SessionID = "two"
	d := sessionDestination{owners: []mux.Location{one, two}}
	if _, err := d.resolveOwner("Design"); err == nil {
		t.Fatal("ambiguous space name accepted")
	}
	d.Location = two
	d.WindowID = "existing-tab"
	if loc, err := d.resolveOwner("Design"); err != nil || loc != two {
		t.Fatalf("lost explicitly selected space: %+v, %v", loc, err)
	}
}

func TestRexDestinationDoesNotResolveLabelsAcrossMuxes(t *testing.T) {
	other := mux.Location{Instance: "tmux::socket", SessionID: "$1", Session: "work"}
	d := sessionDestination{Location: mux.Location{Instance: "rex::rex:server"}, owners: []mux.Location{other}}
	dst, err := d.resolveOwner("work")
	if err != nil || dst.Instance != d.Instance || dst.SessionID != "" || dst.Session != "work" {
		t.Fatalf("new Rex parent routed to another mux: %+v, %v", dst, err)
	}
}

func TestSessionTargetDialogDefersNamedLaunch(t *testing.T) {
	const action = "seed|New Location"
	for _, tc := range []struct {
		name  string
		multi bool
		steps []string
		mode  string
	}{
		{"current", false, []string{"seed|fixture"}, "split"},
		{"selected space", false, []string{"review", "review|fixture", "dir"}, "launch"},
		{"selected space canceled", false, []string{"cancel"}, "cancel"},
		{"whole path", false, []string{action, "❯ |Design", "Design / |review", "Design / review|fixture", "dir"}, "pair"},
		{"whole path shell", false, []string{action, "❯ |Design", "Design / |review", "Design / review|Shell"}, "shell"},
		{"cancel first component", false, []string{action, "❯ |cancel"}, "cancel"},
		{"cancel second component", false, []string{action, "❯ |Design", "Design / |cancel"}, "cancel"},
		{"cancel full path", false, []string{action, "❯ |Design", "Design / |review", "Design / review|cancel"}, "cancel"},
		{"named sibling", false, []string{action, "❯ |Orchard", "review", "review|fixture", "dir"}, "launch"},
		{"use other existing space", false, []string{action, "❯ |Hub", "Hub / |review", "Hub / review|fixture", "dir"}, "other"},
		{"aggregate form", false, []string{"❯ |Hub", "Hub / |review", "Hub / review|fixture", "dir"}, "aggregate"},
		{"name canceled", false, []string{action, "❯ |", "cancel"}, "cancel"},
		{"blank tab name", false, []string{action, "❯ |", "  "}, "cancel"},
		{"cancel before harness", false, []string{action, "❯ |", "review", "review|cancel"}, "cancel"},
		{"cancel before directory", false, []string{action, "❯ |", "review", "review|fixture", "cancel"}, "cancel"},
		{"change at host chooser", true, []string{action, "❯ |", "review", "review|local", "review|fixture", "dir"}, "launch"},
		{"change after host", true, []string{"seed|local", action, "❯ |", "review", "review|fixture", "dir"}, "launch"},
		{"stale parent", false, []string{action, "❯ |", "review", "review|fixture", "dir"}, "stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			writeAppCfg(t, "offline=true\nauto_stores=false\n[[harness]]\nname='fixture'\nlaunch_argv=['fixture-bin']\n")
			f := &targetDialog{t: t, steps: tc.steps, dir: t.TempDir()}
			m := &targetLaunch{}
			if tc.mode == "stale" {
				m.err = errors.New("parent disappeared")
			}
			a := App{find: f, mux: m, dirs: staticDirs{f.dir}}
			src := mux.Location{Instance: "instance", SessionID: "parent-id", Session: "Orchard", WindowID: "old", Window: "seed"}
			hosts := []view.HostStatus{{Name: "local", State: view.HostLocal}}
			if tc.multi {
				hosts = append(hosts, view.HostStatus{Name: "remote", State: view.HostOnline})
			}
			other := mux.Location{Instance: "instance", SessionID: "other-id", Session: "Hub"}
			choice := finder.Choice{NewLocation: src, Hosts: hosts, TargetOwners: []mux.Location{other}}
			if strings.HasPrefix(tc.name, "selected space") {
				choice.NewLocation.Window, choice.NewLocation.WindowID = "", ""
			}
			if tc.mode == "aggregate" {
				choice.NewLocation = mux.Location{}
				choice.NewTarget = true
			}
			err := a.newSession(config.Config{Mux: "herdr-app"}, choice)
			if len(f.steps) != 0 || len(m.opens) != 0 {
				t.Fatalf("steps left=%v unexpected fallback=%v", f.steps, m.opens)
			}
			switch tc.mode {
			case "cancel":
				if !errors.Is(err, context.Canceled) || len(m.parents)+len(m.splits) != 0 {
					t.Fatalf("canceled with side effects: %v %+v", err, m)
				}
			case "split":
				if err != nil || !slices.Equal(m.splits, []mux.Location{src}) || len(m.parents) != 0 {
					t.Fatalf("wrong split: %v %+v", err, m)
				}
			default:
				parent := src
				parent.Window, parent.WindowID = "", ""
				if tc.mode == "pair" || tc.mode == "shell" {
					parent = mux.Location{Session: "Design"}
				} else if tc.mode == "other" || tc.mode == "aggregate" {
					parent = other
				}
				if err != m.err || !slices.Equal(m.parents, []mux.Location{parent}) || len(m.splits) != 0 || len(m.launches) != 1 {
					t.Fatalf("wrong launch: %v %+v", err, m)
				}
				p := m.launches[0]
				if !p.ExactTitle || p.Title != "review" || (tc.mode == "shell" && p.Command != "") || (tc.mode != "shell" && (p.Dir != f.dir || !strings.Contains(p.Command, "fixture-bin"))) {
					t.Fatal("bad launch", p)
				}
			}
		})
	}
}

type stubDirs []string

func (s stubDirs) Candidates() []string { return s }

func TestCandidateDirsPrefersHarnessThenWorkdir(t *testing.T) {
	root := t.TempDir()
	codexDir := filepath.Join(root, "projects")
	piDir := filepath.Join(root, "general-research")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexFile := filepath.Join(root, "codex-1.jsonl")
	if err := os.WriteFile(codexFile, []byte(`{"type":"session_meta","payload":{"id":"codex-1","cwd":"`+filepath.ToSlash(codexDir)+`"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Harnesses: []config.Harness{
			{Name: "codex", Format: "codex", Glob: []string{codexFile}},
			{Name: "pi", Format: "pi", Glob: []string{filepath.Join(root, "pi-*.jsonl")}},
		},
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	a := App{dirs: stubDirs{piDir}}

	// When picking for codex, codex's own recent directory comes first.
	codexCands := a.candidateDirs(cfg, "codex")
	if len(codexCands) == 0 || codexCands[0] != filepath.ToSlash(codexDir) {
		t.Fatalf("codex candidateDirs = %v, want %q first", codexCands, filepath.ToSlash(codexDir))
	}

	// When picking for pi with no prior pi sessions, wd/$HOME comes before codex's dir.
	piCands := a.candidateDirs(cfg, "pi")
	if len(piCands) == 0 || piCands[0] != wd {
		t.Fatalf("pi candidateDirs = %v, want current wd %q first (not codex dir)", piCands, wd)
	}
	if slices.Index(piCands, wd) >= slices.Index(piCands, filepath.ToSlash(codexDir)) {
		t.Fatalf("pi candidateDirs put codex dir ahead of wd: %v", piCands)
	}
}
