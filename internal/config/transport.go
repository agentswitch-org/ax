package config

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/shell"
)

const (
	// SSHPeerPolicyEnv and SSHPeerPolicyOrigin form the stable shared
	// environment marker prefixed onto AX-generated shell-based SSH attach
	// commands so the receiving peer's inbound SSH policy check enforces
	// [peer_policy] without varying argv across invocations.
	SSHPeerPolicyEnv    = "AX_ORIGIN_CLIENT"
	SSHPeerPolicyOrigin = "ssh:peer"
)

func isSSHBinaryName(bin string) bool {
	base := filepath.Base(bin)
	if i := strings.LastIndexByte(base, '\\'); i >= 0 {
		base = base[i+1:]
	}
	return strings.TrimSuffix(strings.ToLower(base), ".exe") == "ssh"
}

// IsSSHTransport reports whether fields launches a shell-based ssh client
// (directly or via an env wrapper) rather than RawArgv or a non-ssh transport.
func (h Host) IsSSHTransport(fields []string) bool {
	if h.RawArgv || len(fields) == 0 {
		return false
	}
	if isSSHBinaryName(fields[0]) {
		return true
	}
	envRes := shell.ParseEnvPrefix(fields, "")
	return envRes.OK && len(envRes.ExecFields) > 0 && isSSHBinaryName(envRes.ExecFields[0])
}

// PrefixSSHPeerPolicy prefixes the first shell-quoted remote command word with
// the stable SSH peer-policy marker. It is a no-op for RawArgv or empty words.
func (h Host) PrefixSSHPeerPolicy(words []string) []string {
	if h.RawArgv || len(words) == 0 {
		return words
	}
	out := slices.Clone(words)
	if h.Shell == "pwsh" {
		out[0] = "$env:" + SSHPeerPolicyEnv + "='" + SSHPeerPolicyOrigin + "'; " + out[0]
		return out
	}
	out[0] = "env " + SSHPeerPolicyEnv + "=" + SSHPeerPolicyOrigin + " " + out[0]
	return out
}

// SSHPeerAXWords returns AXWords(args...) prefixed with the stable SSH
// peer-policy marker when fields targets a shell-based SSH transport, and
// leaves RawArgv and non-SSH custom transports unchanged.
func (h Host) SSHPeerAXWords(fields []string, args ...string) []string {
	words := h.AXWords(args...)
	if !h.IsSSHTransport(fields) {
		return words
	}
	return h.PrefixSSHPeerPolicy(words)
}

// IsSSHPeerPolicyOrigin reports whether val is a valid AX SSH peer-policy
// origin value: the stable shared marker SSHPeerPolicyOrigin ("ssh:peer") or a
// caller-attributed "ssh:<kind>.<32-hex>" origin produced by caller.SSH.
func IsSSHPeerPolicyOrigin(val string) bool {
	if val == SSHPeerPolicyOrigin {
		return true
	}
	ref, ok := strings.CutPrefix(val, "ssh:")
	if !ok {
		return false
	}
	kind, id, ok := strings.Cut(ref, ".")
	if !ok || len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return false
	}
	switch kind {
	case "cli", "web", "http", "mcp", "acp", "rpc", "ssh":
		return true
	}
	return false
}

// StripSSHPeerPolicyPosixArgv strips a single leading
// `env AX_ORIGIN_CLIENT=<valid-ssh-origin>` pair from a parsed POSIX argv.
func StripSSHPeerPolicyPosixArgv(argv []string) ([]string, bool) {
	if len(argv) < 3 || argv[0] != "env" {
		return argv, false
	}
	val, ok := strings.CutPrefix(argv[1], SSHPeerPolicyEnv+"=")
	if !ok || !IsSSHPeerPolicyOrigin(val) {
		return argv, false
	}
	return argv[2:], true
}

// StripSSHPeerPolicyPosixPrefix strips a single leading
// `env AX_ORIGIN_CLIENT=<valid-ssh-origin> ` prefix from a POSIX remote
// command string.
func StripSSHPeerPolicyPosixPrefix(cmd string) (string, bool) {
	trimmed := strings.TrimSpace(cmd)
	rest, ok := strings.CutPrefix(trimmed, "env "+SSHPeerPolicyEnv+"=")
	if !ok {
		return cmd, false
	}
	idx := strings.IndexAny(rest, " \t")
	if idx <= 0 {
		return cmd, false
	}
	if !IsSSHPeerPolicyOrigin(rest[:idx]) {
		return cmd, false
	}
	next := strings.TrimLeft(rest[idx:], " \t")
	if next == "" {
		return cmd, false
	}
	return next, true
}

// StripSSHPeerPolicyPwshPrefix strips a single leading
// `$env:AX_ORIGIN_CLIENT='<valid-ssh-origin>'; ` prefix from a PowerShell
// remote command string.
func StripSSHPeerPolicyPwshPrefix(cmd string) (string, bool) {
	trimmed := strings.TrimSpace(cmd)
	rest, ok := strings.CutPrefix(trimmed, "$env:"+SSHPeerPolicyEnv+"='")
	if !ok {
		return cmd, false
	}
	val, after, ok := strings.Cut(rest, "';")
	if !ok || !IsSSHPeerPolicyOrigin(val) || after == "" {
		return cmd, false
	}
	r, _ := utf8.DecodeRuneInString(after)
	if r == '\n' || r == '\r' || r == '\u0085' || r == '\u2028' || r == '\u2029' || !unicode.IsSpace(r) {
		return cmd, false
	}
	next := strings.TrimLeft(after, " \t")
	if next == "" {
		return cmd, false
	}
	return next, true
}

// TransportFields and AXWords describe the command actually launched. Pane
// discovery must verify the same endpoint and argv, not derive a host from a title.
func (h Host) TransportFields(interactive bool) ([]string, bool, error) {
	fields, err := shell.Split(h.Transport)
	if err != nil {
		return nil, false, fmt.Errorf("transport for %s: %w", h.Name, err)
	}
	if len(fields) == 0 || fields[0] == "" {
		return nil, false, fmt.Errorf("empty transport for host %q", h.Name)
	}
	ssh := strings.TrimSuffix(strings.ToLower(filepath.Base(fields[0])), ".exe") == "ssh" && !h.RawArgv
	if ssh && interactive && !slices.Contains(fields, "-t") && !slices.Contains(fields, "-tt") {
		fields = slices.Insert(fields, 1, "-t")
	}
	return fields, ssh, nil
}

func (h Host) AXWords(args ...string) []string {
	if h.RawArgv {
		return append([]string{cmp.Or(h.Ax, "ax")}, args...)
	}
	return h.shellWords(args...)
}

func (h Host) AXShellCommand(args ...string) string {
	return strings.Join(h.shellWords(args...), " ")
}

func (h Host) shellWords(args ...string) []string {
	words := append([]string{cmp.Or(h.Ax, "ax")}, args...)
	quote := shell.QuotePosix
	if h.Shell == "pwsh" {
		quote = shell.QuotePwsh
	}
	for i := range words {
		words[i] = quote(words[i])
	}
	if h.Shell == "pwsh" {
		words[0] = "& " + words[0]
	}
	return words
}

func SSHReadOptions(fields []string, timeoutSeconds int) []string {
	fields = slices.DeleteFunc(fields, func(f string) bool { return f == "-t" || f == "-tt" })
	lower := strings.ToLower(strings.Join(fields, " "))
	var opts []string
	if !strings.Contains(lower, "batchmode=") {
		opts = append(opts, "-o", "BatchMode=yes")
	}
	if !strings.Contains(lower, "connecttimeout=") {
		opts = append(opts, "-o", fmt.Sprintf("ConnectTimeout=%d", timeoutSeconds))
	}
	if len(fields) == 0 {
		return fields
	}
	return slices.Insert(fields, 1, opts...)
}
