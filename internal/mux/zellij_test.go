//go:build unix

package mux

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestZellijSessionOperations(t *testing.T) {
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	dir := t.TempDir()
	log := filepath.Join(dir, "commands")
	layout := filepath.Join(dir, "layout.kdl")
	if err := os.WriteFile(layout, []byte(sampleLayout), 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_ZELLIJ_LOG"
printf '\n' >> "$AX_ZELLIJ_LOG"
case "$2" in
  dump-layout) cat "$AX_ZELLIJ_LAYOUT" ;;
  go-to-tab-name) exit "${AX_ZELLIJ_FOCUS_EXIT:-0}" ;;
  dump-screen) printf 'old\nrecent\nlatest\n' > "$4" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "zellij"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AX_ZELLIJ_LOG", log)
	t.Setenv("AX_ZELLIJ_LAYOUT", layout)
	z := zellij{}
	for _, tc := range []struct {
		name string
		run  func(string) error
		want string
	}{
		{"send", func(id string) error { return z.Send(id, "-literal ; $(false)", true) }, "<action><write-chars><--><-literal ; $(false)>\n<action><write><13>\n"},
		{"interrupt", z.Interrupt, "<action><write><3>\n"},
		{"close", z.CloseWindow, "<action><close-tab>\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, id := range []string{"abc-123", "missing"} {
				for _, code := range []string{"0", "7"} {
					t.Setenv("AX_ZELLIJ_FOCUS_EXIT", code)
					if err := os.WriteFile(log, nil, 0600); err != nil {
						t.Fatal(err)
					}
					err := tc.run(id)
					ok := id == "abc-123" && code == "0"
					if (err == nil) != ok {
						t.Fatalf("%s focus exit %s: %v", id, code, err)
					}
					want := "<action><dump-layout>\n"
					if id == "abc-123" {
						want += "<action><go-to-tab-name><claude·proj>\n"
					}
					if ok {
						want += tc.want
					}
					if got, err := os.ReadFile(log); err != nil || string(got) != want {
						t.Fatalf("commands = %q, %v; want %q", got, err, want)
					}
				}
			}
		})
	}
	t.Setenv("AX_ZELLIJ_FOCUS_EXIT", "0")
	if got := z.PaneTail("abc-123", 2); got != "recent\nlatest" {
		t.Fatalf("pane tail = %q", got)
	}
	t.Setenv("AX_ZELLIJ_FOCUS_EXIT", "7")
	if got := z.PaneTail("abc-123", 2); strings.TrimSpace(got) != "" {
		t.Fatalf("failed focus returned another pane's text: %q", got)
	}
}

func TestOpenTabArgs(t *testing.T) {
	got := openTabArgs("my title", "/proj")
	want := []string{"action", "new-tab", "--name", "my title", "--cwd", "/proj"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("openTabArgs = %v, want %v", got, want)
	}
	if got := openTabArgs("t", ""); reflect.DeepEqual(got, []string{"action", "new-tab", "--name", "t", "--cwd", ""}) {
		t.Errorf("openTabArgs must omit an empty --cwd, got %v", got)
	}
}

func TestRunPaneArgs(t *testing.T) {
	got := runPaneArgs("sid-1", "/proj", "claude --resume sid-1")
	want := []string{"run", "--in-place", "--close-on-exit", "--name", "sid-1", "--cwd", "/proj", "--", "sh", "-c", "claude --resume sid-1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("runPaneArgs = %v, want %v", got, want)
	}
}

func TestActionArgBuilders(t *testing.T) {
	if got, want := focusArgs("tab1"), []string{"action", "go-to-tab-name", "tab1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("focusArgs = %v, want %v", got, want)
	}
	if got, want := writeCharsArgs("-hi"), []string{"action", "write-chars", "--", "-hi"}; !reflect.DeepEqual(got, want) {
		t.Errorf("writeCharsArgs = %v, want %v", got, want)
	}
	if got, want := writeBytesArgs("3"), []string{"action", "write", "3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("writeBytesArgs = %v, want %v", got, want)
	}

	if got, want := dumpScreenArgs("/tmp/x"), []string{"action", "dump-screen", "--path", "/tmp/x"}; !reflect.DeepEqual(got, want) {
		t.Errorf("dumpScreenArgs = %v, want %v", got, want)
	}

}

func TestTailLines(t *testing.T) {
	if got := tailLines("a\nb\nc\nd\n", 2); got != "c\nd" {
		t.Errorf("tailLines = %q, want %q", got, "c\nd")
	}
	if got := tailLines("a\nb", 5); got != "a\nb" {
		t.Errorf("tailLines fewer-than-n = %q", got)
	}
}

const sampleLayout = `layout {
    tab name="claude·proj" focus=true {
        pane command="sh" name="abc-123" cwd="/home/x/proj" {
            args "-c" "claude --resume abc-123 --model opus"
        }
    }
    tab name="scratch" {
        pane
    }
}`

func TestParseLayout(t *testing.T) {
	panes := parseLayout(sampleLayout, "sess")
	if len(panes) != 2 {
		t.Fatalf("got %d panes, want 2", len(panes))
	}
	p := panes[0]
	if p.Tag != "abc-123" {
		t.Errorf("Tag = %q, want abc-123", p.Tag)
	}
	if p.Window != "claude·proj" {
		t.Errorf("Window = %q, want the tab name", p.Window)
	}
	if p.Cwd != "/home/x/proj" {
		t.Errorf("Cwd = %q", p.Cwd)
	}
	if p.Locator != "sess:claude·proj.0" {
		t.Errorf("Locator = %q, want sess:claude·proj.0", p.Locator)
	}
	if want := "'sh' '-c' 'claude --resume abc-123 --model opus'"; p.Start != want {
		t.Errorf("Start = %q, want %q", p.Start, want)
	}
	if id := sessionIDFromCmd(p.Start, config.Default().HarnessNames()); id != "abc-123" {
		t.Errorf("sessionIDFromCmd(Start) = %q, want abc-123", id)
	}
}

func TestParseLayoutCorrelation(t *testing.T) {
	panes := parseLayout(sampleLayout, "sess")
	var byTag, byCmd string
	for _, p := range panes {
		if p.Tag == "abc-123" {
			byTag = p.Window
		}
		if sessionIDFromCmd(p.Start, config.Default().HarnessNames()) == "abc-123" {
			byCmd = p.Window
		}
	}
	if byTag != "claude·proj" || byCmd != "claude·proj" {
		t.Errorf("correlation failed: byTag=%q byCmd=%q", byTag, byCmd)
	}
}

func TestParseLayoutKeepsQuotedTranscriptArgument(t *testing.T) {
	const id = "11111111-2222-4333-8444-555555555555"
	panes := parseLayout(`layout {
    tab name="project \"one\"" {
        pane command="pi" cwd="/project with spaces" {
            args "--session" "/sessions/project \"one\"/2026-12-09_`+id+`.jsonl"
        }
    }
}`, "fixture")
	if len(panes) != 1 || panes[0].Window != `project "one"` || panes[0].Cwd != "/project with spaces" {
		t.Fatalf("quoted layout = %+v", panes)
	}
	if got := sessionIDFromCmd(panes[0].Start, config.Default().HarnessNames()); got != id {
		t.Fatalf("quoted transcript identity = %q, source %q", got, panes[0].Start)
	}
}
