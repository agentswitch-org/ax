package live

import "strings"

// OMPOption consumes one known option, never a positional prompt, the --
// boundary or an unknown extension flag whose arity we cannot establish.
func OMPOption(args []string) (name, value string, width int) {
	name, value, inline := strings.Cut(args[0], "=")
	switch name {
	case "--auto-approve", "--offline", "--no-extensions", "--no-skills", "--no-rules", "--no-context-files",
		"--no-title", "--no-judge", "--no-spotlight", "--no-lsp", "--no-pty", "--hide-thinking", "--allow-home",
		"--prewalk", "--no-prewalk", "--no-tools", "--advisor", "--external-thinking", "--plan-yolo", "--print", "-p":
		if !inline {
			return name, "", 1
		}
	case "--approval-mode", "--session-id", "--resume", "-r", "--restore", "--session-dir", "--profile", "--cwd",
		"--model", "--models", "--provider", "--thinking", "--service-tier", "--tools", "--add-dir", "--mode",
		"--system-prompt", "--system-prompt-template", "--append-system-prompt", "--agent-name", "--config",
		"--extension", "-e", "--hook", "--skill", "--skills", "--only-mcp", "--smol", "--slow", "--plan",
		"--preset", "--prewalk-into", "--plan-yolo-into", "--spinner-interval", "--max-fps", "--motion", "--prepaint",
		"--max-cost", "--warn-cost", "--max-time", "--goal", "--api-key":
		if inline {
			return name, value, 1
		}
		if len(args) > 1 && args[1] != "--" {
			return name, args[1], 2
		}
	}
	return "", "", 0
}

// OMPApproval counts explicit approval options only. A named policy takes
// precedence over the auto-approve shorthand; never infer a profile default.
func OMPApproval(args []string) (mode string, count int) {
	for len(args) > 0 {
		name, value, n := OMPOption(args)
		if n == 0 {
			break
		}
		switch name {
		case "--approval-mode":
			mode = value
			count++
		case "--auto-approve":
			if count == 0 {
				mode = "yolo"
			}
			count++
		}
		args = args[n:]
	}
	return mode, count
}
