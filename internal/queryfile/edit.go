package queryfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/shell"
)

func resolveEditor(getenv func(string) string, lookPath func(string) (string, error)) (string, []string, error) {
	for _, key := range []string{"VISUAL", "EDITOR"} {
		raw := strings.TrimSpace(getenv(key))
		if raw == "" {
			continue
		}
		if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
			return "", nil, fmt.Errorf("invalid %s: control characters are not allowed", key)
		}
		argv, ok := shell.DirectLiteralCommand(raw)
		if !ok || len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
			return "", nil, fmt.Errorf("invalid %s: shell syntax is not allowed; specify an editor executable and literal arguments", key)
		}
		bin, err := lookPath(argv[0])
		if err != nil {
			return "", nil, fmt.Errorf("%s editor %q not found: %w", key, argv[0], err)
		}
		return bin, argv[1:], nil
	}
	for _, candidate := range []string{"nvim", "vim", "vi", "nano"} {
		if bin, err := lookPath(candidate); err == nil {
			return bin, nil, nil
		}
	}
	return "", nil, errors.New("no editor found; set VISUAL or EDITOR, or install nvim, vim, vi or nano")
}

// Edit lends a private copy to a synchronous editor. The caller owns the
// terminal and decides whether to apply the returned text. Never edit in place.
func Edit(ctx context.Context, name, text string, run func(*exec.Cmd) error) (edited string, err error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	bin, args, err := resolveEditor(os.Getenv, exec.LookPath)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "ax-query-*")
	if err != nil {
		return "", fmt.Errorf("create temporary edit directory: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove temporary edit directory: %w", removeErr))
		}
	}()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	file := name + Ext
	path, err := filepath.Abs(filepath.Join(dir, file))
	if err != nil {
		return "", err
	}
	f, err := root.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("prepare temporary edit file: %w", err)
	}
	_, err = io.WriteString(f, text)
	if err := errors.Join(err, f.Close()); err != nil {
		return "", fmt.Errorf("write temporary edit file: %w", err)
	}
	if err := run(exec.CommandContext(ctx, bin, append(args, path)...)); err != nil {
		return "", fmt.Errorf("editor failed: %w", err)
	}
	edited, err = loadAt(root, file)
	if err != nil {
		return "", fmt.Errorf("read edited query: %w", err)
	}
	return edited, nil
}
