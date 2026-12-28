package skill

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func sandbox(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PATH", t.TempDir())
	return home
}

func run(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	if got := Run(args, &out, &stderr); got != wantCode {
		t.Fatalf("skill %v: exit %d; want %d; stdout=%s stderr=%s", args, got, wantCode, &out, &stderr)
	}
	return out.String()
}

func rows(t *testing.T, code int, args ...string) map[string]string {
	t.Helper()
	text := run(t, code, append(args, "--json")...)
	var results []result
	if err := json.Unmarshal([]byte(text), &results); err != nil {
		t.Fatalf("invalid report %q: %v", text, err)
	}
	m := map[string]string{}
	for _, r := range results {
		m[r.Path] = r.Status
	}
	return m
}

func TestLifecycle(t *testing.T) {
	home := sandbox(t)
	shared := filepath.Join(home, ".agents", "skills", "ax", "SKILL.md")
	if r := rows(t, 0, "setup", "--dry-run"); len(r) != 3 || r[shared] != "would-install" || r[filepath.Join(home, ".claude", "skills", "ax", "SKILL.md")] != "not-detected" {
		t.Fatal(r)
	}
	if r := rows(t, 0, "status"); r[shared] != "missing" {
		t.Fatal(r)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("dry run/status created files: %v, %v", entries, err)
	}
	if r := rows(t, 0, "setup"); r[shared] != "installed" {
		t.Fatal(r)
	}
	profile := filepath.Join(home, "work profile")
	t.Setenv("CLAUDE_CONFIG_DIR", profile)
	agy := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agy, 0700); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(profile, "skills", "ax", "SKILL.md")
	agySkill := filepath.Join(agy, "skills", "ax", "SKILL.md")
	if r := rows(t, 0, "setup"); r[shared] != "current" || r[claude] != "installed" || r[agySkill] != "installed" {
		t.Fatal(r)
	}
	for _, cmd := range []string{"setup", "status"} {
		for p, state := range rows(t, 0, cmd) {
			b, err := os.ReadFile(p)
			if err != nil || string(b) != stub || state != "current" {
				t.Fatalf("%s: %s %v", p, state, err)
			}
		}
	}
	for _, s := range rows(t, 0, "remove", "--dry-run") {
		if s != "would-remove" {
			t.Fatal(s)
		}
	}
	for _, s := range rows(t, 0, "remove") {
		if s != "removed" {
			t.Fatal(s)
		}
	}
	for path, s := range rows(t, 0, "remove") {
		if _, err := os.Lstat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) || s != "missing" {
			t.Fatalf("%s: state %s, stat %v", path, s, err)
		}
	}
}

func TestPreviousStubUpgrade(t *testing.T) {
	home := sandbox(t)
	path := filepath.Join(home, ".agents", "skills", "ax", "SKILL.md")
	run(t, 0, "setup")
	for _, old := range []string{previousStub, preQueryStub, preQueryUpperStub(), preLocationStub, preClientStub, "!" + previousStub[1:], "!" + preQueryStub[1:], "!" + preLocationStub[1:], "!" + preClientStub[1:]} {
		if err := os.WriteFile(path, []byte(old), 0600); err != nil {
			t.Fatal(err)
		}
		if old == previousStub || old == preQueryStub || old == preQueryUpperStub() || old == preLocationStub || old == preClientStub {
			if rows(t, 0, "status")[path] != "outdated" || rows(t, 0, "setup", "--dry-run")[path] != "would-update" {
				t.Fatal("previous stub not recognized")
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != old {
				t.Fatalf("preview changed the file: %v", err)
			}
			if rows(t, 0, "setup")[path] != "updated" || rows(t, 0, "status")[path] != "current" {
				t.Fatal("upgrade failed")
			}
		} else {
			for _, cmd := range []string{"setup", "remove"} {
				if rows(t, 1, cmd)[path] != "conflict" {
					t.Fatal("accepted a modified previous stub")
				}
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != old {
				t.Fatalf("edited stub lost: %v", err)
			}
		}
	}
}

func TestDetectionViaPATH(t *testing.T) {
	sandbox(t)
	exe := "claude"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("PATH"), exe), []byte("not executed"), 0700); err != nil {
		t.Fatal(err)
	}
	r := rows(t, 0, "setup", "--dry-run")
	if r[filepath.Join(os.Getenv("HOME"), ".claude", "skills", "ax", "SKILL.md")] != "would-install" {
		t.Fatal(r)
	}
}

func TestForeignAndEditedSkillsSurvive(t *testing.T) {
	for _, kind := range []string{"edited", "foreign directory", "symlink directory", "symlink file"} {
		t.Run(kind, func(t *testing.T) {
			home := sandbox(t)
			root := filepath.Join(home, ".agents", "skills")
			dir := filepath.Join(root, "ax")
			path := filepath.Join(dir, "SKILL.md")
			external := t.TempDir()
			for _, p := range []string{root, external} {
				if err := os.MkdirAll(p, 0700); err != nil {
					t.Fatal(err)
				}
			}
			externalFile := filepath.Join(external, "SKILL.md")
			if err := os.WriteFile(externalFile, []byte(stub), 0600); err != nil {
				t.Fatal(err)
			}
			if kind == "symlink directory" {
				if err := os.Symlink(external, dir); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			} else if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			edited := "!" + stub[1:] // Same marker and length; different bytes.
			switch kind {
			case "symlink file":
				if err := os.Symlink(externalFile, path); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			case "edited":
				if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, cmd := range []string{"status", "setup", "remove"} {
				code := 1
				if cmd == "status" {
					code = 0
				}
				if r := rows(t, code, cmd); r[path] != "conflict" {
					t.Fatal(r)
				}
			}
			if b, err := os.ReadFile(externalFile); err != nil || string(b) != stub {
				t.Fatalf("external file changed: %v", err)
			}
			if kind == "edited" {
				if b, err := os.ReadFile(path); err != nil || string(b) != edited {
					t.Fatalf("edited file changed: %v", err)
				}
			}
		})
	}
}

func TestRemovalLeavesSiblingFiles(t *testing.T) {
	home := sandbox(t)
	run(t, 0, "setup")
	keep := filepath.Join(home, ".agents", "skills", "ax", "notes.md")
	if err := os.WriteFile(keep, []byte("mine"), 0600); err != nil {
		t.Fatal(err)
	}
	run(t, 0, "remove")
	if b, err := os.ReadFile(keep); err != nil || string(b) != "mine" {
		t.Fatalf("lost sibling: %v", err)
	}
}

func TestEmbeddedGuideCoversLiveTerminalHandoff(t *testing.T) {
	sandbox(t)
	guide := run(t, 0, "show")
	for _, command := range []string{
		"ax preview PANE_ID",
		"ax agy -i",
		"--prompt-interactive",
		"ax read ID --since N",
		"ax read ID --follow --from-now --active",
		"integrations/zsh/ax.zsh",
		"reachable parents within the invoking client",
		"always stays inline",
		"separate from the\n  Client shortcut",
		"positioned TUIs stay left-aligned",
	} {
		if !strings.Contains(guide, command) {
			t.Errorf("ax skill show missing %q", command)
		}
	}
	if strings.Contains(guide, "Shell `ax pick` stays inline") {
		t.Errorf("ax skill show still claims direct shell ax pick always stays inline")
	}
}

func TestEmbeddedGuideCoversCoordination(t *testing.T) {
	sandbox(t)
	guide := run(t, 0, "show")
	for _, fragment := range []string{
		`ax list --federated --json`, `.state == "live"`, `.subagent | not`, `test("(^|/)(pane|proc)-") | not`,
		`any(.labels[]?; test("^ax[.]parent=.+")) | not`, `Session: not linked`, `one writer per checkout`, `commit or changed files`,
		`ax current --json`, `.source == "origin"`, `ax new --detach --parent`, `ax.parent=ID`,
		`ax read ID --since N |`, `.turns[]?`, `.role == "user"`, `.role == "assistant"`, `user-turn echo`,
		`ax mcp [--read-only]`, `batch:write`, `remote:write`, `ON '<host>'`, `axqlr1.`,
		`session_locations`, `session_activity`, `location_occupancy`, `host_summary`,
		`kind = 'concrete'`, `QUALIFY ROW_NUMBER() OVER (PARTITION BY m.session_id ORDER BY m.timestamp DESC NULLS LAST, m.seq DESC) = 1`,
		`GROUP BY harness`, `Prefer Location`,
		`Programmable TUI picker controls & named views`, `[[picker.state]]`, `[[picker.filter]]`, `[[picker.group]]`, `[[picker.panes]]`, `[[picker.view]]`, `default_view`,
		`Filters`, `AXQL views`, `AXQL View Controls`, `hosts_overview`, `picker-local and local-only`, `process basename only`, `never auto-run on startup`,
		`one explicit peer`, `Client scope`,
	} {
		if !strings.Contains(guide, fragment) {
			t.Errorf("ax skill show missing %q", fragment)
		}
	}
	for _, legacy := range []string{
		`WHERE live AND is_target`,
		`SELECT key, last_user_timestamp`,
		`last_sender_session_id`,
		`Preferred Target`,
		`visible Target`,
	} {
		if strings.Contains(guide, legacy) {
			t.Errorf("ax skill show still contains legacy fragment %q", legacy)
		}
	}
}

func TestNoWritesOnBadArguments(t *testing.T) {
	home := sandbox(t)
	for _, args := range [][]string{{"oops"}, {"setup", "extra"}, {"setup", "--force"}, {"status", "--dry-run"}, {"show", "--json"}} {
		run(t, 2, args...)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "relative")
	run(t, 1, "setup")
	if got := run(t, 0, "show"); got != guide || !strings.Contains(got, "ax send ID --stdin") {
		t.Fatal("show did not print the embedded guide independently of discovery")
	}
	if e, err := os.ReadDir(home); err != nil || len(e) != 0 {
		t.Fatalf("unexpected files in home: %v %v", e, err)
	}
}
