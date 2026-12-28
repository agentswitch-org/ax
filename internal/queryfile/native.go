package queryfile

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// ResolveNative finds only the requested worksheet editor. VISUAL and EDITOR
// belong to Edit, which also supports literal arguments and other executables.
func ResolveNative(name string) (string, error) {
	switch name {
	case "vi", "vim", "nvim", "nano":
	default:
		return "", fmt.Errorf("unsupported native editor %q: choose vi, vim, nvim or nano", name)
	}
	if path := findNative(name, filepath.SplitList(os.Getenv("PATH"))); path != "" {
		return path, nil
	}
	if path := findNative(name, nativeFallbackDirs()); path != "" {
		return path, nil
	}
	return "", fmt.Errorf("native editor %q: %w; install %s or add its directory to PATH", name, exec.ErrNotFound, name)
}

func findNative(name string, dirs []string) string {
	if runtime.GOOS == "windows" {
		name += ".exe" // Never dispatch batch scripts via PATHEXT.
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if runtime.GOOS != "windows" {
			if _, err := exec.LookPath(path); err != nil {
				continue
			}
		}
		// A popup can inherit the project's directory, even as an absolute
		// PATH entry. Compare directory identities without dereferencing the
		// returned path: vi and mise shims dispatch on the invoked name.
		cwd, err := os.Stat(".")
		parent, dirErr := os.Stat(dir)
		if err == nil && dirErr == nil && !os.SameFile(cwd, parent) {
			return path
		}
	}
	return ""
}

// GUI launches need not inherit a login shell's PATH. Only consider fixed
// install locations, never shell startup files or a guessed version of a tool.
func nativeFallbackDirs() []string {
	home, _ := os.UserHomeDir()
	data := cmp.Or(os.Getenv("XDG_DATA_HOME"), filepath.Join(home, ".local", "share"))
	if runtime.GOOS == "windows" {
		data = os.Getenv("LOCALAPPDATA")
	}
	mise := cmp.Or(os.Getenv("MISE_DATA_DIR"), filepath.Join(data, "mise"))
	dirs := []string{filepath.Join(mise, "shims"), filepath.Join(home, ".local", "bin"), filepath.Join(home, "bin")}
	switch runtime.GOOS {
	case "windows":
		return append(dirs, filepath.Join(home, "scoop", "shims"), filepath.Join(os.Getenv("ProgramFiles"), "Neovim", "bin"))
	case "darwin":
		dirs = append(dirs, "/opt/homebrew/bin")
	case "linux":
		dirs = append(dirs, "/home/linuxbrew/.linuxbrew/bin", "/snap/bin")
	}
	return append(dirs, "/usr/local/bin", "/usr/bin", "/bin")
}
