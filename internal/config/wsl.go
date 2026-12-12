package config

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

var (
	inWSL               = sync.OnceValue(detectWSL)
	wslMountRoot        = sync.OnceValue(readWSLMountRoot)
	windowsHomesFromWSL = sync.OnceValue(func() []string { return enumWindowsHomes(wslMountRoot()) })
	wslHomesFromWindows = sync.OnceValue(enumWSLHomes)
	enumWindowsHomes    = windowsHomesUnder
	listWSLDistros      = func() ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "wsl.exe", "--list", "--running", "--quiet").Output()
	}
)

func InWSL() bool { return inWSL() }

func detectWSL() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" || os.Getenv("WSL_INTEROP") != "" {
		return true
	}
	for _, p := range []string{"/proc/sys/kernel/osrelease", "/proc/version"} {
		if b, err := os.ReadFile(p); err == nil {
			l := strings.ToLower(string(b))
			if strings.Contains(l, "microsoft") || strings.Contains(l, "wsl") {
				return true
			}
		}
	}
	return false
}

func readWSLMountRoot() string {
	f, err := os.Open("/etc/wsl.conf")
	if err != nil {
		return "/mnt/"
	}
	defer f.Close()
	return parseWSLMountRoot(f)
}

func parseWSLMountRoot(r io.Reader) string {
	root, section := "/mnt/", ""
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		quote := rune(0)
		for i, char := range line {
			if char == '\'' || char == '"' {
				if quote == char {
					quote = 0
				} else if quote == 0 {
					quote = char
				}
			}
			if quote == 0 && (char == '#' || char == ';') {
				line = strings.TrimSpace(line[:i])
				break
			}
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || section != "automount" || !strings.EqualFold(strings.TrimSpace(key), "root") {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		if strings.HasPrefix(value, "/") {
			root = value
		}
	}
	return strings.TrimRight(root, "/") + "/"
}

func windowsHomesUnder(root string) []string {
	var homes []string
	drives, _ := filepath.Glob(root + "*")
	for _, d := range drives {
		users := filepath.Join(d, "Users")
		if fi, err := os.Stat(users); err != nil || !fi.IsDir() {
			continue
		}
		ents, _ := os.ReadDir(users)
		for _, e := range ents {
			switch strings.ToLower(e.Name()) {
			case "public", "default", "default user", "all users":
				continue
			}
			home := filepath.Join(users, e.Name())
			if info, err := os.Stat(home); err == nil && info.IsDir() {
				homes = append(homes, home)
			}
		}
	}
	return homes
}

func enumWSLHomes() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	out, err := listWSLDistros()
	if err != nil {
		return nil
	}
	var homes []string
	for _, distro := range parseWSLList(out) {
		root := `\\wsl.localhost\` + distro
		if _, err := os.Stat(root); err != nil {
			root = `\\wsl$\` + distro
		}
		homes = append(homes, wslHomesUnder(root)...)
	}
	return homes
}

func wslHomesUnder(root string) []string {
	var homes []string
	usersRoot := filepath.Join(root, "home")
	entries, _ := os.ReadDir(usersRoot)
	for _, entry := range entries {
		if entry.IsDir() {
			homes = append(homes, filepath.Join(usersRoot, entry.Name()))
		}
	}

	rootHome := filepath.Join(root, "root")
	if info, err := os.Stat(rootHome); err == nil && info.IsDir() {
		homes = append(homes, rootHome)
	}
	return homes
}

func parseWSLList(raw []byte) []string {
	text := string(raw)
	if bytes.HasPrefix(raw, []byte{0xff, 0xfe}) || bytes.HasPrefix(raw, []byte{0xfe, 0xff}) || bytes.IndexByte(raw, 0) >= 0 {
		var order binary.ByteOrder = binary.LittleEndian
		if bytes.HasPrefix(raw, []byte{0xfe, 0xff}) {
			order = binary.BigEndian
		}
		units := make([]uint16, 0, len(raw)/2)
		for i := 0; i+1 < len(raw); i += 2 {
			units = append(units, order.Uint16(raw[i:i+2]))
		}
		text = string(utf16.Decode(units))
	}
	text = strings.TrimPrefix(text, "\ufeff")
	var names []string
	for _, line := range strings.Split(text, "\n") {
		if n := strings.TrimSpace(line); n != "" {
			names = append(names, n)
		}
	}
	return names
}

func winToUnixWSL(p, root string) string {
	p = strings.TrimSpace(p)
	if root == "" {
		root = "/mnt/"
	}
	if len(p) >= 2 && p[1] == ':' && isDriveLetter(p[0]) {
		drive := strings.ToLower(p[:1])
		rest := strings.ReplaceAll(p[2:], `\`, "/")
		if !strings.HasPrefix(rest, "/") {
			rest = "/" + rest
		}
		return root + drive + rest
	}
	return p
}

func isDriveLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
