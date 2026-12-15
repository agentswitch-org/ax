package config

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/shell"
)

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
