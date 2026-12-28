package ternchat

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/stencil-hq/tern/sdk/go/tern"
)

// EnvOptOut disables AX's native Tern rich chat viewer for a single invocation
// when set to "0", "false", "off", or "no" (case-insensitive). TERN_TSP=0 also
// disables it using Tern's standard opt-out.
const EnvOptOut = "AX_TERN_NATIVE_CHAT"

// CapabilityError explains why verified TSP capabilities did not meet AX's
// native chat requirements, signaling safe fallback to the plain PTY viewer.
type CapabilityError struct {
	Reason string
}

func (e CapabilityError) Error() string {
	return "ternchat: " + e.Reason
}

// EligibleEnv reports whether the current process environment represents a
// direct local Tern terminal pane where probing TSP is safe and requested.
// Remote SSH sessions, nested multiplexers (tmux, screen, Zellij, Rex, Herdr),
// dumb terminals, explicit opt-outs, and disabled config all return false
// before any TSP bytes are emitted.
func EligibleEnv(getenv func(string) string, cfg config.Config, popupSource string) (bool, string) {
	if popupSource != "" {
		return false, "remote popup viewer"
	}
	if !cfg.TernNativeChatOn() {
		return false, "disabled by tern_native_chat = false"
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if strings.TrimSpace(getenv("TERN_TSP")) == "0" {
		return false, "disabled by TERN_TSP=0"
	}
	if isDisabledFlag(getenv(EnvOptOut)) {
		return false, "disabled by " + EnvOptOut
	}
	if getenv("TERM_PROGRAM") != "tern" {
		return false, "not a Tern terminal"
	}
	for _, remoteKey := range []string{"SSH_TTY", "SSH_CONNECTION", "SSH_CLIENT"} {
		if getenv(remoteKey) != "" {
			return false, "remote SSH session (" + remoteKey + ")"
		}
	}
	termName := strings.TrimSpace(getenv("TERM"))
	if termName == "dumb" || strings.HasPrefix(termName, "screen") || strings.HasPrefix(termName, "tmux") {
		return false, "non-direct TERM=" + termName
	}
	for _, nestedKey := range []string{
		"TMUX", "TMUX_PANE", "STY",
		"ZELLIJ", "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID",
		"REX_BLOCK", "HERDR_SOCKET_PATH", "HC_TERMINAL_ID",
	} {
		if getenv(nestedKey) != "" {
			return false, "nested multiplexer (" + nestedKey + ")"
		}
	}
	return true, ""
}

func isDisabledFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "off", "no":
		return true
	default:
		return false
	}
}

// VerifyCaps strictly validates a completed TSP hello reply for Tern-only
// native chat. Only Tern terminals reporting dock support and essential chat
// kinds pass; anything else returns a CapabilityError for plain fallback.
func VerifyCaps(caps tern.Caps) error {
	if !strings.EqualFold(strings.TrimSpace(caps.Term), "tern") {
		return CapabilityError{Reason: fmt.Sprintf("terminal %q is not Tern", caps.Term)}
	}
	if !caps.HasFeature(tern.TermFeatureDock) {
		return CapabilityError{Reason: "Tern dock feature unavailable"}
	}
	requiredKinds := []string{
		tern.KindCol,
		tern.KindRow,
		tern.KindText,
		tern.KindMd,
		tern.KindEditor,
		tern.KindStatus,
		tern.KindSeg,
	}
	for _, kind := range requiredKinds {
		if !caps.HasKind(kind) {
			return CapabilityError{Reason: fmt.Sprintf("required TSP kind %q unsupported", kind)}
		}
	}
	return nil
}

// IsCapabilityError reports whether err is a capability refusal or TSP
// unsupported error that should fall back to the plain PTY terminal viewer.
func IsCapabilityError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, tern.ErrUnsupported) {
		return true
	}
	var ce CapabilityError
	return errors.As(err, &ce)
}

func sanitizeAppName(harness, format string) string {
	raw := strings.ToLower(strings.TrimSpace(cmp.Or(harness, format)))
	if raw == "antigravity" {
		raw = "agy"
	}
	if raw == "" {
		return "ax"
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "ax"
	}
	return b.String()
}

func shortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

func cleanSingleLine(s string, maxRunes int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
