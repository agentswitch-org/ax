package view

import (
	"os"
	"regexp"
	"strconv"
	"strings"
)

var colorEnabled = os.Getenv("NO_COLOR") == ""
var lightBackground = backgroundIsLight(os.Getenv("COLORFGBG"))

func backgroundIsLight(value string) bool {
	parts := strings.Split(value, ";")
	n, err := strconv.Atoi(parts[len(parts)-1])
	return err == nil && (n == 7 || n == 15 || n >= 250 && n <= 255)
}

func paletteCode(code string) string {
	if !colorEnabled {
		return colorlessCode(code)
	}
	if lightBackground {
		switch code {
		case "38;5;215":
			return "38;5;130"
		case "38;5;140":
			return "38;5;91"
		case "38;5;114":
			return "38;5;28"
		case "38;5;75":
			return "38;5;25"
		case "38;5;210":
			return "38;5;125"
		case "38;5;80":
			return "38;5;30"
		}
	}
	return code
}

func colorlessCode(code string) string {
	attrs := ""
	for code != "" {
		part, rest, _ := strings.Cut(code, ";")
		code = rest
		switch part {
		case "38", "48", "58":
			mode, rest, _ := strings.Cut(code, ";")
			code = rest
			count := 1
			if mode == "2" {
				count = 3
			}
			for range count {
				_, code, _ = strings.Cut(code, ";")
			}
		case "0", "1", "2", "3", "4", "7", "9", "22", "23", "24", "27", "29":
			if attrs != "" {
				attrs += ";"
			}
			attrs += part
		}
	}
	return attrs
}

func stylePrefix(code string) string {
	code = paletteCode(code)
	if code == "" {
		return ""
	}
	return "\x1b[" + code + "m"
}

func nonAgentStyleCode() string {
	if lightBackground {
		return "2;38;5;245"
	}
	return "2;38;5;240"
}

func HighlightRow(s string, width int, focused bool) string {
	code := "48;5;235;38;5;252"
	if focused {
		code = "1;48;5;237;38;5;255"
	}
	if lightBackground {
		code = "48;5;254;38;5;235"
		if focused {
			code = "1;48;5;252;38;5;232"
		}
	}
	prefix := stylePrefix(code)
	if !colorEnabled && prefix == "" {
		prefix = "\x1b[7m"
	}
	if naPrefix := stylePrefix(nonAgentStyleCode()); naPrefix != "" && strings.Contains(s, naPrefix) {
		hlCode := "38;5;249"
		if !focused {
			hlCode = "38;5;246"
		}
		if lightBackground {
			hlCode = "38;5;240"
			if !focused {
				hlCode = "38;5;243"
			}
		}
		s = strings.ReplaceAll(s, naPrefix, stylePrefix(hlCode))
	}
	s = prefix + strings.ReplaceAll(s, "\x1b[0m", "\x1b[0m"+prefix)
	return Pad(s, width) + "\x1b[0m"
}

var inlineCode = regexp.MustCompile("`[^`\n]+`")
var listPrefix = regexp.MustCompile(`^(\s*(?:[-+*]|\d+[.)])\s+(?:\[[ xX]\]\s+)?)(.*)$`)

func transcriptText(text string) string {
	lines := strings.Split(text, "\n")
	fence, diff := "", false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~"):
			if fence == "" {
				fence, diff = trimmed[:3], strings.TrimSpace(trimmed[3:]) == "diff"
			} else if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
			lines[i] = ANSI("2", line)
		case fence != "":
			style := "36"
			if diff && strings.HasPrefix(line, "+") {
				style = "32"
			} else if diff && strings.HasPrefix(line, "-") {
				style = "31"
			}
			lines[i] = ANSI(style, line)
		case strings.HasPrefix(trimmed, "#") && strings.HasPrefix(strings.TrimLeft(trimmed, "#"), " "):
			lines[i] = ANSI("1", line)
		case strings.HasPrefix(trimmed, "> "):
			at := strings.Index(line, ">") + 1
			lines[i] = ANSI("36", line[:at]) + ANSI("3", line[at:])
		case strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t"):
			lines[i] = ANSI("36", line)
		default:
			if strings.Contains(line, "`") {
				line = inlineCode.ReplaceAllStringFunc(line, func(code string) string { return ANSI("36", code) })
			}
			if match := listPrefix.FindStringSubmatch(line); match != nil {
				line = ANSI("1;36", match[1]) + match[2]
			}
			lines[i] = line
		}
	}
	return strings.Join(lines, "\n")
}
