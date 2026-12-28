package ternchat

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/session"
	"github.com/stencil-hq/tern/sdk/go/tern/ui"
)

type structuredDiff struct {
	Path string
	Text string
	Add  int
	Del  int
}

// extractStructuredDiff recognizes real structured edit/patch data produced by
// AX's transcript trace parsers (unified diffs, apply_patch blocks, or AX's
// "- old / + new" edit hunks) without fabricating diffs from arbitrary text.
func extractStructuredDiff(item session.TraceItem) (structuredDiff, bool) {
	if item.Category != "edit" && !looksLikeUnifiedDiff(item.Input) && !looksLikeUnifiedDiff(item.Output) {
		return structuredDiff{}, false
	}
	if d, ok := parseUnifiedDiff(item.Input); ok {
		if d.Path == "" {
			d.Path = guessEditPath(item)
		}
		return d, true
	}
	if d, ok := parseApplyPatch(item.Input); ok {
		if d.Path == "" {
			d.Path = guessEditPath(item)
		}
		return d, true
	}
	if item.Category == "edit" {
		if d, ok := parseAXEditInput(item.Input); ok {
			if d.Path == "" {
				d.Path = guessEditPath(item)
			}
			return d, true
		}
	}
	if d, ok := parseUnifiedDiff(item.Output); ok {
		if d.Path == "" {
			d.Path = guessEditPath(item)
		}
		return d, true
	}
	return structuredDiff{}, false
}

func looksLikeUnifiedDiff(s string) bool {
	if s == "" {
		return false
	}
	return strings.Contains(s, "\n@@ ") || strings.HasPrefix(s, "@@ ") ||
		(strings.Contains(s, "--- ") && strings.Contains(s, "+++ ")) ||
		strings.Contains(s, "*** Begin Patch")
}

func parseUnifiedDiff(raw string) (structuredDiff, bool) {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	var out []string
	var path string
	inHunk := false
	hasHunk := false
	add, del := 0, 0
	for _, ln := range lines {
		switch {
		case strings.HasPrefix(ln, "+++ "):
			p := strings.TrimSpace(strings.TrimPrefix(ln, "+++ "))
			p = strings.TrimPrefix(p, "b/")
			if p != "" && p != "/dev/null" {
				path = p
			}
		case strings.HasPrefix(ln, "--- "):
			p := strings.TrimSpace(strings.TrimPrefix(ln, "--- "))
			p = strings.TrimPrefix(p, "a/")
			if path == "" && p != "" && p != "/dev/null" {
				path = p
			}
		case strings.HasPrefix(ln, "@@ "):
			inHunk = true
			hasHunk = true
			out = append(out, ln)
		case inHunk:
			switch {
			case strings.HasPrefix(ln, "+"):
				add++
				out = append(out, ln)
			case strings.HasPrefix(ln, "-"):
				del++
				out = append(out, ln)
			case strings.HasPrefix(ln, " "), strings.HasPrefix(ln, "\\"):
				out = append(out, ln)
			case ln == "":
				out = append(out, " ")
			default:
				inHunk = false
			}
		}
	}
	if !hasHunk || (add == 0 && del == 0) {
		return structuredDiff{}, false
	}
	return structuredDiff{Path: path, Text: strings.Join(out, "\n"), Add: add, Del: del}, true
}

func parseApplyPatch(raw string) (structuredDiff, bool) {
	if !strings.Contains(raw, "*** Begin Patch") {
		return structuredDiff{}, false
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	var out []string
	var path string
	var hunk []string
	add, del := 0, 0
	flush := func() {
		if len(hunk) == 0 {
			return
		}
		oldN, newN := 0, 0
		for _, h := range hunk {
			switch {
			case strings.HasPrefix(h, "-"):
				oldN++
			case strings.HasPrefix(h, "+"):
				newN++
			default:
				oldN++
				newN++
			}
		}
		out = append(out, fmt.Sprintf("@@ -1,%d +1,%d @@", oldN, newN))
		out = append(out, hunk...)
		hunk = nil
	}
	for _, ln := range lines {
		switch {
		case strings.HasPrefix(ln, "*** Update File: "):
			flush()
			if path == "" {
				path = strings.TrimSpace(strings.TrimPrefix(ln, "*** Update File: "))
			}
		case strings.HasPrefix(ln, "*** Add File: "):
			flush()
			if path == "" {
				path = strings.TrimSpace(strings.TrimPrefix(ln, "*** Add File: "))
			}
		case strings.HasPrefix(ln, "*** Delete File: "):
			flush()
			if path == "" {
				path = strings.TrimSpace(strings.TrimPrefix(ln, "*** Delete File: "))
			}
		case strings.HasPrefix(ln, "@@"):
			flush()
		case strings.HasPrefix(ln, "*** End Patch"), strings.HasPrefix(ln, "*** Begin Patch"), strings.HasPrefix(ln, "*** Move to: "):
			flush()
		case strings.HasPrefix(ln, "+"):
			add++
			hunk = append(hunk, ln)
		case strings.HasPrefix(ln, "-"):
			del++
			hunk = append(hunk, ln)
		case strings.HasPrefix(ln, " "):
			hunk = append(hunk, ln)
		}
	}
	flush()
	if len(out) == 0 || (add == 0 && del == 0) {
		return structuredDiff{}, false
	}
	return structuredDiff{Path: path, Text: strings.Join(out, "\n"), Add: add, Del: del}, true
}

// parseAXEditInput parses AX's formatToolInput edit representation:
//
//	path/to/file.go
//
//	- old line
//	+ new line
//
// (optionally separated by "\n---\n" for MultiEdit).
func parseAXEditInput(raw string) (structuredDiff, bool) {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n")
	if raw == "" {
		return structuredDiff{}, false
	}
	lines := strings.Split(raw, "\n")
	var path string
	start := 0
	if len(lines) >= 2 && !strings.HasPrefix(lines[0], "- ") && !strings.HasPrefix(lines[0], "+ ") &&
		(lines[1] == "" || strings.HasPrefix(lines[1], "- ") || strings.HasPrefix(lines[1], "+ ")) {
		candidate := strings.TrimSpace(lines[0])
		if candidate != "" && !strings.ContainsAny(candidate, "\t") && len(candidate) < 300 {
			path = candidate
			start = 1
			for start < len(lines) && lines[start] == "" {
				start++
			}
		}
	}
	var sections [][]string
	var cur []string
	add, del := 0, 0
	for _, ln := range lines[start:] {
		if ln == "---" {
			if len(cur) > 0 {
				sections = append(sections, cur)
				cur = nil
			}
			continue
		}
		if ln == "" {
			continue
		}
		switch {
		case strings.HasPrefix(ln, "- "):
			del++
			cur = append(cur, "-"+strings.TrimPrefix(ln, "- "))
		case strings.HasPrefix(ln, "+ "):
			add++
			cur = append(cur, "+"+strings.TrimPrefix(ln, "+ "))
		default:
			return structuredDiff{}, false
		}
	}
	if len(cur) > 0 {
		sections = append(sections, cur)
	}
	if len(sections) == 0 || (add == 0 && del == 0) {
		return structuredDiff{}, false
	}
	var out []string
	for _, sec := range sections {
		oldN, newN := 0, 0
		for _, ln := range sec {
			if strings.HasPrefix(ln, "-") {
				oldN++
			} else {
				newN++
			}
		}
		out = append(out, fmt.Sprintf("@@ -1,%d +1,%d @@", oldN, newN))
		out = append(out, sec...)
	}
	return structuredDiff{Path: path, Text: strings.Join(out, "\n"), Add: add, Del: del}, true
}

func guessEditPath(item session.TraceItem) string {
	for _, prefix := range []string{"Editing ", "Writing ", "Reading "} {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(item.Summary), prefix); ok && rest != "" && rest != "file" {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

func toolIconName(item session.TraceItem) string {
	switch item.Category {
	case "cmd":
		return "bash"
	case "read":
		return "read"
	case "edit":
		return "edit"
	case "write":
		return "write"
	case "search":
		return "grep"
	case "web":
		return "web"
	case "subagent":
		return "task"
	case "plan":
		return "todo"
	default:
		low := strings.ToLower(strings.TrimSpace(item.Name))
		if low != "" {
			return low
		}
		return "tool"
	}
}

func toolTitleAndTarget(item session.TraceItem, diffPath string) (title, target string, targetKind ui.TargetKind, command string) {
	switch item.Category {
	case "cmd":
		title = "Bash"
		targetKind = ui.TargetCommand
		if cmd := extractCommandLine(item); cmd != "" {
			target = cmd
			command = cmd
		} else {
			target = strings.TrimPrefix(strings.TrimSpace(item.Summary), "Running: ")
		}
	case "read":
		title = "Read"
		targetKind = ui.TargetPath
		target = firstNonEmpty(firstLine(item.Input), strings.TrimPrefix(strings.TrimSpace(item.Summary), "Reading "))
	case "edit":
		title = "Edit"
		targetKind = ui.TargetPath
		target = firstNonEmpty(diffPath, strings.TrimPrefix(strings.TrimSpace(item.Summary), "Editing "))
	case "write":
		title = "Write"
		targetKind = ui.TargetPath
		target = firstNonEmpty(firstLine(item.Input), strings.TrimPrefix(strings.TrimSpace(item.Summary), "Writing "))
	case "search":
		title = "Search"
		targetKind = ui.TargetPattern
		target = firstNonEmpty(strings.TrimPrefix(strings.TrimSpace(item.Summary), "Searching: "), firstLine(item.Input))
	case "web":
		title = "Web"
		targetKind = ui.TargetQuery
		target = firstNonEmpty(strings.TrimPrefix(strings.TrimSpace(item.Summary), "Searching web: "), firstLine(item.Input))
	default:
		title = firstNonEmpty(item.Name, "Tool")
		targetKind = ui.TargetText
		target = strings.TrimSpace(item.Summary)
	}
	if targetKind == ui.TargetPath {
		if base := filepath.Base(target); base == "." || base == "/" {
			targetKind = ui.TargetText
		}
	}
	return title, cleanSingleLine(target, 160), targetKind, command
}

func extractCommandLine(item session.TraceItem) string {
	for _, ln := range strings.Split(strings.ReplaceAll(item.Input, "\r\n", "\n"), "\n") {
		ln = strings.TrimSpace(ln)
		if rest, ok := strings.CutPrefix(ln, "$ "); ok && rest != "" {
			return rest
		}
	}
	if rest, ok := strings.CutPrefix(strings.TrimSpace(item.Summary), "Running: "); ok && rest != "" {
		return rest
	}
	return ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func containsANSI(s string) bool {
	return strings.Contains(s, "\x1b[") || strings.Contains(s, "\x1b]")
}
