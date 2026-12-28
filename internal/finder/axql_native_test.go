package finder

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLEditorFallback(t *testing.T) {
	p := newAXQLFixture(t, nil, nil).picker
	openInlineAXQL(p, "SELECT 1")
	p.sc.tty = p.sc.out
	defer p.closeAXQLEditor()
	for _, name := range []string{"auto", "nvim", "vi", "nano"} {
		p.Config.AXQL.Editor = name
		p.startResolvedWorksheet(func(string) (string, error) { return "", errors.New("private lookup details") })
		frame := view.StripANSI(strings.Join(p.renderAXQLEditorPane(40, 6), "\n"))
		if !strings.Contains(frame, "builtin") || !strings.Contains(frame, "not found") && !strings.Contains(frame, "No editor found") || strings.Contains(frame, "private lookup") {
			t.Fatalf("missing %s: %s", name, frame)
		}
	}
	p.handle(ev{t: evRune, r: '2'})
	if !strings.Contains(view.StripANSI(p.renderAXQLHeading(17, "")), "builtin") || p.axql.ed.text != "SELECT 12" {
		t.Fatal("fallback lost editor label or draft")
	}
	if err := checkNvimVersion(0, 9); err == nil || !strings.Contains(err.Error(), "0.10+") {
		t.Fatal("missing actionable version diagnostic")
	}
}

func TestAXQLNvimStartup(t *testing.T) {
	for _, tc := range []struct{ name, init, diagnostic string }{
		{"recoverable", `vim.cmd('silent! NoSuchPrivateProbe')`, "init warning"},
		{"init error", `error('PrivateProbe')`, "init warning"},
		{"failed", `vim.api.nvim_create_autocmd('FileType', {pattern='axql', callback=function() vim.bo.modifiable=false end})`, "worksheet init failed"},
		{"timeout", `vim.wait(30000)`, "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newNvimTestPicker(t, nil)
			path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "nvim", "init.lua")
			if err := os.WriteFile(path, []byte("vim.g.ax_test_mapping='zz'\n"+tc.init), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.name == "timeout" {
				n, err := newNvimWorksheet("nvim", axqlDraftState{}, 50, 6, 300*time.Millisecond)
				if n != nil {
					n.close()
				}
				if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
					t.Fatalf("timeout: %v", err)
				}
				return
			}
			p.sc.tty = p.sc.out
			p.Config.AXQL.Editor = "auto"
			openInlineAXQL(p, "")
			defer p.closeAXQLEditor()
			frame := view.StripANSI(strings.Join(p.renderAXQLEditorPane(70, 9), "\n"))
			if !strings.Contains(frame, tc.diagnostic) || strings.Contains(frame, "PrivateProbe") {
				t.Fatalf("unexpected init diagnostic: %s", frame)
			}
			if tc.name == "failed" {
				if p.axql.nvim != nil || !strings.Contains(frame, "builtin") {
					t.Fatal("failed init did not restore built-in editor")
				}
				return
			}
			if p.axql.nvim == nil {
				t.Fatal("plugin probe disabled usable Neovim")
			}
			p.handle(ev{t: evEsc})
			p.handle(ev{t: evRune, r: ':'})
			waitNvimFrame(t, p.axql.nvim, ":")
			if !strings.Contains(view.StripANSI(p.renderAXQLHeading(18, "")), "Neovim") {
				t.Fatal("compact heading lost Neovim after Esc :")
			}
		})
	}
}
