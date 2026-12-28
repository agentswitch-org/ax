package queryfile

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func nativeFixture(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestResolveNativePath(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("GODEBUG", "execerrdot=0")
	t.Setenv("VISUAL", "custom --wait")
	t.Setenv("EDITOR", "different")
	first, second := filepath.Join(root, "first bin"), filepath.Join(root, "second")
	path := strings.Join([]string{"", ".", root, "relative", first, second}, string(os.PathListSeparator))
	t.Setenv("PATH", path)
	for _, name := range []string{"vi", "vim", "nvim", "nano"} {
		nativeFixture(t, root, name)
		nativeFixture(t, "relative", name)
		want := nativeFixture(t, first, name)
		nativeFixture(t, second, name)
		if got, err := ResolveNative(name); err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"", "NVIM", "vim ", "vi -u NONE", "nano;exit", "vi.exe", "./vi", filepath.Join(first, "vim"), "sh"} {
		if got, err := ResolveNative(name); err == nil || got != "" {
			t.Errorf("accepted %q as %q", name, got)
		}
	}
	if got := os.Getenv("PATH"); got != path {
		t.Fatalf("PATH changed to %q", got)
	}
}

func TestResolveNativeReducedPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MISE_DATA_DIR", "")
	t.Setenv("XDG_DATA_HOME", "")
	data := filepath.Join(home, ".local", "share")
	t.Setenv("LOCALAPPDATA", data)
	bin := filepath.Join(home, "system")
	t.Setenv("PATH", bin)
	vim := nativeFixture(t, bin, "vim")
	if runtime.GOOS == "windows" {
		t.Setenv("PATHEXT", ".CMD;.EXE")
		if err := os.WriteFile(filepath.Join(bin, "nvim.cmd"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shim := nativeFixture(t, filepath.Join(data, "mise", "shims"), "nvim")
	local := nativeFixture(t, filepath.Join(home, ".local", "bin"), "nano")
	for name, want := range map[string]string{"nvim": shim, "vim": vim, "nano": local} {
		if got, err := ResolveNative(name); err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, want)
		}
	}
	t.Setenv("PATH", "")
	mise := filepath.Join(home, "custom mise")
	t.Setenv("MISE_DATA_DIR", mise)
	custom := nativeFixture(t, filepath.Join(mise, "shims"), "nvim")
	if got, err := ResolveNative("nvim"); err != nil || got != custom {
		t.Fatalf("custom mise: got %q, %v; want %q", got, err, custom)
	}
}
