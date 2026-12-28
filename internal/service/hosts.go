package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/wire"
)

const remoteProbeTimeout = 4 * time.Second

// HostCheckResult reports whether a local or configured remote host is
// reachable and what harnesses, home directory, and recent directories it has.
type HostCheckResult struct {
	Host                  string              `json:"host"`
	NodeID                string              `json:"node_id,omitempty"`
	Local                 bool                `json:"local"`
	Online                bool                `json:"online"`
	LatencyMS             int64               `json:"latency_ms,omitempty"`
	OS                    string              `json:"os,omitempty"`
	Shell                 string              `json:"shell,omitempty"`
	Home                  string              `json:"home,omitempty"`
	Harnesses             []string            `json:"harnesses,omitempty"`
	RecentDirs            []string            `json:"recent_dirs,omitempty"`
	RecentDirsByHarness   map[string][]string `json:"recent_dirs_by_harness,omitempty"`
	RecentModelsByHarness map[string][]string `json:"recent_models_by_harness,omitempty"`
	Error                 string              `json:"error,omitempty"`
}

// HostDirsResult lists browsable directories on a verified local or remote host.
type HostDirsResult struct {
	Host       string   `json:"host"`
	Local      bool     `json:"local"`
	Online     bool     `json:"online"`
	Home       string   `json:"home,omitempty"`
	Prefix     string   `json:"prefix,omitempty"`
	Exists     bool     `json:"exists"`
	Dirs       []string `json:"dirs"`
	RecentDirs []string `json:"recent_dirs,omitempty"`
	Error      string   `json:"error,omitempty"`
}

type remoteCmd struct {
	bin  string
	args []string
}

func (c remoteCmd) argv() []string {
	return append([]string{c.bin}, c.args...)
}

// Overridable in tests so remote transport probes run cleanly without SSH.
var (
	remoteHostExecMu sync.RWMutex
	remoteHostExec   func(context.Context, []string) ([]byte, error)
)

func execRemoteHost(ctx context.Context, cmd remoteCmd) ([]byte, error) {
	remoteHostExecMu.RLock()
	fn := remoteHostExec
	remoteHostExecMu.RUnlock()
	if fn != nil {
		return fn(ctx, cmd.argv())
	}
	if cmd.bin == "" {
		return nil, errors.New("empty remote command")
	}
	c := exec.CommandContext(ctx, cmd.bin, cmd.args...)
	return c.Output()
}

func setRemoteHostExec(fn func(context.Context, []string) ([]byte, error)) func() {
	remoteHostExecMu.Lock()
	prev := remoteHostExec
	remoteHostExec = fn
	remoteHostExecMu.Unlock()
	return func() {
		remoteHostExecMu.Lock()
		remoteHostExec = prev
		remoteHostExecMu.Unlock()
	}
}

// ListHosts returns "local" followed by all configured remote host names.
func (s *Service) ListHosts(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return nil, err
	}
	return s.configuredHostNamesWithRelay(cfg), nil
}

func findConfiguredHost(cfg config.Config, name string) (config.Host, bool) {
	name = strings.TrimSpace(name)
	for _, h := range cfg.Hosts {
		if h.Name == name {
			return h, true
		}
	}
	return config.Host{}, false
}

func collectRecentHostHistory(details func(func(harness, dir, model string))) (dirs []string, byHarness, modelsByHarness map[string][]string) {
	seen := map[string]bool{}
	byHarness = map[string][]string{}
	modelsByHarness = map[string][]string{}
	details(func(harness, dir, model string) {
		hn := normalizeHostHarnessName(harness)
		if d := strings.TrimSpace(dir); d != "" {
			if !seen[d] {
				seen[d] = true
				dirs = append(dirs, d)
			}
			if hn != "" && !slices.Contains(byHarness[hn], d) {
				byHarness[hn] = append(byHarness[hn], d)
			}
		}
		if m := sanitizeForkModel(model); hn != "" && m != "" && !slices.Contains(modelsByHarness[hn], m) {
			modelsByHarness[hn] = append(modelsByHarness[hn], m)
		}
	})
	return dirs, byHarness, modelsByHarness
}

func configuredHarnessNames(cfg config.Config) []string {
	harnesses := make([]string, 0, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		if h.Name != "" {
			harnesses = append(harnesses, h.Name)
		}
	}
	return harnesses
}

// CheckHost verifies connectivity to hostName ("local" or a configured [[host]])
// and returns its available harnesses, home directory, and recent directories.
func (s *Service) CheckHost(ctx context.Context, hostName string) (HostCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return HostCheckResult{}, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return HostCheckResult{}, err
	}
	hostName = strings.TrimSpace(hostName)
	if hostName == "" || strings.EqualFold(hostName, "local") {
		home, _ := os.UserHomeDir()
		harnesses := configuredHarnessNames(cfg)
		recent, byHarness, modelsByHarness := collectRecentHostHistory(func(yield func(string, string, string)) {
			for _, sess := range s.indexFn(cfg) {
				if sess.Host == "" {
					yield(sess.Harness, sess.Dir, sess.Model)
				}
			}
		})
		return HostCheckResult{
			Host:                  "local",
			NodeID:                axdir.LoadOrCreateNodeID(cfg.NodeID),
			Local:                 true,
			Online:                true,
			OS:                    runtime.GOOS,
			Shell:                 cmp.Or(cfg.Shell, strings.Join(shell.Prefix(), " ")),
			Home:                  home,
			Harnesses:             harnesses,
			RecentDirs:            recent,
			RecentDirsByHarness:   byHarness,
			RecentModelsByHarness: modelsByHarness,
		}, nil
	}

	if s.isRelayHost(cfg, hostName) {
		return s.relayCheckHost(ctx, hostName), nil
	}
	h, ok := findConfiguredHost(cfg, hostName)
	if !ok {
		return HostCheckResult{}, fmt.Errorf("%w: unknown host %q", ErrNotFound, hostName)
	}
	probeCtx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()

	start := time.Now()
	cmd, err := remoteAXCommand(h, false, "list", "--json")
	if err != nil {
		return HostCheckResult{Host: h.Name, Online: false, Error: err.Error()}, nil
	}
	out, err := execRemoteHost(probeCtx, cmd)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		msg := "host unreachable"
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 127 {
			msg = "ax is not installed on remote host"
		} else if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			msg = "connection timed out"
		}
		return HostCheckResult{Host: h.Name, Online: false, LatencyMS: latency, Error: msg}, nil
	}
	var rep wire.Report
	if err := json.Unmarshal(out, &rep); err != nil {
		return HostCheckResult{Host: h.Name, Online: false, LatencyMS: latency, Error: "remote ax returned invalid JSON"}, nil
	}
	_ = RecordHostReport(cfg, h, rep, time.Now())
	res := HostCheckResult{Host: h.Name, NodeID: strings.TrimSpace(rep.NodeID), Online: true, LatencyMS: latency}
	if rep.Capability != nil {
		res.OS = rep.Capability.OS
		res.Shell = rep.Capability.Shell
		for _, hn := range rep.Capability.Harnesses {
			if hn == "antigravity" {
				hn = "agy"
			}
			if hn != "" && !slices.Contains(res.Harnesses, hn) {
				res.Harnesses = append(res.Harnesses, hn)
			}
		}
	}
	recent, byHarness, modelsByHarness := collectRecentHostHistory(func(yield func(string, string, string)) {
		for _, sess := range rep.Sessions {
			yield(sess.Harness, sess.Dir, sess.Model)
		}
	})
	res.RecentDirs = recent
	if len(byHarness) > 0 {
		res.RecentDirsByHarness = byHarness
	}
	if len(modelsByHarness) > 0 {
		res.RecentModelsByHarness = modelsByHarness
	}
	if home, _, _, err := remoteListDirs(probeCtx, h, "~"); err == nil && home != "" {
		res.Home = home
	}
	return res, nil
}

func normalizeHostHarnessName(name string) string {
	name = strings.TrimSpace(name)
	if name == "antigravity" {
		return "agy"
	}
	return name
}

// BrowseHostDirs lists subdirectories matching prefix on hostName ("local" or
// a configured remote host). Remote queries verify transport connectivity and
// run directory inspection on the target machine rather than the local host.
func (s *Service) BrowseHostDirs(ctx context.Context, hostName, query string) (HostDirsResult, error) {
	if err := ctx.Err(); err != nil {
		return HostDirsResult{}, err
	}
	if strings.ContainsAny(query, "\x00\r\n") {
		return HostDirsResult{}, fmt.Errorf("%w: invalid directory query", ErrInvalidInput)
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return HostDirsResult{}, err
	}
	hostName = strings.TrimSpace(hostName)
	query = strings.TrimSpace(query)
	if hostName == "" || strings.EqualFold(hostName, "local") {
		if strings.EqualFold(strings.TrimSpace(cfg.Mux), "none") {
			return HostDirsResult{}, fmt.Errorf("%w: local filesystem browsing is disabled in stateless gateway mode", ErrInvalidInput)
		}
		return browseLocalHostDirs(cfg, s.indexFn(cfg), query), nil
	}
	if s.isRelayHost(cfg, hostName) {
		return s.relayBrowseDirs(ctx, hostName, query), nil
	}
	h, ok := findConfiguredHost(cfg, hostName)
	if !ok {
		return HostDirsResult{}, fmt.Errorf("%w: unknown host %q", ErrNotFound, hostName)
	}
	probeCtx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()

	q := query
	if q == "" {
		q = "~"
	}
	home, resolved, dirs, err := remoteListDirs(probeCtx, h, q)
	if err != nil {
		msg := err.Error()
		if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			msg = "connection timed out"
		}
		return HostDirsResult{
			Host:   h.Name,
			Online: false,
			Prefix: query,
			Dirs:   []string{},
			Error:  msg,
		}, nil
	}
	return HostDirsResult{
		Host:   h.Name,
		Online: true,
		Home:   home,
		Prefix: resolved,
		Exists: resolved != "",
		Dirs:   dirs,
	}, nil
}

func browseLocalHostDirs(cfg config.Config, sessions []session.Session, query string) HostDirsResult {
	home, _ := os.UserHomeDir()
	var recent []string
	seen := map[string]bool{}
	for _, sess := range sessions {
		if sess.Host != "" {
			continue
		}
		d := strings.TrimSpace(sess.Dir)
		if d != "" && !seen[d] {
			seen[d] = true
			recent = append(recent, d)
		}
	}
	prefix := query
	if prefix == "" || prefix == "~" {
		prefix = home
	} else {
		prefix = filepath.Clean(config.ExpandHome(prefix))
	}
	parent := prefix
	leaf := ""
	exists := false
	if fi, err := os.Stat(prefix); err == nil && fi.IsDir() {
		exists = true
	} else if query != "" {
		parent = filepath.Clean(filepath.Dir(prefix))
		leaf = strings.ToLower(filepath.Base(prefix))
	}
	var dirs []string
	if entries, err := os.ReadDir(parent); err == nil {
		showHidden := strings.HasPrefix(leaf, ".")
		for _, e := range entries {
			name := e.Name()
			if !filepath.IsLocal(name) || strings.ContainsAny(name, "/\\\x00") {
				continue
			}
			if !showHidden && strings.HasPrefix(name, ".") {
				continue
			}
			isDir := e.IsDir()
			if !isDir && e.Type()&os.ModeSymlink != 0 {
				if fi, sErr := os.Stat(filepath.Join(parent, name)); sErr == nil && fi.IsDir() {
					isDir = true
				}
			}
			if !isDir {
				continue
			}
			if leaf != "" && !strings.HasPrefix(strings.ToLower(name), leaf) {
				continue
			}
			dirs = append(dirs, filepath.Join(parent, name))
		}
		sort.Strings(dirs)
	}
	if len(dirs) > 120 {
		dirs = dirs[:120]
	}
	return HostDirsResult{
		Host:       "local",
		Local:      true,
		Online:     true,
		Home:       home,
		Prefix:     prefix,
		Exists:     exists,
		Dirs:       dirs,
		RecentDirs: recent,
	}
}

// RemoteTransportFields resolves the transport argv prefix for h while letting
// callers preserve their own interactive vs non-interactive, streaming, timeout,
// and SSH remote-command escaping semantics.
func RemoteTransportFields(h config.Host, interactive, stream bool, connectTimeoutSeconds int) ([]string, bool, error) {
	fields, isSSH, err := h.TransportFields(interactive)
	if err != nil {
		return nil, false, err
	}
	if isSSH && !interactive {
		if !stream && connectTimeoutSeconds > 0 {
			fields = config.SSHReadOptions(fields, connectTimeoutSeconds)
		} else {
			fields = slices.DeleteFunc(fields, func(f string) bool { return f == "-t" || f == "-tt" })
		}
	}
	return slices.Clone(fields), isSSH, nil
}

func remoteTransport(h config.Host, interactive bool) (string, []string, bool, error) {
	fields, isSSH, err := RemoteTransportFields(h, interactive, false, 4)
	if err != nil {
		return "", nil, false, err
	}
	return fields[0], fields[1:], isSSH, nil
}

func remoteAXCommand(h config.Host, interactive bool, args ...string) (remoteCmd, error) {
	return buildRemoteAXCmd(context.Background(), h, interactive, false, args...)
}

func remoteAXAction(ctx context.Context, h config.Host, interactive bool, args ...string) (remoteCmd, error) {
	return buildRemoteAXCmd(ctx, h, interactive, true, args...)
}

func buildRemoteAXCmd(ctx context.Context, h config.Host, interactive, attachCaller bool, args ...string) (remoteCmd, error) {
	bin, baseArgs, isSSH, err := remoteTransport(h, interactive)
	if err != nil {
		return remoteCmd{}, err
	}
	words := h.AXWords(args...)
	if isSSH {
		if attachCaller {
			if ctx == nil {
				ctx = context.Background()
			}
			if caller.Ref(ctx) == "" {
				ctx = caller.CLI(ctx)
			}
			words[0] = caller.SSH(ctx, words[0], h.Shell)
		}
		return remoteCmd{bin: bin, args: append(baseArgs, strings.Join(words, " "))}, nil
	}
	return remoteCmd{bin: bin, args: append(baseArgs, words...)}, nil
}

func remoteAXArgv(h config.Host, interactive bool, args ...string) ([]string, error) {
	cmd, err := remoteAXCommand(h, interactive, args...)
	if err != nil {
		return nil, err
	}
	return cmd.argv(), nil
}

func remoteShellCommand(h config.Host, interactive bool, script string) (remoteCmd, error) {
	bin, baseArgs, isSSH, err := remoteTransport(h, interactive)
	if err != nil {
		return remoteCmd{}, err
	}
	if isSSH {
		return remoteCmd{bin: bin, args: append(baseArgs, script)}, nil
	}
	if h.Shell == "pwsh" {
		return remoteCmd{bin: bin, args: append(baseArgs, "pwsh", "-NoProfile", "-Command", script)}, nil
	}
	return remoteCmd{bin: bin, args: append(baseArgs, "sh", "-c", script)}, nil
}

// remoteListDirs lists subdirectories on a remote host without interpolating
// untrusted query text into shell syntax.
func remoteListDirs(ctx context.Context, h config.Host, query string) (home, resolved string, dirs []string, err error) {
	if h.Shell == "pwsh" {
		return remoteListDirsPwsh(ctx, h, query)
	}
	// Pass query strictly via positional parameter $1 inside single-quoted sh -c.
	const posixScript = `
q="$1"
printf 'HOME:%s\n' "$HOME"
case "$q" in
  ""|"~") target="$HOME" ;;
  "~"/*) target="$HOME/${q#*/}" ;;
  *) target="$q" ;;
esac
leaf=""
if [ -d "$target" ]; then
  parent="$target"
  printf 'EXISTS:1\n'
  printf 'PREFIX:%s\n' "$(cd "$target" 2>/dev/null && pwd || printf '%s' "$target")"
else
  parent="$(dirname -- "$target")"
  leaf="$(basename -- "$target")"
  printf 'EXISTS:0\n'
  printf 'PREFIX:%s\n' "$parent"
fi
if [ -d "$parent" ]; then
  base="$(cd "$parent" 2>/dev/null && pwd || printf '%s' "$parent")"
  for entry in "$base"/* "$base"/.[!.]* "$base"/..?*; do
    [ -d "$entry" ] || continue
    name="$(basename -- "$entry")"
    case "$leaf" in
      .*) ;;
      *) case "$name" in .*) continue ;; esac ;;
    esac
    if [ -n "$leaf" ]; then
      case "$name" in "$leaf"*) ;; *) continue ;; esac
    fi
    printf 'DIR:%s\n' "$entry"
  done
fi
`
	bin, baseArgs, isSSH, err := remoteTransport(h, false)
	if err != nil {
		return "", "", nil, err
	}
	var cmd remoteCmd
	if isSSH {
		cmd = remoteCmd{bin: bin, args: append(baseArgs, "sh -c "+shell.QuotePosix(posixScript)+" _ "+shell.QuotePosix(query))}
	} else {
		cmd = remoteCmd{bin: bin, args: append(baseArgs, "sh", "-c", posixScript, "_", query)}
	}
	out, err := execRemoteHost(ctx, cmd)
	if err != nil {
		return "", "", nil, fmt.Errorf("remote host %q unreachable", h.Name)
	}
	return parseRemoteDirOutput(string(out))
}

func remoteListDirsPwsh(ctx context.Context, h config.Host, query string) (home, resolved string, dirs []string, err error) {
	script := fmt.Sprintf(`$q = %s; $homeDir = $HOME; Write-Output ("HOME:" + $homeDir); if (-not $q -or $q -eq "~") { $target = $homeDir } elseif ($q.StartsWith("~/") -or $q.StartsWith("~\")) { $target = Join-Path $homeDir $q.Substring(2) } else { $target = $q }; $leaf = ""; if (Test-Path -LiteralPath $target -PathType Container) { $parent = (Resolve-Path -LiteralPath $target).Path; Write-Output "EXISTS:1"; Write-Output ("PREFIX:" + $parent) } else { $parent = Split-Path -Parent $target; $leaf = Split-Path -Leaf $target; Write-Output "EXISTS:0"; Write-Output ("PREFIX:" + $parent) }; if ($parent -and (Test-Path -LiteralPath $parent -PathType Container)) { Get-ChildItem -LiteralPath $parent -Directory -ErrorAction SilentlyContinue | ForEach-Object { if (-not $leaf -or $_.Name.StartsWith($leaf, [System.StringComparison]::OrdinalIgnoreCase)) { Write-Output ("DIR:" + $_.FullName) } } }`,
		shell.QuotePwsh(query))
	cmd, err := remoteShellCommand(h, false, script)
	if err != nil {
		return "", "", nil, err
	}
	out, err := execRemoteHost(ctx, cmd)
	if err != nil {
		return "", "", nil, fmt.Errorf("remote host %q unreachable", h.Name)
	}
	return parseRemoteDirOutput(string(out))
}

func parseRemoteDirOutput(raw string) (home, resolved string, dirs []string, err error) {
	dirs = []string{}
	exists := false
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "HOME:"):
			home = strings.TrimSpace(strings.TrimPrefix(line, "HOME:"))
		case strings.HasPrefix(line, "EXISTS:"):
			exists = strings.TrimSpace(strings.TrimPrefix(line, "EXISTS:")) == "1"
		case strings.HasPrefix(line, "PREFIX:"):
			resolved = strings.TrimSpace(strings.TrimPrefix(line, "PREFIX:"))
		case strings.HasPrefix(line, "DIR:"):
			if d := strings.TrimSpace(strings.TrimPrefix(line, "DIR:")); d != "" {
				dirs = append(dirs, d)
			}
		}
	}
	sort.Strings(dirs)
	if len(dirs) > 120 {
		dirs = dirs[:120]
	}
	if !exists {
		resolved = ""
	}
	return home, resolved, dirs, nil
}

// verifyRemoteDir checks that dir exists on remote host h and returns its
// resolved remote path.
func verifyRemoteDir(ctx context.Context, h config.Host, dir string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	_, resolved, _, err := remoteListDirs(probeCtx, h, dir)
	if err != nil {
		return "", fmt.Errorf("remote host %q is unavailable: %w", h.Name, err)
	}
	if resolved == "" {
		return "", fmt.Errorf("%w: directory %q does not exist on host %q", ErrInvalidInput, dir, h.Name)
	}
	return resolved, nil
}
