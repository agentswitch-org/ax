//go:build darwin || linux

package broker

import (
	"bytes"
	"cmp"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
	"golang.org/x/sys/unix"
)

const (
	capsMaxDataSize        = 4097
	maxKittyStackDepth     = 16
	kittyStackResetSeq     = "\x1b[<16u\x1b[=0u"
	maxStartupQueries      = 16
	maxStartupQueryBytes   = 2048
	startupQueryTTL        = 2 * time.Second
	maxTitleBytes          = 256
	maxCWDBytes            = 2048
	maxOSC5522DataBytes    = 64 << 10
	graphicsRedrawCooldown = 250 * time.Millisecond
	modeInBandResize       = ansi.DECMode(2048)
	modeOSC5522Paste       = ansi.DECMode(5522)
)

// Verified built-in harness keys for OSC 7501 app= identity. Unknown or
// custom harnesses safely fall back to "ax" without interpolating untrusted text.
var harnessProgramApps = map[string]string{
	"claude":      "claude",
	"codex":       "codex",
	"omp":         "omp",
	"opencode":    "opencode",
	"pi":          "pi",
	"grok":        "grok",
	"agy":         "agy",
	"antigravity": "agy",
}

func programAppKey(harness, format string) string {
	for _, raw := range []string{format, harness} {
		key := strings.ToLower(strings.TrimSpace(raw))
		if app, ok := harnessProgramApps[key]; ok {
			return app
		}
	}
	return "ax"
}

type kittyStack struct {
	base   uint8
	pushed []uint8
}

func (k kittyStack) isZero() bool {
	return k.base == 0 && len(k.pushed) == 0
}

func (k kittyStack) equal(other kittyStack) bool {
	if k.base != other.base || len(k.pushed) != len(other.pushed) {
		return false
	}
	for i := range k.pushed {
		if k.pushed[i] != other.pushed[i] {
			return false
		}
	}
	return true
}

func (k kittyStack) clone() kittyStack {
	if len(k.pushed) == 0 {
		return kittyStack{base: k.base}
	}
	cp := make([]uint8, len(k.pushed))
	copy(cp, k.pushed)
	return kittyStack{base: k.base, pushed: cp}
}

func (k *kittyStack) reset() {
	k.base = 0
	k.pushed = nil
}

func (k *kittyStack) push(flags int) {
	if flags < 0 {
		return
	}
	f := uint8(flags & 0x1f)
	if len(k.pushed) >= maxKittyStackDepth {
		copy(k.pushed, k.pushed[1:])
		k.pushed[len(k.pushed)-1] = f
		return
	}
	k.pushed = append(k.pushed, f)
}

func (k *kittyStack) pop(count int) {
	if count <= 0 {
		count = 1
	}
	if count <= len(k.pushed) {
		k.pushed = k.pushed[:len(k.pushed)-count]
		return
	}
	k.pushed = nil
	k.base = 0
}

func (k *kittyStack) set(flags, mode int) {
	if flags < 0 {
		return
	}
	f := uint8(flags & 0x1f)
	var dst *uint8
	if len(k.pushed) > 0 {
		dst = &k.pushed[len(k.pushed)-1]
	} else {
		dst = &k.base
	}
	switch mode {
	case 1:
		*dst = f
	case 2:
		*dst |= f
	case 3:
		*dst &^= f
	}
}

func (k kittyStack) writeRestore(b *bytes.Buffer) {
	if k.base != 0 {
		b.WriteString("\x1b[=")
		b.WriteString(strconv.Itoa(int(k.base)))
		b.WriteByte('u')
	}
	for _, f := range k.pushed {
		b.WriteString("\x1b[>")
		b.WriteString(strconv.Itoa(int(f)))
		b.WriteByte('u')
	}
}

type startupQuery struct {
	seq string
	at  time.Time
}

type inBandResize struct {
	rows, cols uint16
	hpx, wpx   uint16
	valid      bool
}

type terminalCaps struct {
	now              func() time.Time
	altScreen        bool
	mainKitty        kittyStack
	altKitty         kittyStack
	modifyOtherKeys  uint8
	appKeypad        bool
	cursorStyle      uint8
	inBandResize     bool
	inBandResizeGen  uint64
	lastInBandResize inBandResize
	osc5522Paste     bool
	title            string
	titleCmd         int
	hasTitle         bool
	cwd              string
	hasCWD           bool
	mainGraphics     bool
	altGraphics      bool
	hadResponder     bool
	startupOwner     *viewer
	startupQueries   []startupQuery
	startupBytes     int
	redrawNeeded     bool
}

type viewerCaps struct {
	mainKitty         kittyStack
	mainKittyRaw      bool
	mainKittyDesynced bool
	altKitty          kittyStack
	altKittyRaw       bool
	modifyOtherKeys   uint8
	appKeypad         bool
	cursorStyle       uint8
	inBandResize      bool
	inBandResizeGen   uint64
	osc5522Paste      bool
	title             string
	titleCmd          int
	hasTitle          bool
	cwd               string
	hasCWD            bool
	focusKnown        bool
	paste5522         osc5522Packet
	inOSC52           bool
	osc52Body         bool
	osc52Discard      bool
	osc52Esc          bool
	osc52Len          int
	osc52Buf          []byte
	nonVPBuf          []byte
	nonVPPasteStart   int
}

func (v *viewerCaps) resetTerminalState() {
	v.mainKitty.reset()
	v.mainKittyRaw = false
	v.mainKittyDesynced = false
	v.altKitty.reset()
	v.altKittyRaw = false
	v.modifyOtherKeys = 0
	v.appKeypad = false
	v.cursorStyle = 0
	v.inBandResize = false
	v.inBandResizeGen = 0
	v.osc5522Paste = false
	v.title = ""
	v.titleCmd = 0
	v.hasTitle = false
	v.cwd = ""
	v.hasCWD = false
}

func (v *viewerCaps) resetAltKitty() {
	v.altKitty.reset()
	v.altKittyRaw = false
}

func (v *viewerCaps) syncLivePrimary(c *terminalCaps) {
	if !v.mainKittyDesynced {
		v.mainKitty = c.mainKitty.clone()
		if !c.mainKitty.isZero() {
			v.mainKittyRaw = true
		}
	}
	if c.altScreen {
		v.altKitty = c.altKitty.clone()
		if !c.altKitty.isZero() {
			v.altKittyRaw = true
		}
	} else {
		v.altKitty.reset()
		v.altKittyRaw = false
	}
	v.modifyOtherKeys = c.modifyOtherKeys
	v.appKeypad = c.appKeypad
	v.cursorStyle = c.cursorStyle
	v.inBandResize = c.inBandResize
	v.inBandResizeGen = c.inBandResizeGen
	v.osc5522Paste = c.osc5522Paste
	v.title = c.title
	v.titleCmd = c.titleCmd
	v.hasTitle = c.hasTitle
	v.cwd = c.cwd
	v.hasCWD = c.hasCWD
}

func (c *terminalCaps) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *terminalCaps) activeKitty() *kittyStack {
	if c.altScreen {
		return &c.altKitty
	}
	return &c.mainKitty
}

func (c *terminalCaps) hasActiveGraphics() bool {
	if c.altScreen {
		return c.altGraphics
	}
	return c.mainGraphics
}

func (c *terminalCaps) setAlt(on bool) {
	if on == c.altScreen {
		return
	}
	c.altScreen = on
	c.altKitty.reset()
	c.altGraphics = false
}

func (c *terminalCaps) fullReset() {
	c.altScreen = false
	c.mainKitty.reset()
	c.altKitty.reset()
	c.modifyOtherKeys = 0
	c.appKeypad = false
	c.cursorStyle = 0
	c.inBandResize = false
	c.lastInBandResize = inBandResize{}
	c.osc5522Paste = false
	c.title = ""
	c.titleCmd = 0
	c.hasTitle = false
	c.cwd = ""
	c.hasCWD = false
	c.mainGraphics = false
	c.altGraphics = false
	c.discardStartupQueries()
}

func (c *terminalCaps) softReset() {
	c.activeKitty().reset()
	c.modifyOtherKeys = 0
	c.appKeypad = false
	c.cursorStyle = 0
	c.inBandResize = false
	c.lastInBandResize = inBandResize{}
	c.osc5522Paste = false
}

func (c *terminalCaps) clearActiveGraphics() {
	if c.altScreen {
		c.altGraphics = false
		return
	}
	c.mainGraphics = false
}

func (c *terminalCaps) markActiveGraphics() {
	if c.altScreen {
		c.altGraphics = true
		return
	}
	c.mainGraphics = true
}

func (c *terminalCaps) canBufferStartupQuery(hasViewers bool) bool {
	if !hasViewers {
		return !c.hadResponder
	}
	return c.startupOwner != nil && c.startupOwner.pending
}

func (c *terminalCaps) recordStartupQuery(seq string, hasViewers bool) {
	if seq == "" || !c.canBufferStartupQuery(hasViewers) || len(seq) > maxStartupQueryBytes {
		return
	}
	now := c.clock()
	c.pruneStartupQueries(now)
	for i := range c.startupQueries {
		if c.startupQueries[i].seq == seq {
			c.startupQueries = append(c.startupQueries[:i], c.startupQueries[i+1:]...)
			c.startupQueries = append(c.startupQueries, startupQuery{seq: seq, at: now})
			return
		}
	}
	for len(c.startupQueries) >= maxStartupQueries || c.startupBytes+len(seq) > maxStartupQueryBytes {
		if len(c.startupQueries) == 0 {
			return
		}
		c.startupBytes -= len(c.startupQueries[0].seq)
		c.startupQueries = c.startupQueries[1:]
	}
	c.startupQueries = append(c.startupQueries, startupQuery{seq: seq, at: now})
	c.startupBytes += len(seq)
}

func (c *terminalCaps) pruneStartupQueries(now time.Time) {
	if len(c.startupQueries) == 0 {
		return
	}
	kept := c.startupQueries[:0]
	total := 0
	for _, q := range c.startupQueries {
		if now.Sub(q.at) <= startupQueryTTL {
			kept = append(kept, q)
			total += len(q.seq)
		}
	}
	c.startupQueries = kept
	c.startupBytes = total
}

func (c *terminalCaps) claimFirstResponder(v *viewer) {
	if c.hadResponder {
		return
	}
	c.hadResponder = true
	if v != nil && v.viewport && len(c.startupQueries) > 0 {
		c.startupOwner = v
		return
	}
	c.discardStartupQueries()
}

func (c *terminalCaps) discardStartupQueries() {
	c.startupOwner = nil
	c.startupQueries = nil
	c.startupBytes = 0
}

func (c *terminalCaps) drainStartupQueries(v *viewer) string {
	if c.startupOwner == nil || c.startupOwner != v {
		return ""
	}
	c.pruneStartupQueries(c.clock())
	if len(c.startupQueries) == 0 {
		c.discardStartupQueries()
		return ""
	}
	var out strings.Builder
	for _, q := range c.startupQueries {
		out.WriteString(q.seq)
	}
	c.discardStartupQueries()
	return out.String()
}

func (c *terminalCaps) handleEsc(cmd ansi.Cmd) {
	if cmd.Prefix() != 0 || cmd.Intermediate() != 0 {
		return
	}
	switch cmd.Final() {
	case 'c':
		c.fullReset()
	case '=':
		c.appKeypad = true
	case '>':
		c.appKeypad = false
	}
}

func (c *terminalCaps) handleCsi(cmd ansi.Cmd, params ansi.Params, hasViewers bool) {
	prefix, inter, final := cmd.Prefix(), cmd.Intermediate(), cmd.Final()
	switch {
	case prefix == 0 && inter == '!' && final == 'p':
		c.softReset()
		return
	case prefix == '?' && inter == 0 && (final == 'h' || final == 'l'):
		on := final == 'h'
		for _, raw := range params {
			if raw.HasMore() {
				continue
			}
			p := raw.Param(-1)
			if p < 0 {
				continue
			}
			switch ansi.DECMode(p) {
			case ansi.DECMode(47), ansi.DECMode(1047), ansi.DECMode(1049):
				c.setAlt(on)
			case modeInBandResize:
				if on {
					if !c.inBandResize {
						c.inBandResize = true
						c.inBandResizeGen++
						c.lastInBandResize = inBandResize{}
					}
				} else {
					c.inBandResize = false
					c.lastInBandResize = inBandResize{}
				}
			case modeOSC5522Paste:
				c.osc5522Paste = on
			}
		}
		return
	case prefix == 0 && inter == ' ' && final == 'q':
		if len(params) > 1 {
			return
		}
		ps, _, _ := params.Param(0, 0)
		if ps >= 0 && ps <= 6 {
			c.cursorStyle = uint8(ps)
		}
		return
	case prefix == '>' && inter == 0 && final == 'u':
		if len(params) > 1 || (len(params) == 1 && params[0].HasMore()) {
			return
		}
		flags, _, _ := params.Param(0, 0)
		c.activeKitty().push(flags)
		return
	case prefix == '<' && inter == 0 && final == 'u':
		if len(params) > 1 || (len(params) == 1 && params[0].HasMore()) {
			return
		}
		count, _, _ := params.Param(0, 1)
		c.activeKitty().pop(count)
		return
	case prefix == '=' && inter == 0 && final == 'u':
		if len(params) > 2 || (len(params) >= 1 && params[0].HasMore()) || (len(params) == 2 && params[1].HasMore()) {
			return
		}
		flags, _, _ := params.Param(0, 0)
		mode, _, _ := params.Param(1, 1)
		if mode >= 1 && mode <= 3 {
			c.activeKitty().set(flags, mode)
		}
		return
	case prefix == '?' && inter == 0 && final == 'u':
		if len(params) == 0 {
			c.recordStartupQuery("\x1b[?u", hasViewers)
		}
		return
	case prefix == '>' && inter == 0 && final == 'm':
		if len(params) == 0 {
			c.modifyOtherKeys = 0
			return
		}
		if params[0].HasMore() {
			return
		}
		res, _, _ := params.Param(0, -1)
		if res != 4 {
			return
		}
		if len(params) == 1 {
			c.modifyOtherKeys = 0
			return
		}
		if len(params) == 2 && !params[1].HasMore() {
			val, _, _ := params.Param(1, 0)
			if val >= 0 && val <= 2 {
				c.modifyOtherKeys = uint8(val)
			}
		}
		return
	case prefix == '?' && inter == 0 && final == 'm':
		if len(params) == 1 && !params[0].HasMore() {
			if p, _, _ := params.Param(0, -1); p == 4 {
				c.recordStartupQuery("\x1b[?4m", hasViewers)
			}
		}
		return
	case prefix == 0 && inter == 0 && final == 'J':
		if n, _, _ := params.Param(0, 0); n == 2 || n == 3 {
			c.clearActiveGraphics()
		}
		return
	}
	if seq, ok := canonicalCSIStartupQuery(cmd, params); ok {
		c.recordStartupQuery(seq, hasViewers)
	}
}

func canonicalCSIStartupQuery(cmd ansi.Cmd, params ansi.Params) (string, bool) {
	prefix, inter, final := cmd.Prefix(), cmd.Intermediate(), cmd.Final()
	if len(params) > 1 || (len(params) == 1 && params[0].HasMore()) {
		return "", false
	}
	p0, _, has0 := params.Param(0, 0)
	switch {
	case inter == 0 && final == 'c' && (!has0 || p0 == 0):
		switch prefix {
		case 0:
			return "\x1b[c", true
		case '>':
			return "\x1b[>c", true
		case '=':
			return "\x1b[=c", true
		}
	case prefix == '>' && inter == 0 && final == 'q' && (!has0 || p0 == 0):
		return "\x1b[>q", true
	case prefix == 0 && inter == 0 && final == 'n' && has0 && (p0 == 5 || p0 == 6):
		return "\x1b[" + strconv.Itoa(p0) + "n", true
	case prefix == '?' && inter == 0 && final == 'n' && has0 && (p0 == 6 || p0 == 996):
		return "\x1b[?" + strconv.Itoa(p0) + "n", true
	case (prefix == 0 || prefix == '?') && inter == '$' && final == 'p' && has0 && p0 > 0 && p0 <= 65535:
		if prefix == '?' {
			return "\x1b[?" + strconv.Itoa(p0) + "$p", true
		}
		return "\x1b[" + strconv.Itoa(p0) + "$p", true
	case prefix == 0 && inter == 0 && final == 't' && has0 && (p0 == 14 || p0 == 16 || p0 == 18):
		return "\x1b[" + strconv.Itoa(p0) + "t", true
	}
	return "", false
}

func sanitizeTitle(payload []byte) (string, bool) {
	if len(payload) > maxTitleBytes || !utf8.Valid(payload) {
		return "", false
	}
	s := string(payload)
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", false
	}
	return s, true
}

func sanitizeOSC7(payload []byte) (string, bool) {
	if len(payload) == 0 || len(payload) > maxCWDBytes || !utf8.Valid(payload) {
		return "", false
	}
	s := string(payload)
	if !strings.HasPrefix(s, "file://") {
		return "", false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", false
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "file" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	if !strings.HasPrefix(u.Path, "/") {
		return "", false
	}
	for i := 0; i < len(u.Host); i++ {
		ch := u.Host[i]
		ok := ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '.' || ch == '-' || ch == '_'
		if !ok {
			return "", false
		}
	}
	return s, true
}

func (c *terminalCaps) handleOsc(cmd int, data []byte, hasViewers bool) {
	if len(data) >= capsMaxDataSize-1 {
		return
	}
	_, payload, ok := bytes.Cut(data, []byte{';'})
	if !ok {
		return
	}
	switch cmd {
	case 0, 2:
		if title, ok := sanitizeTitle(payload); ok {
			c.title = title
			c.titleCmd = cmd
			c.hasTitle = true
		}
	case 7:
		if uri, ok := sanitizeOSC7(payload); ok {
			c.cwd = uri
			c.hasCWD = true
		}
	case 10, 11, 12:
		if len(payload) == 1 && payload[0] == '?' {
			c.recordStartupQuery("\x1b]"+strconv.Itoa(cmd)+";?\x1b\\", hasViewers)
		}
	case 4:
		idxBytes, rest, ok := bytes.Cut(payload, []byte{';'})
		if !ok || len(rest) != 1 || rest[0] != '?' {
			return
		}
		if idx, ok := parseUintField(idxBytes, 255); ok {
			c.recordStartupQuery("\x1b]4;"+strconv.Itoa(idx)+";?\x1b\\", hasViewers)
		}
	}
}

func (c *terminalCaps) handleDcs(cmd ansi.Cmd, _ ansi.Params, data []byte, hasViewers bool) {
	prefix, inter, final := cmd.Prefix(), cmd.Intermediate(), cmd.Final()
	if prefix == 0 && inter == 0 && final == 'q' {
		c.markActiveGraphics()
		return
	}
	if len(data) == 0 || len(data) >= capsMaxDataSize-1 || !c.canBufferStartupQuery(hasViewers) {
		return
	}
	switch {
	case prefix == 0 && inter == '+' && final == 'q':
		if len(data) > 256 || !isValidXTGetTCapPayload(data) {
			return
		}
		c.recordStartupQuery("\x1bP+q"+string(data)+"\x1b\\", hasViewers)
	case prefix == 0 && inter == '$' && final == 'q':
		if len(data) > 16 || !isPrintableASCII(data) {
			return
		}
		c.recordStartupQuery("\x1bP$q"+string(data)+"\x1b\\", hasViewers)
	}
}

func isPrintableASCII(b []byte) bool {
	for _, ch := range b {
		if ch < 0x20 || ch > 0x7e {
			return false
		}
	}
	return len(b) > 0
}

func isValidXTGetTCapPayload(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	partLen := 0
	for _, ch := range b {
		switch {
		case ch >= '0' && ch <= '9', ch >= 'a' && ch <= 'f', ch >= 'A' && ch <= 'F':
			partLen++
		case ch == ';':
			if partLen == 0 || partLen%2 != 0 {
				return false
			}
			partLen = 0
		default:
			return false
		}
	}
	return partLen > 0 && partLen%2 == 0
}

func (c *terminalCaps) handleApc(data []byte, hasViewers bool) {
	if len(data) < 2 || data[0] != 'G' {
		return
	}
	hdr := data[1:]
	if i := bytes.IndexByte(hdr, ';'); i >= 0 {
		hdr = hdr[:i]
	}
	var action, del, medium string
	for len(hdr) > 0 {
		part := hdr
		if i := bytes.IndexByte(hdr, ','); i >= 0 {
			part = hdr[:i]
			hdr = hdr[i+1:]
		} else {
			hdr = nil
		}
		k, v, ok := bytes.Cut(part, []byte{'='})
		if !ok {
			continue
		}
		switch string(k) {
		case "a":
			action = string(v)
		case "d":
			del = string(v)
		case "t":
			medium = string(v)
		}
	}
	switch action {
	case "q":
		// Only buffer small direct inline capability queries, never file/shm probes.
		if len(data) <= 128 && len(data) < capsMaxDataSize-1 && (medium == "" || medium == "d") && isPrintableASCII(data) {
			c.recordStartupQuery("\x1b_"+string(data)+"\x1b\\", hasViewers)
		}
	case "d":
		if del == "" || del == "a" || del == "A" {
			c.clearActiveGraphics()
		}
	case "T", "p", "f":
		c.markActiveGraphics()
	}
}

// emitMainKittyBeforeAlt restores the harness's main-screen Kitty keyboard
// stack on a viewer's main screen right before switching it into alternate
// screen (?1049h), so a subsequent raw ?1049l exit lands on the right stack.
func (d *display) emitMainKittyBeforeAlt(b *bytes.Buffer, v *viewer) {
	if v.caps.mainKitty.equal(d.caps.mainKitty) && !v.caps.mainKittyRaw && !v.caps.mainKittyDesynced {
		return
	}
	if !v.caps.mainKitty.isZero() || v.caps.mainKittyRaw || v.caps.mainKittyDesynced {
		b.WriteString(kittyStackResetSeq)
	}
	d.caps.mainKitty.writeRestore(b)
	v.caps.mainKitty = d.caps.mainKitty.clone()
	v.caps.mainKittyRaw = false
	v.caps.mainKittyDesynced = false
}

// appendMainKittyIfDesynced reconciles a live primary's main-screen Kitty
// stack at ground state after exiting alt screen when mainKitty diverged while
// this viewer stayed on alt screen (e.g. during scrollback or deferral).
func (d *display) appendMainKittyIfDesynced(raw []byte, v *viewer) []byte {
	if !v.caps.mainKittyDesynced {
		return raw
	}
	var b bytes.Buffer
	b.WriteString(kittyStackResetSeq)
	d.caps.mainKitty.writeRestore(&b)
	raw = append(raw, b.Bytes()...)
	v.caps.mainKitty = d.caps.mainKitty.clone()
	v.caps.mainKittyRaw = false
	v.caps.mainKittyDesynced = false
	return raw
}

// emitTerminalCaps writes tracked keyboard, keypad, cursor style, primary-only
// DEC ?2048 / OSC 5522 modes, and safe title/CWD metadata into a paint buffer.
func (d *display) emitTerminalCaps(b *bytes.Buffer, v *viewer, full bool) {
	primary := len(d.viewers) > 0 && d.viewers[0] == v
	wantKitty := d.caps.activeKitty()
	curKitty, curRaw := &v.caps.mainKitty, &v.caps.mainKittyRaw
	if v.alt {
		curKitty, curRaw = &v.caps.altKitty, &v.caps.altKittyRaw
		if !v.caps.mainKitty.equal(d.caps.mainKitty) {
			v.caps.mainKittyDesynced = true
		}
	} else {
		v.caps.mainKittyDesynced = false
	}

	needKitty := !curKitty.equal(*wantKitty) || *curRaw || (full && !wantKitty.isZero())
	if primary {
		needKitty = !curKitty.isZero() || *curRaw || !wantKitty.isZero()
	}
	if needKitty {
		if !curKitty.isZero() || *curRaw {
			b.WriteString(kittyStackResetSeq)
		}
		wantKitty.writeRestore(b)
		*curKitty = wantKitty.clone()
		*curRaw = false
	}
	if v.caps.modifyOtherKeys != d.caps.modifyOtherKeys || (full && d.caps.modifyOtherKeys != 0) {
		b.WriteString("\x1b[>4;" + strconv.Itoa(int(d.caps.modifyOtherKeys)) + "m")
		v.caps.modifyOtherKeys = d.caps.modifyOtherKeys
	}
	if v.caps.appKeypad != d.caps.appKeypad || (full && d.caps.appKeypad) {
		if d.caps.appKeypad {
			b.WriteString("\x1b=")
		} else {
			b.WriteString("\x1b>")
		}
		v.caps.appKeypad = d.caps.appKeypad
	}
	if v.caps.cursorStyle != d.caps.cursorStyle || (full && d.caps.cursorStyle != 0) {
		b.WriteString("\x1b[" + strconv.Itoa(int(d.caps.cursorStyle)) + " q")
		v.caps.cursorStyle = d.caps.cursorStyle
	}
	// Invalidate cached in-band dimensions when the live PTY grid size changed
	// (e.g. while a non-?2048 viewer held ownership) so a returning ?2048 viewer
	// delivers its fresh report once.
	if primary && d.caps.lastInBandResize.valid &&
		(int(d.caps.lastInBandResize.cols) != d.vt.Width() || int(d.caps.lastInBandResize.rows) != d.vt.Height()) {
		d.caps.lastInBandResize = inBandResize{}
	}
	// DEC ?2048 in-band resize notifications belong to the live primary owner
	// only; disable on passive/demoted views and avoid redundant re-enables.
	want2048 := primary && d.caps.inBandResize
	if want2048 {
		if !v.caps.inBandResize || v.caps.inBandResizeGen != d.caps.inBandResizeGen {
			b.WriteString("\x1b[?2048h")
			v.caps.inBandResize = true
			v.caps.inBandResizeGen = d.caps.inBandResizeGen
		}
	} else if v.caps.inBandResize {
		b.WriteString("\x1b[?2048l")
		v.caps.inBandResize = false
		v.caps.inBandResizeGen = 0
	}
	// OSC 5522 automatic paste requires the raw responder; disable on passive views.
	want5522 := primary && d.caps.osc5522Paste
	if want5522 {
		b.WriteString("\x1b[?5522h")
		v.caps.osc5522Paste = true
	} else if v.caps.osc5522Paste {
		b.WriteString("\x1b[?5522l")
		v.caps.osc5522Paste = false
	}
	if d.caps.hasTitle {
		cmd := d.caps.titleCmd
		if cmd != 0 {
			cmd = 2
		}
		changed := v.caps.title != d.caps.title || v.caps.titleCmd != cmd || !v.caps.hasTitle
		if (changed || full) && (d.caps.title != "" || v.caps.title != "") {
			b.WriteString("\x1b]" + strconv.Itoa(cmd) + ";" + d.caps.title + "\x1b\\")
			v.caps.title = d.caps.title
			v.caps.titleCmd = cmd
			v.caps.hasTitle = true
		}
	} else if v.caps.title != "" {
		b.WriteString("\x1b]2;\x1b\\")
		v.caps.title = ""
		v.caps.titleCmd = 0
		v.caps.hasTitle = false
	}
	if d.caps.hasCWD && (v.caps.cwd != d.caps.cwd || !v.caps.hasCWD || full) {
		b.WriteString("\x1b]7;" + d.caps.cwd + "\x1b\\")
		v.caps.cwd = d.caps.cwd
		v.caps.hasCWD = true
	}
}

func (d *display) appendStartupQueries(b *bytes.Buffer, v *viewer, full bool) {
	if !full || !v.viewport || len(d.viewers) == 0 || d.viewers[0] != v || d.syncing || d.boundary.State() != parser.GroundState {
		return
	}
	if q := d.caps.drainStartupQueries(v); q != "" {
		b.WriteString(q)
	}
}

func (d *display) discardStartupQueries() {
	d.Lock()
	defer d.Unlock()
	d.caps.discardStartupQueries()
}

func (d *display) takeGraphicsRedraw(v *viewer) bool {
	d.Lock()
	defer d.Unlock()
	if !d.caps.redrawNeeded {
		return false
	}
	if v != nil && (len(d.viewers) == 0 || d.viewers[0] != v || !v.viewport || v.history != nil) {
		return false
	}
	d.caps.redrawNeeded = false
	return d.caps.hasActiveGraphics()
}

func (d *display) markGraphicsRedrawLocked(v *viewer) {
	if v != nil && v.viewport && v.history == nil && len(d.viewers) > 0 && d.viewers[0] == v && d.caps.hasActiveGraphics() {
		d.caps.redrawNeeded = true
	}
}

// requestNativeRedraw sends a rate-limited SIGWINCH to the verified foreground
// harness process group so non-replayable Kitty/Sixel graphics can be redrawn
// natively without injecting keystrokes or resizing the PTY.
func (s *supervisor) requestNativeRedraw() {
	if s.master == nil || s.info.PID <= 1 {
		return
	}
	select {
	case <-s.exited:
		return
	default:
	}
	now := time.Now()
	if !s.lastGraphicsRedraw.IsZero() && now.Sub(s.lastGraphicsRedraw) < graphicsRedrawCooldown {
		return
	}
	pgrp, err := unix.IoctlGetInt(int(s.master.Fd()), unix.TIOCGPGRP)
	if err != nil || pgrp <= 0 || pgrp != s.info.PID {
		return
	}
	if unix.Kill(-pgrp, unix.SIGWINCH) == nil {
		s.lastGraphicsRedraw = now
	}
}

// leaveSync removes a viewer, runs disconnect promotion, and returns any focus
// transition to write to the harness PTY (outside d.Lock) plus whether the
// promoted primary needs a native graphics redraw.
func (d *display) leaveSync(v *viewer, master *os.File) (focusSeq []byte, redraw bool) {
	d.Lock()
	defer d.Unlock()
	i := slices.Index(d.viewers, v)
	if i == -1 {
		return nil, false
	}
	if d.caps.startupOwner == v {
		d.caps.discardStartupQueries()
	}
	v.out.finish()
	if d.active == v {
		d.active = nil
	}
	d.viewers = slices.Delete(d.viewers, i, i+1)
	if j := slices.Index(d.physical, v); j >= 0 {
		d.physical = slices.Delete(d.physical, j, j+1)
	}
	if i != 0 {
		if v.focused && d.appFocusMode && d.appFocus == 1 && !d.anyPhysicalFocusedLocked() {
			if len(d.viewers) > 0 && d.viewers[0].caps.focusKnown && !d.viewers[0].focused {
				d.appFocus = -1
				return []byte("\x1b[O"), false
			}
			d.appFocus = 0
		}
		return nil, false
	}
	prevFocus := d.appFocus
	if len(d.viewers) == 0 {
		if d.appFocusMode && prevFocus == 1 {
			d.appFocus = -1
			return []byte("\x1b[O"), false
		}
		d.appFocus = 0
		return nil, false
	}
	oldW, oldH := d.vt.Width(), d.vt.Height()
	if err := d.layout(master, nil, true, false); err != nil {
		d.viewers[0].conn.Close()
		d.appFocus = 0
		return nil, false
	}
	promoted := d.viewers[0]
	if d.appFocusMode {
		switch {
		case promoted.focused:
			d.appFocus = 1
			if prevFocus != 1 {
				focusSeq = []byte("\x1b[I")
			}
		case promoted.caps.focusKnown && !promoted.focused:
			d.appFocus = -1
			if prevFocus != -1 {
				focusSeq = []byte("\x1b[O")
			}
		default:
			d.appFocus = 0
		}
	} else {
		d.appFocus = 0
	}
	sameSize := d.vt.Width() == oldW && d.vt.Height() == oldH
	if sameSize && promoted.viewport && promoted.history == nil && d.caps.hasActiveGraphics() {
		redraw = true
	}
	return focusSeq, redraw
}

// promotionFocusSeqLocked returns \x1b[I when ownership transfers to a viewer
// that is already focused (or lacks DEC ?1004 focus reporting, such as tmux
// with focus-events off) while the harness requested ?1004h and is not yet
// marked focused.
func (d *display) promotionFocusSeqLocked(v *viewer) []byte {
	if !d.appFocusMode || len(d.viewers) == 0 || d.viewers[0] != v {
		return nil
	}
	if d.appFocus != 1 && (v.focused || !v.caps.focusKnown) {
		d.appFocus = 1
		return []byte("\x1b[I")
	}
	return nil
}

type kittyKey struct {
	code  int
	mods  int
	event int
}

const (
	kittyModShift = 1 << 0
	kittyModCtrl  = 1 << 2
	kittyModCaps  = 1 << 6
	kittyModNum   = 1 << 7
)

func parseKittyCodeList(b []byte, maxParts int) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	parts := 0
	first := 0
	for len(b) > 0 {
		var part []byte
		if i := bytes.IndexByte(b, ':'); i >= 0 {
			part = b[:i]
			b = b[i+1:]
		} else {
			part = b
			b = nil
		}
		parts++
		if parts > maxParts {
			return 0, false
		}
		if parts == 1 {
			v, ok := parseUintField(part, 0x10ffff)
			if !ok {
				return 0, false
			}
			first = v
		} else if len(part) > 0 {
			if _, ok := parseUintField(part, 0x10ffff); !ok {
				return 0, false
			}
		}
	}
	return first, true
}

func parseKittyModsEvent(b []byte) (mods, event int, ok bool) {
	if len(b) == 0 {
		return 1, 1, true
	}
	modsBytes, evBytes, hasEv := bytes.Cut(b, []byte{':'})
	if hasEv && bytes.IndexByte(evBytes, ':') >= 0 {
		return 0, 0, false
	}
	mods = 1
	if len(modsBytes) > 0 {
		m, valid := parseUintField(modsBytes, 256)
		if !valid || m < 1 {
			return 0, 0, false
		}
		mods = m
	}
	event = 1
	if hasEv && len(evBytes) > 0 {
		ev, valid := parseUintField(evBytes, 3)
		if !valid || ev < 1 {
			return 0, 0, false
		}
		event = ev
	}
	return mods, event, true
}

// parseKittyCSIu parses CSI code[:shifted[:base]][;mods[:event][;text...]]u.
func parseKittyCSIu(key []byte) (kittyKey, bool) {
	if len(key) < 4 || len(key) > 64 || key[0] != 0x1b || key[1] != '[' || key[len(key)-1] != 'u' {
		return kittyKey{}, false
	}
	body := key[2 : len(key)-1]
	if len(body) == 0 || body[0] < '0' || body[0] > '9' {
		return kittyKey{}, false
	}
	codePart, rest, hasSemi := bytes.Cut(body, []byte{';'})
	code, ok := parseKittyCodeList(codePart, 3)
	if !ok {
		return kittyKey{}, false
	}
	mods, event := 1, 1
	if hasSemi {
		modPart, textPart, hasText := bytes.Cut(rest, []byte{';'})
		if hasText && bytes.IndexByte(textPart, ';') >= 0 {
			return kittyKey{}, false
		}
		var valid bool
		mods, event, valid = parseKittyModsEvent(modPart)
		if !valid {
			return kittyKey{}, false
		}
		if hasText {
			if len(textPart) == 0 {
				return kittyKey{}, false
			}
			for len(textPart) > 0 {
				var cp []byte
				if i := bytes.IndexByte(textPart, ':'); i >= 0 {
					cp = textPart[:i]
					textPart = textPart[i+1:]
				} else {
					cp = textPart
					textPart = nil
				}
				if _, ok := parseUintField(cp, 0x10ffff); !ok {
					return kittyKey{}, false
				}
			}
		}
	}
	return kittyKey{code: code, mods: mods, event: event}, true
}

// parseKittyFuncKey parses CSI num;mods[:event](~|A..Z).
func parseKittyFuncKey(key []byte) (code, mods, event int, final byte, ok bool) {
	if len(key) < 6 || len(key) > 32 || key[0] != 0x1b || key[1] != '[' {
		return 0, 0, 0, 0, false
	}
	final = key[len(key)-1]
	if final != '~' && (final < 'A' || final > 'Z') {
		return 0, 0, 0, 0, false
	}
	body := key[2 : len(key)-1]
	codePart, modPart, hasSemi := bytes.Cut(body, []byte{';'})
	if !hasSemi || bytes.IndexByte(modPart, ';') >= 0 {
		return 0, 0, 0, 0, false
	}
	code, ok = parseUintField(codePart, 65535)
	if !ok {
		return 0, 0, 0, 0, false
	}
	mods, event, ok = parseKittyModsEvent(modPart)
	if !ok {
		return 0, 0, 0, 0, false
	}
	return code, mods, event, final, true
}

func isKittyModifierCode(code int) bool {
	return (code >= 57358 && code <= 57360) || (code >= 57441 && code <= 57454)
}

// isKittyPassiveKey reports whether key is a Kitty bare modifier event
// (Shift/Ctrl/Alt/Super/Lock press/repeat/release) or a Kitty key-release
// event (:3) that carries no new text or intentional focus change.
func isKittyPassiveKey(key []byte) bool {
	if k, ok := parseKittyCSIu(key); ok {
		return k.event == 3 || isKittyModifierCode(k.code)
	}
	if _, _, event, _, ok := parseKittyFuncKey(key); ok {
		return event == 3
	}
	return false
}

func classifyKittyPassiveKey(b []byte) escClass {
	if len(b) < 3 || b[0] != 0x1b || b[1] != '[' || b[2] < '0' || b[2] > '9' {
		return escReject
	}
	if isKittyPassiveKey(b) {
		return escPassiveKey
	}
	if len(b) >= 64 {
		return escReject
	}
	semis := 0
	for i := 2; i < len(b); i++ {
		c := b[i]
		switch {
		case c >= '0' && c <= '9', c == ':':
		case c == ';':
			semis++
			if semis > 2 {
				return escReject
			}
		default:
			return escReject
		}
	}
	return escPrefix
}

// isKittyPrefixEvent reports whether key is a Kitty release of the Ctrl-s
// prefix (s or left/right Ctrl) or a bare left/right Ctrl press/repeat while
// waiting for the chord suffix (including Ctrl-s, release, Ctrl-s under flag 8).
func isKittyPrefixEvent(prefix string, key []byte) bool {
	if !strings.HasPrefix(prefix, "\x1b[") {
		return false
	}
	k, ok := parseKittyCSIu(key)
	if !ok {
		return false
	}
	if k.event == 3 {
		return k.code == 115 || k.code == 57442 || k.code == 57448
	}
	if k.code == 57442 || k.code == 57448 {
		modBits := max(0, k.mods-1)
		return modBits&^(kittyModCtrl|kittyModCaps|kittyModNum) == 0
	}
	return false
}

// matchShortcutKey normalizes legacy, modifyOtherKeys, and Kitty keyboard
// press encodings (including alternate keys, associated text, and lock
// modifiers) for AX's local viewer shortcuts (Ctrl-], Ctrl-s, a, w).
func matchShortcutKey(key []byte) string {
	switch string(key) {
	case "\x1d", "\x1b[27;5;93~":
		return "ctrl+]"
	case "\x13", "\x1b[27;5;115~":
		return "ctrl+s"
	case "a":
		return "a"
	case "w":
		return "w"
	}
	k, ok := parseKittyCSIu(key)
	if !ok || k.event != 1 {
		return ""
	}
	modBits := max(0, k.mods-1)
	switch k.code {
	case 93:
		if modBits&^(kittyModCaps|kittyModNum) == kittyModCtrl {
			return "ctrl+]"
		}
	case 115:
		if modBits&^(kittyModCaps|kittyModNum) == kittyModCtrl {
			return "ctrl+s"
		}
	case 97:
		if modBits&^kittyModNum == 0 {
			return "a"
		}
	case 119:
		if modBits&^kittyModNum == 0 {
			return "w"
		}
	}
	return ""
}

// matchViewportScrollKey matches Shift-PgUp, Shift-PgDn, and Shift-End across
// xterm, VT220/rxvt, and Kitty event-type/lock-modifier encodings.
func matchViewportScrollKey(key []byte) (action string, release bool) {
	code, mods, event, final, ok := parseKittyFuncKey(key)
	if !ok {
		return "", false
	}
	modBits := max(0, mods-1)
	if modBits&^(kittyModCaps|kittyModNum) != kittyModShift {
		return "", false
	}
	switch {
	case final == '~' && code == 5:
		return "up", event == 3
	case final == '~' && code == 6:
		return "down", event == 3
	case (final == 'F' && code == 1) || (final == '~' && (code == 4 || code == 8)):
		return "live", event == 3
	default:
		return "", false
	}
}

// --- Extended terminal protocol reply classifiers ---

var (
	osc5522Header = []byte("5522;")
	osc52Header   = []byte("52;")
)

func isOSC52SelectionByte(b byte) bool {
	return b == 'c' || b == 'p' || b == 'q' || b == 's' || (b >= '0' && b <= '7')
}

func isBase64Byte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '+' || b == '/' || b == '='
}

// classifyOSC52 recognizes terminal OSC 52 introducers (ESC ] 52 ;) so the
// streaming parser can buffer valid bounded base64 replies atomically and
// discard malformed, query, or over-limit OSC 52 sequences without leaking
// bytes as user input.
func classifyOSC52(b []byte) escClass {
	rest := b[2:]
	if len(rest) < len(osc52Header) {
		if bytes.HasPrefix(osc52Header, rest) {
			return escPrefix
		}
		return escReject
	}
	if !bytes.HasPrefix(rest, osc52Header) {
		return escReject
	}
	body := rest[len(osc52Header):]
	if len(body) == 0 {
		return escOSC52DataStart
	}
	semiIdx := -1
	for i := 0; i < len(body); i++ {
		ch := body[i]
		if ch == ';' {
			semiIdx = i
			break
		}
		if i >= 16 || !isOSC52SelectionByte(ch) {
			return escReject
		}
	}
	if semiIdx < 0 {
		return escPrefix
	}
	payload := body[semiIdx+1:]
	if len(payload) == 0 {
		return escPrefix
	}
	for i := 0; i < len(payload); i++ {
		ch := payload[i]
		if ch == 0x07 {
			if i == len(payload)-1 {
				return escOSC52DataComplete
			}
			return escReject
		}
		if ch == 0x1b {
			if i == len(payload)-1 {
				return escPrefix
			}
			if i == len(payload)-2 && payload[i+1] == '\\' {
				return escOSC52DataComplete
			}
			return escReject
		}
		if !isBase64Byte(ch) {
			return escReject
		}
	}
	return escOSC52DataStart
}

func classifyKittyGraphicsReply(b []byte) escClass {
	if len(b) == 2 {
		return escPrefix
	}
	if b[2] != 'G' {
		return escReject
	}
	sawSemi := false
	for i := 3; i < len(b); i++ {
		if b[i] == 0x1b {
			if i == len(b)-1 {
				return escPrefix
			}
			if i == len(b)-2 && b[i+1] == '\\' && sawSemi {
				return escProtocolReply
			}
			return escReject
		}
		if b[i] < 0x20 || b[i] > 0x7e {
			return escReject
		}
		if b[i] == ';' {
			sawSemi = true
		}
	}
	return escPrefix
}

// Keep the entire reply on its originating viewer. Once rejected, drain
// through BEL/ST without retaining bytes or interpreting them as keystrokes.
type osc5522Packet struct {
	buf     []byte
	dataAt  int
	escape  byte
	active  bool
	discard bool
}

const osc5522Start = "\x1b]5522;"

func (p *osc5522Packet) drop() {
	p.discard = true
	p.buf = nil
}

func (p *osc5522Packet) begin() {
	p.active = true
	if !p.discard {
		p.buf = append(p.buf, osc5522Start...)
	}
}

// feed returns a complete clipboard packet, a status reply, or an
// independently framed focus event interrupting an unfinished packet.
func (p *osc5522Packet) feed(b byte) (tok viewportToken) {
	if b == '\a' || p.escape == 0x1b && b == '\\' {
		if !p.discard && (p.escape == 0 || b == '\\') {
			if b == '\\' {
				p.buf = append(p.buf, 0x1b)
			}
			p.buf = append(p.buf, b)
			switch classifyOSC5522(p.buf) {
			case escProtocolReply:
				tok = viewportToken{kind: tokenReply, data: p.buf}
			case escOSC5522DataComplete:
				tok = viewportToken{kind: tokenOSC5522Data, data: p.buf}
			}
		}
		*p = osc5522Packet{}
		return tok
	}
	if p.escape != 0 {
		prev := p.escape
		p.escape = 0
		p.drop()
		switch {
		case prev == 0x1b && b == '[':
			p.escape = '['
		case prev == '[' && b == 'I':
			tok.kind = tokenFocusIn
		case prev == '[' && b == 'O':
			tok.kind = tokenFocusOut
		case b == 0x1b:
			p.escape = b
		}
		return tok
	}
	if b == 0x1b {
		p.escape = b
		return tok
	}
	if p.discard {
		return tok
	}
	if p.dataAt == 0 {
		if len(p.buf) >= maxEscBuf-2 || b < 0x20 || b > 0x7e {
			p.drop()
			return tok
		}
		if b == ';' {
			p.dataAt = len(p.buf) + 1
		}
	} else if len(p.buf)-p.dataAt >= maxOSC5522DataBytes || !isBase64Byte(b) {
		p.drop()
		return tok
	}
	p.buf = append(p.buf, b)
	return tok
}

func classifyOSC5522(b []byte) escClass {
	rest := b[2:]
	if len(rest) < len(osc5522Header) {
		if bytes.HasPrefix(osc5522Header, rest) {
			return escPrefix
		}
		return escReject
	}
	if !bytes.HasPrefix(rest, osc5522Header) {
		return escReject
	}
	body := rest[len(osc5522Header):]
	// Detect terminator or second semicolon (start of data payload).
	semiIdx := -1
	termIdx := -1
	for i := 0; i < len(body); i++ {
		ch := body[i]
		if ch == 0x07 {
			if i == len(body)-1 {
				termIdx = i
				break
			}
			return escReject
		}
		if ch == 0x1b {
			if i == len(body)-1 {
				return escPrefix
			}
			if i == len(body)-2 && body[i+1] == '\\' {
				termIdx = i
				break
			}
			return escReject
		}
		if ch < 0x20 || ch > 0x7e {
			return escReject
		}
		if ch == ';' && semiIdx < 0 {
			semiIdx = i
		}
	}
	if semiIdx >= 0 {
		// Validate metadata before second semicolon; once we see a valid
		// OSC 5522 data header (second ';'), switch to streaming OSC 5522 data
		// unless this is a status-only record with an empty payload.
		statusOnly, ok := parseOSC5522Meta(body[:semiIdx])
		if !ok {
			return escReject
		}
		if termIdx >= 0 {
			if statusOnly && termIdx == semiIdx+1 {
				return escProtocolReply
			}
			return escOSC5522DataComplete
		}
		if statusOnly && (len(body) == semiIdx+1 || (len(body) == semiIdx+2 && body[semiIdx+1] == 0x1b)) {
			return escPrefix
		}
		return escOSC5522DataStart
	}
	if termIdx < 0 {
		return escPrefix
	}
	statusOnly, ok := parseOSC5522Meta(body[:termIdx])
	if !ok {
		return escReject
	}
	if statusOnly {
		return escProtocolReply
	}
	return escOSC5522DataComplete
}

func parseOSC5522Meta(meta []byte) (statusOnly, ok bool) {
	if len(meta) == 0 {
		return false, false
	}
	var typ, status string
	for len(meta) > 0 {
		part := meta
		if i := bytes.IndexByte(meta, ':'); i >= 0 {
			part = meta[:i]
			meta = meta[i+1:]
		} else {
			meta = nil
		}
		k, v, found := bytes.Cut(part, []byte{'='})
		if !found || len(k) == 0 || len(v) == 0 {
			return false, false
		}
		for _, ch := range k {
			if ch < 'a' || ch > 'z' {
				return false, false
			}
		}
		for _, ch := range v {
			okCh := ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' ||
				ch == '+' || ch == '/' || ch == '=' || ch == '.' || ch == '_' || ch == '-'
			if !okCh {
				return false, false
			}
		}
		switch string(k) {
		case "type":
			typ = string(v)
		case "status":
			status = string(v)
		}
	}
	switch typ {
	case "write", "wdata", "alive", "read", "rdata", "pasted":
	default:
		return false, false
	}
	if status == "" {
		return false, false
	}
	if typ == "write" || typ == "wdata" || typ == "alive" {
		return true, true
	}
	switch status {
	case "OK", "DONE", "EPERM", "EINVAL", "ENOSYS", "EFBIG", "ENOENT", "EBUSY", "EIO", "ENODATA", "EAGAIN":
		return true, true
	default:
		return false, true
	}
}

func programReportApp(app string) string {
	return cmp.Or(app, "ax")
}

// --- DEC Mode ?2048 in-band resize notifications (CSI 48;rows;cols;h_px;w_px t) ---

func parseInBandResizeParams(params []byte) (inBandResize, bool) {
	rest, ok := bytes.CutPrefix(params, []byte("48;"))
	if !ok || len(rest) == 0 || len(rest) > 32 {
		return inBandResize{}, false
	}
	var vals [4]uint16
	for i := range vals {
		var field []byte
		if i < len(vals)-1 {
			var found bool
			field, rest, found = bytes.Cut(rest, []byte{';'})
			if !found {
				return inBandResize{}, false
			}
		} else {
			if bytes.IndexByte(rest, ';') >= 0 {
				return inBandResize{}, false
			}
			field = rest
		}
		n, ok := parseUintField(field, 65535)
		if !ok {
			return inBandResize{}, false
		}
		vals[i] = uint16(n)
	}
	return inBandResize{rows: vals[0], cols: vals[1], hpx: vals[2], wpx: vals[3], valid: true}, true
}

func parseInBandResize(b []byte) (inBandResize, bool) {
	if len(b) < 12 || len(b) > 36 || b[0] != 0x1b || b[1] != '[' || b[len(b)-1] != 't' {
		return inBandResize{}, false
	}
	return parseInBandResizeParams(b[2 : len(b)-1])
}

func isInBandResizeReport(b []byte) bool {
	_, ok := parseInBandResize(b)
	return ok
}

func isInBandResizePrefix(b []byte) bool {
	const header = "\x1b[48;"
	if len(b) == 0 || len(b) > 35 {
		return false
	}
	if len(b) <= len(header) {
		return bytes.HasPrefix([]byte(header), b)
	}
	if !bytes.HasPrefix(b, []byte(header)) {
		return false
	}
	semis, digits := 0, 0
	for _, ch := range b[len(header):] {
		switch {
		case ch >= '0' && ch <= '9':
			digits++
			if digits > 6 {
				return false
			}
		case ch == ';':
			if digits == 0 || semis >= 3 {
				return false
			}
			semis++
			digits = 0
		default:
			return false
		}
	}
	return true
}

// acceptInBandResizeLocked verifies that a CSI 48;rows;cols;h_px;w_px t report
// came from the live primary responder while ?2048h is active and suppresses
// invalid, stale pre-promotion, or duplicate identical resize reports.
func (d *display) acceptInBandResizeLocked(v *viewer, data []byte, promoted bool) bool {
	if !d.caps.inBandResize || len(d.viewers) == 0 || d.viewers[0] != v || v.pending || v.history != nil {
		return false
	}
	ev, ok := parseInBandResize(data)
	if !ok || ev.rows == 0 || ev.cols == 0 {
		return false
	}
	if promoted && (ev.rows != v.rows || ev.cols != v.cols) {
		return false
	}
	if d.caps.lastInBandResize.valid && d.caps.lastInBandResize == ev {
		return false
	}
	d.caps.lastInBandResize = ev
	return true
}

// Web/legacy writes share the clipboard ownership rules and filter CSI 48
// resize reports without stalling Escape or altering bracketed paste.
func (d *display) filterNonViewportWrite(v *viewer, data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	d.Lock()
	defer d.Unlock()
	packet := &v.caps.paste5522
	primary := len(d.viewers) > 0 && d.viewers[0] == v && v.history == nil && !v.pending
	if !primary {
		packet.drop()
	}
	if !packet.active && len(v.caps.nonVPBuf) == 0 && !v.inPaste && v.pasteEnd == 0 && v.caps.nonVPPasteStart == 0 && bytes.IndexByte(data, 0x1b) < 0 {
		return data
	}
	out := make([]byte, 0, len(data)+len(v.caps.nonVPBuf))
	emitPlain := func(b byte) {
		out = append(out, b)
		if b == pasteStartBytes[v.caps.nonVPPasteStart] {
			v.caps.nonVPPasteStart++
			if v.caps.nonVPPasteStart == len(pasteStartBytes) {
				v.inPaste, v.pasteEnd, v.caps.nonVPPasteStart = true, 0, 0
			}
		} else if b == pasteStartBytes[0] {
			v.caps.nonVPPasteStart = 1
		} else {
			v.caps.nonVPPasteStart = 0
		}
	}
	var feed func(byte)
	feed = func(b byte) {
		if v.inPaste {
			out = append(out, b)
			if b == pasteEndBytes[v.pasteEnd] {
				v.pasteEnd++
				if v.pasteEnd == len(pasteEndBytes) {
					v.inPaste, v.pasteEnd = false, 0
				}
			} else if b == pasteEndBytes[0] {
				v.pasteEnd = 1
			} else {
				v.pasteEnd = 0
			}
			return
		}
		if packet.active {
			tok := packet.feed(b)
			out = append(out, tok.data...)
			return
		}
		if len(v.caps.nonVPBuf) == 0 {
			if b == 0x1b {
				packet.discard = !primary
				v.caps.nonVPBuf = append(v.caps.nonVPBuf, b)
				return
			}
			emitPlain(b)
			return
		}
		v.caps.nonVPBuf = append(v.caps.nonVPBuf, b)
		if bytes.HasPrefix([]byte(osc5522Start), v.caps.nonVPBuf) {
			if len(v.caps.nonVPBuf) == len(osc5522Start) {
				packet.begin()
				v.caps.nonVPBuf = v.caps.nonVPBuf[:0]
			}
			return
		}
		if isInBandResizeReport(v.caps.nonVPBuf) {
			seq := v.caps.nonVPBuf
			v.caps.nonVPBuf = v.caps.nonVPBuf[:0]
			v.caps.nonVPPasteStart = 0
			if d.acceptInBandResizeLocked(v, seq, false) {
				out = append(out, seq...)
			}
			return
		}
		if isInBandResizePrefix(v.caps.nonVPBuf) {
			return
		}
		first := v.caps.nonVPBuf[0]
		tail := bytes.Clone(v.caps.nonVPBuf[1:])
		v.caps.nonVPBuf = v.caps.nonVPBuf[:0]
		emitPlain(first)
		for _, tb := range tail {
			feed(tb)
		}
	}
	for _, b := range data {
		feed(b)
	}
	if len(v.caps.nonVPBuf) == 1 {
		emitPlain(v.caps.nonVPBuf[0])
		v.caps.nonVPBuf = v.caps.nonVPBuf[:0]
	}
	return out
}
