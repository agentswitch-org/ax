//go:build unix

package queryfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveNativeKeepsInvokedName(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	data := filepath.Join(home, "data")
	shims := filepath.Join(data, "mise", "shims")
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("MISE_DATA_DIR", "")
	t.Setenv("PATH", bin)
	vim := nativeFixture(t, bin, "vim")
	mise := nativeFixture(t, bin, "mise")
	if err := os.MkdirAll(shims, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "nvim"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{filepath.Join(bin, "vi"): vim, filepath.Join(shims, "nvim"): mise} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if got, err := ResolveNative(filepath.Base(link)); err != nil || got != link {
			t.Errorf("got %q, %v; want link %q", got, err, link)
		}
	}
}
