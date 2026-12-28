package queryfile

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestResolveQueryEditorPrecedenceAndNoShellInterpolation(t *testing.T) {
	for _, tc := range []struct {
		visual, editor string
		available      []string
		want           string
		args           []string
	}{
		{"nvim -u NONE", "vim", []string{"vim", "nvim"}, "nvim", []string{"-u", "NONE"}},
		{"", "vim -n", []string{"nvim", "vim"}, "vim", []string{"-n"}},
		{`"editor path" "literal $;"`, "", []string{"editor path"}, "editor path", []string{"literal $;"}},
		{"", "", []string{"nano", "vi", "vim", "nvim"}, "nvim", nil},
		{"", "", []string{"nano", "vi", "vim"}, "vim", nil},
		{"", "", []string{"nano", "vi"}, "vi", nil},
		{"", "", []string{"nano"}, "nano", nil},
		{"", "", nil, "", nil},
		{"missing", "vi", []string{"vi"}, "", nil},
	} {
		env := map[string]string{"VISUAL": tc.visual, "EDITOR": tc.editor}
		bin, args, err := resolveEditor(func(k string) string { return env[k] }, func(name string) (string, error) {
			if slices.Contains(tc.available, name) {
				return "bin/" + name, nil
			}
			return "", exec.ErrNotFound
		})
		if (err != nil) != (tc.want == "") || (err == nil && bin != "bin/"+tc.want) || !slices.Equal(args, tc.args) {
			t.Errorf("%+v: got (%q, %v, %v)", tc, bin, args, err)
		}
	}
	for _, bad := range []string{
		"nvim; touch pwn", "nvim && true", "nvim | cat", "$(which nvim)", "`which nvim`",
		"$HOME/bin/nvim", "FOO=1 nvim", "nvim > out", "nvim\nrm -rf /", "vim\x00-n",
	} {
		if _, _, err := resolveEditor(func(string) string { return bad }, func(name string) (string, error) { return name, nil }); err == nil {
			t.Errorf("accepted shell syntax %q", bad)
		}
	}
}

func TestEditPrivateCopy(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", "'"+strings.ReplaceAll(bin, "'", `'\''`)+"' -n 'two words'")
	const original = "SELECT '界';\nSELECT '$(echo nope)'"
	for _, tc := range []struct {
		name, text string
		wantErr    error
	}{
		{"unchanged", original, nil},
		{"limit", strings.Repeat("é", MaxBytes/2), nil},
		{"oversize", strings.Repeat("é", MaxBytes/2) + "x", ErrTooLarge},
		{"invalid", "a\xff", ErrInvalidQuery},
		{"NUL", "a\x00b", ErrInvalidQuery},
		{"directory", "", ErrUnsafePath},
		{"symlink", "", ErrUnsafePath},
		{"deleted", "", os.ErrNotExist},
		{"failure", "changed", exec.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dir string
			got, err := Edit(t.Context(), "worksheet", original, func(cmd *exec.Cmd) error {
				if len(cmd.Args) != 4 || cmd.Args[1] != "-n" || cmd.Args[2] != "two words" {
					t.Fatalf("editor args: %q", cmd.Args)
				}
				path := cmd.Args[3]
				dir = filepath.Dir(path)
				if !filepath.IsAbs(path) || filepath.Base(path) != "worksheet.axql" {
					t.Fatalf("editor path: %q", path)
				}
				if runtime.GOOS != "windows" {
					for p, mode := range map[string]os.FileMode{path: 0o600, dir: 0o700} {
						if info, err := os.Stat(p); err != nil || info.Mode().Perm() != mode {
							t.Fatalf("expected %o on %s: %v, %v", mode, p, info, err)
						}
					}
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != original {
					t.Fatalf("initial file: %q, %v", data, err)
				}
				if tc.name == "unchanged" {
					return nil
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				switch tc.name {
				case "deleted":
					return nil
				case "directory":
					return os.Mkdir(path, 0o700)
				case "symlink":
					if err := os.Symlink(bin, path); err != nil {
						t.Skipf("cannot create symlink: %v", err)
					}
					return nil
				}
				if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.name == "failure" {
					return exec.ErrNotFound
				}
				return nil
			})
			if !errors.Is(err, tc.wantErr) || (err == nil && got != tc.text) {
				t.Fatalf("edited %q, err %v", got, err)
			}
			if _, err := os.Stat(dir); dir == "" || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("temporary directory not cleaned up: %q, %v", dir, err)
			}
		})
	}
}
