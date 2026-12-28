//go:build darwin || linux

package broker

import (
	"bytes"
	"os"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

// Only a physical AX viewer interprets shortcuts. Keep the original spelling
// of a pending prefix until the next key, not just until the next read.
type terminalInput struct {
	prefix          string
	prefixTail      []byte
	esc             []byte
	paste           bool
	end             int
	dropReleaseCode int
	localScroll     bool
	mouseRouting    bool
	rows            int
	beforeFocus     func() error
}

func hasFocusInTransition(b []byte) bool {
	in := false
	for len(b) >= 3 && b[0] == 0x1b && b[1] == '[' {
		if b[2] == 'I' {
			in = true
			b = b[3:]
			continue
		}
		if b[2] == 'O' {
			in = false
			b = b[3:]
			continue
		}
		break
	}
	return in
}

func (in *terminalInput) hasTimeoutPending() bool {
	if len(in.esc) == 1 {
		return true
	}
	return len(in.esc) == 2 && (in.esc[1] == ']' || in.esc[1] == 'P' || in.esc[1] == '_')
}

func (in *terminalInput) flushTimeout(send func(request) error) error {
	buf := make([]byte, 0, len(in.prefix)+len(in.prefixTail)+len(in.esc))
	buf = append(buf, in.prefix...)
	buf = append(buf, in.prefixTail...)
	buf = append(buf, in.esc...)
	in.prefix, in.prefixTail, in.esc = "", in.prefixTail[:0], in.esc[:0]
	if len(buf) == 0 {
		return nil
	}
	return send(request{Op: "write", Data: buf})
}

// Return one local action at a time. In particular, bytes read alongside the
// launcher must never be written to the harness as part of the same batch.
func (in *terminalInput) feed(data []byte, send func(request) error) (string, error) {
	var output []byte
	var focus []byte
	flushOutput := func() error {
		if len(output) == 0 {
			return nil
		}
		err := send(request{Op: "write", Data: output})
		output = output[:0]
		return err
	}
	flushFocus := func() error {
		if len(focus) == 0 {
			return nil
		}
		if in.beforeFocus != nil && hasFocusInTransition(focus) {
			if err := in.beforeFocus(); err != nil {
				return err
			}
		}
		err := send(request{Op: "write", Data: focus})
		focus = focus[:0]
		return err
	}
	flush := func() error {
		if err := flushOutput(); err != nil {
			return err
		}
		return flushFocus()
	}
	for len(data) > 0 {
		if in.paste {
			b := data[0]
			data = data[1:]
			output = append(output, b)
			if b == pasteEndBytes[in.end] {
				in.end++
				if in.end == len(pasteEndBytes) {
					in.paste, in.end = false, 0
				}
			} else {
				in.end = 0
				if b == 0x1b {
					in.end = 1
				}
			}
			continue
		}
		if len(in.esc) == 0 && in.prefix == "" {
			n := bytes.IndexAny(data, "\x1b\x13\x1d")
			if n == -1 {
				n = len(data)
			}
			if n > 0 {
				in.dropReleaseCode = 0
				if err := flushFocus(); err != nil {
					return "", err
				}
				if n == len(data) && len(output) == 0 {
					return "", send(request{Op: "write", Data: data})
				}
				output = append(output, data[:n]...)
				data = data[n:]
				continue
			}
		}
		b := data[0]
		if len(in.esc) >= 2 && in.esc[1] != '[' {
			cand := append(in.esc, b)
			cls := classifyEsc(cand)
			if cls == escProtocolReply {
				data = data[1:]
				seq := bytes.Clone(cand)
				in.esc = in.esc[:0]
				if err := flush(); err != nil {
					return "", err
				}
				if err := send(request{Op: "write", Data: seq}); err != nil {
					return "", err
				}
				continue
			}
			if cls == escPrefix && len(cand) < maxEscBuf {
				in.esc = cand
				data = data[1:]
				continue
			}
			if err := flushFocus(); err != nil {
				return "", err
			}
			output = append(output, in.prefix...)
			output = append(output, in.prefixTail...)
			if in.esc[len(in.esc)-1] == 0x1b {
				output = append(output, in.esc[:len(in.esc)-1]...)
				in.prefix, in.prefixTail = "", in.prefixTail[:0]
				in.esc = append(in.esc[:0], 0x1b)
			} else {
				output = append(output, in.esc...)
				in.prefix, in.prefixTail, in.esc = "", in.prefixTail[:0], in.esc[:0]
			}
			continue
		}
		if len(in.esc) == 1 && b != '[' {
			if in.localScroll && in.prefix != "" && (b == ']' || b == 'P' || b == '_') {
				in.esc = append(in.esc, b)
				data = data[1:]
				continue
			}
			// An invalid continuation starts its own key. Flush the literal
			// prefix first, then reconsider this byte (including another ESC).
			if err := flushFocus(); err != nil {
				return "", err
			}
			output = append(output, in.prefix...)
			output = append(output, in.prefixTail...)
			output = append(output, in.esc...)
			in.prefix, in.prefixTail, in.esc = "", in.prefixTail[:0], in.esc[:0]
			continue
		}
		if len(in.esc) >= 2 && (b < 0x20 || b > 0x7e) {
			// An invalid continuation starts its own key. Flush the literal
			// prefix first, then reconsider this byte (including another ESC).
			if err := flushFocus(); err != nil {
				return "", err
			}
			output = append(output, in.prefix...)
			output = append(output, in.prefixTail...)
			output = append(output, in.esc...)
			in.prefix, in.prefixTail, in.esc = "", in.prefixTail[:0], in.esc[:0]
			continue
		}
		key := data[:1]
		data = data[1:]
		if len(in.esc) > 0 || b == 0x1b {
			in.esc = append(in.esc, b)
			if len(in.esc) <= 2 || len(in.esc) < maxEscBuf && b >= 0x20 && b < 0x40 {
				continue
			}
			key = in.esc
			in.esc = in.esc[:0]
		}
		if in.localScroll && (string(key) == "\x1b[I" || string(key) == "\x1b[O") {
			if err := flushOutput(); err != nil {
				return "", err
			}
			focus = append(focus, key...)
			continue
		}
		if in.localScroll && in.prefix != "" && len(key) > 2 {
			// Do not let async CSI protocol replies (?2048 resize, CPR, DA, DECRQM,
			// color-scheme notifications, etc.) or ?1003h hover motion cancel a
			// pending Ctrl-s chord.
			if cls := classifyCSIEsc(key); cls == escProtocolReply || cls == escInBandResize {
				if err := flush(); err != nil {
					return "", err
				}
				if err := send(request{Op: "write", Data: bytes.Clone(key)}); err != nil {
					return "", err
				}
				continue
			}
			if in.mouseRouting {
				if ev, ok := parseMouseOp(key); ok && ev.isHover {
					if err := flush(); err != nil {
						return "", err
					}
					if err := send(request{Op: "mouse", Data: bytes.Clone(key)}); err != nil {
						return "", err
					}
					continue
				}
			}
		}
		if in.dropReleaseCode != 0 {
			if k, ok := parseKittyCSIu(key); ok {
				if k.event == 3 && k.code == in.dropReleaseCode {
					in.dropReleaseCode = 0
					continue
				}
				if !isKittyModifierCode(k.code) && k.event != 3 {
					in.dropReleaseCode = 0
				}
			} else if in.prefix == "" {
				in.dropReleaseCode = 0
			}
		}
		if in.prefix != "" {
			if isKittyPrefixEvent(in.prefix, key) {
				if len(in.prefixTail)+len(key) <= maxEscBuf {
					in.prefixTail = append(in.prefixTail, key...)
				}
				continue
			}
			prefix := in.prefix
			tail := in.prefixTail
			in.prefix = ""
			in.prefixTail = nil
			switch matchShortcutKey(key) {
			case "ctrl+s":
				// Double the prefix to deliver the harness shortcut literally.
				if err := flushFocus(); err != nil {
					return "", err
				}
				output = append(output, prefix...)
				continue
			case "a":
				return "pick", flush()
			case "w":
				if in.mouseRouting {
					if k, ok := parseKittyCSIu(key); ok {
						in.dropReleaseCode = k.code
					}
					if err := flush(); err != nil {
						return "", err
					}
					if err := send(request{Op: "wheel"}); err != nil {
						return "", err
					}
					continue
				}
			}
			if err := flushFocus(); err != nil {
				return "", err
			}
			output = append(output, prefix...)
			output = append(output, tail...)
		}
		switch matchShortcutKey(key) {
		case "ctrl+]":
			return "detach", flush()
		case "ctrl+s":
			in.prefix = string(key)
			continue
		default:
			if string(key) == ansi.BracketedPasteStart {
				in.paste = true
			}
		}
		if in.localScroll && len(key) > 2 {
			if req, swallow, ok := viewportInput(key, in.rows, in.mouseRouting); ok {
				if swallow {
					continue
				}
				if in.mouseRouting && req.Op == "mouse" && bytes.HasSuffix(focus, []byte("\x1b[I")) {
					// Keep a mouse report that arrived right after focus-in in
					// the same read paired with that transition so the server
					// drops stale pre-promotion coordinates while preserving
					// clicks on an already-primary foreground terminal.
					focus = append(focus, key...)
					continue
				}
				if err := flush(); err != nil {
					return "", err
				}
				if err := send(req); err != nil {
					return "", err
				}
				continue
			}
		}
		if err := flushFocus(); err != nil {
			return "", err
		}
		output = append(output, key...)
	}
	return "", flush()
}

type mouseEvent struct {
	encoding   ansi.DECMode // 0 (X10), 1005 (UTF-8), 1006 (SGR), 1015 (URXVT)
	wheelUp    bool
	wheelDown  bool
	isWheel    bool
	isMotion   bool
	isHover    bool
	isRelease  bool
	isLeftDown bool
}

func parseUintField(b []byte, maxVal int) (int, bool) {
	if len(b) == 0 || len(b) > 6 {
		return 0, false
	}
	v := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
		if v > maxVal {
			return 0, false
		}
	}
	return v, true
}

func parseThreeUintFields(b []byte, maxFirst int) (int, int, int, bool) {
	i := bytes.IndexByte(b, ';')
	if i <= 0 {
		return 0, 0, 0, false
	}
	rest := b[i+1:]
	j := bytes.IndexByte(rest, ';')
	if j <= 0 || bytes.IndexByte(rest[j+1:], ';') >= 0 {
		return 0, 0, 0, false
	}
	p0, ok0 := parseUintField(b[:i], maxFirst)
	p1, ok1 := parseUintField(rest[:j], 65535)
	p2, ok2 := parseUintField(rest[j+1:], 65535)
	return p0, p1, p2, ok0 && ok1 && ok2
}

func mouseFromRawButton(encoding ansi.DECMode, raw int) mouseEvent {
	wheel := raw&^28 >= 64 && raw&^28 <= 67
	motion := raw&32 != 0
	return mouseEvent{
		encoding:   encoding,
		wheelUp:    raw&^28 == 64,
		wheelDown:  raw&^28 == 65,
		isWheel:    wheel,
		isMotion:   motion,
		isHover:    !wheel && motion && raw&128 == 0 && raw&3 == 3,
		isRelease:  !wheel && !motion && raw&128 == 0 && raw&3 == 3,
		isLeftDown: raw == 0,
	}
}

func parseSGRMouse(b []byte) (mouseEvent, bool) {
	if len(b) < 9 || len(b) > 32 || b[0] != 0x1b || b[1] != '[' || b[2] != '<' {
		return mouseEvent{}, false
	}
	last := b[len(b)-1]
	if last != 'M' && last != 'm' {
		return mouseEvent{}, false
	}
	btn, _, _, ok := parseThreeUintFields(b[3:len(b)-1], 255)
	if !ok {
		return mouseEvent{}, false
	}
	release := last == 'm'
	wheel := !release && btn&^28 >= 64 && btn&^28 <= 67
	motion := !release && btn&32 != 0
	return mouseEvent{
		encoding:   ansi.ModeMouseExtSgr,
		wheelUp:    !release && btn&^28 == 64,
		wheelDown:  !release && btn&^28 == 65,
		isWheel:    wheel,
		isMotion:   motion,
		isHover:    !wheel && motion && btn&128 == 0 && btn&3 == 3,
		isRelease:  release,
		isLeftDown: !release && btn == 0,
	}, true
}

func parseURXVTMouse(b []byte) (mouseEvent, bool) {
	if len(b) < 9 || len(b) > 32 || b[0] != 0x1b || b[1] != '[' || b[len(b)-1] != 'M' {
		return mouseEvent{}, false
	}
	btn, _, _, ok := parseThreeUintFields(b[2:len(b)-1], 255)
	if !ok || btn < 32 {
		return mouseEvent{}, false
	}
	return mouseFromRawButton(ansi.DECMode(1015), btn-32), true
}

func parseX10Mouse(b []byte) (mouseEvent, bool) {
	if len(b) != 6 || b[0] != 0x1b || b[1] != '[' || b[2] != 'M' ||
		b[3] < 0x20 || b[4] < 0x20 || b[5] < 0x20 {
		return mouseEvent{}, false
	}
	return mouseFromRawButton(0, int(b[3])-32), true
}

func parseUTF8Mouse(b []byte) (mouseEvent, bool) {
	if len(b) < 6 || len(b) > 9 || b[0] != 0x1b || b[1] != '[' || b[2] != 'M' {
		return mouseEvent{}, false
	}
	rest := b[3:]
	var vals [3]rune
	for i := range vals {
		if len(rest) == 0 {
			return mouseEvent{}, false
		}
		r, sz := utf8.DecodeRune(rest)
		if r == utf8.RuneError || r < 0x20 || r > 0x7ff {
			return mouseEvent{}, false
		}
		vals[i] = r
		rest = rest[sz:]
	}
	if len(rest) != 0 {
		return mouseEvent{}, false
	}
	return mouseFromRawButton(ansi.DECMode(1005), int(vals[0])-32), true
}

func parseMouseOp(b []byte) (mouseEvent, bool) {
	if ev, ok := parseSGRMouse(b); ok {
		return ev, true
	}
	return parseURXVTMouse(b)
}

func parseWriteMouse(b []byte, track, encoding ansi.DECMode) (mouseEvent, bool) {
	if ev, ok := parseSGRMouse(b); ok {
		return ev, true
	}
	if track == 0 {
		return mouseEvent{}, false
	}
	switch encoding {
	case 0:
		return parseX10Mouse(b)
	case ansi.DECMode(1005):
		return parseUTF8Mouse(b)
	case ansi.DECMode(1015):
		return parseURXVTMouse(b)
	default:
		return mouseEvent{}, false
	}
}

func classifyMouse(b []byte, track, encoding ansi.DECMode, allowAnySGR bool) escClass {
	if len(b) == 0 || b[0] != 0x1b {
		return escReject
	}
	if !allowAnySGR && track == 0 {
		return escReject
	}
	if len(b) == 1 {
		return escPrefix
	}
	if b[1] != '[' {
		return escReject
	}
	if len(b) == 2 {
		return escPrefix
	}
	switch b[2] {
	case '<':
		if !allowAnySGR && encoding != ansi.ModeMouseExtSgr {
			return escReject
		}
		semis, digits := 0, 0
		for i := 3; i < len(b); i++ {
			c := b[i]
			switch {
			case c >= '0' && c <= '9':
				digits++
				if digits > 6 {
					return escReject
				}
			case c == ';':
				if digits == 0 || semis >= 2 {
					return escReject
				}
				semis++
				digits = 0
			case (c == 'M' || c == 'm') && i == len(b)-1:
				if semis != 2 || digits == 0 {
					return escReject
				}
				if _, ok := parseSGRMouse(b); ok {
					return escMouse
				}
				return escReject
			default:
				return escReject
			}
		}
		return escPrefix
	case 'M':
		if track == 0 {
			return escReject
		}
		switch encoding {
		case 0:
			for i := 3; i < len(b); i++ {
				if b[i] < 0x20 {
					return escReject
				}
			}
			if len(b) < 6 {
				return escPrefix
			}
			if len(b) == 6 {
				return escMouse
			}
			return escReject
		case ansi.DECMode(1005):
			rest := b[3:]
			count := 0
			for len(rest) > 0 {
				if count == 3 {
					return escReject
				}
				c := rest[0]
				if c < 0x20 {
					return escReject
				}
				if c <= 0x7f {
					count++
					rest = rest[1:]
					continue
				}
				if c >= 0xc2 && c <= 0xdf {
					if len(rest) == 1 {
						return escPrefix
					}
					if rest[1] < 0x80 || rest[1] > 0xbf {
						return escReject
					}
					count++
					rest = rest[2:]
					continue
				}
				return escReject
			}
			if count == 3 {
				return escMouse
			}
			return escPrefix
		default:
			return escReject
		}
	default:
		if track == 0 || encoding != ansi.DECMode(1015) || b[2] < '0' || b[2] > '9' {
			return escReject
		}
		semis, digits := 0, 0
		for i := 2; i < len(b); i++ {
			c := b[i]
			switch {
			case c >= '0' && c <= '9':
				digits++
				if digits > 6 {
					return escReject
				}
			case c == ';':
				if digits == 0 || semis >= 2 {
					return escReject
				}
				semis++
				digits = 0
			case c == 'M' && i == len(b)-1:
				if semis != 2 || digits == 0 {
					return escReject
				}
				if _, ok := parseURXVTMouse(b); ok {
					return escMouse
				}
				return escReject
			default:
				return escReject
			}
		}
		return escPrefix
	}
}

func viewportInput(key []byte, rows int, mouseRouting bool) (req request, swallow, ok bool) {
	if action, release := matchViewportScrollKey(key); action != "" {
		if release {
			return request{}, true, true
		}
		switch action {
		case "up":
			return request{Op: "scroll", Lines: max(1, rows-1)}, false, true
		case "down":
			return request{Op: "scroll", Lines: -max(1, rows-1)}, false, true
		case "live":
			return request{Op: "live"}, false, true
		}
	}
	if ev, valid := parseSGRMouse(key); valid {
		if !mouseRouting {
			if ev.wheelUp {
				return request{Op: "scroll", Lines: 3}, false, true
			}
			if ev.wheelDown {
				return request{Op: "scroll", Lines: -3}, false, true
			}
		}
		return request{Op: "mouse", Data: bytes.Clone(key)}, false, true
	}
	if mouseRouting {
		if _, valid := parseURXVTMouse(key); valid {
			return request{Op: "mouse", Data: bytes.Clone(key)}, false, true
		}
	}
	return request{}, false, false
}

type viewportTokenKind uint8

const (
	tokenUser viewportTokenKind = iota
	tokenFocusIn
	tokenFocusOut
	tokenReply
	tokenMouse
	tokenInBandResize
	tokenOSC5522Data
	tokenOSC52Data
	tokenPassiveKey
)

type viewportToken struct {
	kind viewportTokenKind
	data []byte
}

func (v *viewer) parseViewportWrite(data []byte, mouseTrack, mouseEncoding ansi.DECMode, allowOSC52 bool) []viewportToken {
	var tokens []viewportToken
	var user []byte
	packet := &v.caps.paste5522
	if !allowOSC52 {
		packet.drop()
	}
	flushUser := func() {
		if len(user) > 0 {
			tokens = append(tokens, viewportToken{kind: tokenUser, data: bytes.Clone(user)})
			user = user[:0]
		}
	}
	resetOSC52 := func() {
		v.caps.inOSC52 = false
		v.caps.osc52Body = false
		v.caps.osc52Discard = false
		v.caps.osc52Esc = false
		v.caps.osc52Len = 0
		v.caps.osc52Buf = nil
	}
	discardOSC52 := func() {
		v.caps.osc52Discard = true
		v.caps.osc52Buf = nil
	}
	var feed func(byte)
	feed = func(b byte) {
		if v.inPaste {
			user = append(user, b)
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
			if tok.data != nil || tok.kind == tokenFocusIn || tok.kind == tokenFocusOut {
				tokens = append(tokens, tok)
			}
			return
		}
		if v.caps.inOSC52 {
			if v.caps.osc52Esc {
				v.caps.osc52Esc = false
				if b == '\\' {
					if !v.caps.osc52Discard && v.caps.osc52Body {
						v.caps.osc52Buf = append(v.caps.osc52Buf, 0x1b, '\\')
						tokens = append(tokens, viewportToken{kind: tokenOSC52Data, data: bytes.Clone(v.caps.osc52Buf)})
					}
					resetOSC52()
					return
				}
				resetOSC52()
				feed(0x1b)
				feed(b)
				return
			}
			if b == 0x07 {
				if !v.caps.osc52Discard && v.caps.osc52Body {
					v.caps.osc52Buf = append(v.caps.osc52Buf, b)
					tokens = append(tokens, viewportToken{kind: tokenOSC52Data, data: bytes.Clone(v.caps.osc52Buf)})
				}
				resetOSC52()
				return
			}
			if b == 0x18 || b == 0x1a {
				resetOSC52()
				return
			}
			if b == 0x1b {
				v.caps.osc52Esc = true
				return
			}
			if v.caps.osc52Discard {
				return
			}
			if !v.caps.osc52Body {
				if b == ';' {
					v.caps.osc52Body = true
					v.caps.osc52Buf = append(v.caps.osc52Buf, b)
					return
				}
				if len(v.caps.osc52Buf)-5 >= 16 || !isOSC52SelectionByte(b) {
					discardOSC52()
					return
				}
				v.caps.osc52Buf = append(v.caps.osc52Buf, b)
				return
			}
			v.caps.osc52Len++
			if !isBase64Byte(b) || v.caps.osc52Len > maxOSC5522DataBytes {
				discardOSC52()
				return
			}
			v.caps.osc52Buf = append(v.caps.osc52Buf, b)
			return
		}
		if len(v.replyBuf) == 0 {
			if b == 0x1b {
				packet.discard = !allowOSC52
				v.replyBuf = append(v.replyBuf, b)
				return
			}
			user = append(user, b)
			return
		}
		v.replyBuf = append(v.replyBuf, b)
		if string(v.replyBuf) == osc5522Start {
			flushUser()
			packet.begin()
			v.replyBuf = v.replyBuf[:0]
			return
		}
		cls := classifyEsc(v.replyBuf)
		switch cls {
		case escProtocolReply:
			flushUser()
			seq := v.replyBuf
			v.replyBuf = v.replyBuf[:0]
			if len(seq) == 3 && seq[1] == '[' && seq[2] == 'I' {
				tokens = append(tokens, viewportToken{kind: tokenFocusIn})
			} else if len(seq) == 3 && seq[1] == '[' && seq[2] == 'O' {
				tokens = append(tokens, viewportToken{kind: tokenFocusOut})
			} else {
				tokens = append(tokens, viewportToken{kind: tokenReply, data: bytes.Clone(seq)})
			}
			return
		case escPasteStart, escPasteEnd:
			user = append(user, v.replyBuf...)
			v.replyBuf = v.replyBuf[:0]
			if cls == escPasteStart {
				v.inPaste, v.pasteEnd = true, 0
			}
			return
		case escInBandResize:
			flushUser()
			tokens = append(tokens, viewportToken{kind: tokenInBandResize, data: bytes.Clone(v.replyBuf)})
			v.replyBuf = v.replyBuf[:0]
			return
		case escOSC52DataStart:
			flushUser()
			v.caps.inOSC52 = true
			v.caps.osc52Body = false
			v.caps.osc52Discard = !allowOSC52
			v.caps.osc52Esc = false
			v.caps.osc52Len = 0
			if allowOSC52 {
				v.caps.osc52Buf = append(v.caps.osc52Buf[:0], v.replyBuf...)
			} else {
				v.caps.osc52Buf = nil
			}
			v.replyBuf = v.replyBuf[:0]
			return
		case escOSC52DataComplete:
			flushUser()
			tokens = append(tokens, viewportToken{kind: tokenOSC52Data, data: bytes.Clone(v.replyBuf)})
			v.replyBuf = v.replyBuf[:0]
			return
		}
		mcls := classifyMouse(v.replyBuf, mouseTrack, mouseEncoding, true)
		if mcls == escMouse {
			flushUser()
			seq := v.replyBuf
			v.replyBuf = v.replyBuf[:0]
			tokens = append(tokens, viewportToken{kind: tokenMouse, data: bytes.Clone(seq)})
			return
		}
		kcls := classifyKittyPassiveKey(v.replyBuf)
		if kcls == escPassiveKey {
			flushUser()
			seq := v.replyBuf
			v.replyBuf = v.replyBuf[:0]
			tokens = append(tokens, viewportToken{kind: tokenPassiveKey, data: bytes.Clone(seq)})
			return
		}
		if (cls == escPrefix || mcls == escPrefix || kcls == escPrefix) && len(v.replyBuf) < maxEscBuf {
			return
		}
		first := v.replyBuf[0]
		tail := bytes.Clone(v.replyBuf[1:])
		v.replyBuf = v.replyBuf[:0]
		user = append(user, first)
		for _, tb := range tail {
			feed(tb)
		}
	}
	for _, b := range data {
		feed(b)
	}
	// Never stall a standalone Escape key across Op:"write" frames; physical
	// clients already reassemble CSI focus/reply sequences before writing.
	if len(v.replyBuf) == 1 {
		user = append(user, v.replyBuf[0])
		v.replyBuf = v.replyBuf[:0]
	}
	flushUser()
	return tokens
}

type inputPart struct {
	data     []byte
	mouse    bool
	protocol bool
	focus    bool
	user     bool
	flushEsc bool
}

// Hand off the single device responder and PTY size only on intentional
// user actions (meaningful typing, focused native resize/zoom, or disconnect
// promotion). Never let focus-in/out, passive clicks, delayed terminal
// replies, unfocused background resizes, or wheel events steal ownership
// or leak stale replies into the PTY.
func (d *display) input(v *viewer, master *os.File, req request, meaningful bool) ([]byte, error) {
	parts, err := d.inputParts(v, master, req, func([]byte) bool { return meaningful })
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, nil
	}
	if len(parts) == 1 {
		return parts[0].data, nil
	}
	var out []byte
	for _, p := range parts {
		out = append(out, p.data...)
	}
	return out, nil
}

func (d *display) inputParts(v *viewer, master *os.File, req request, checkMeaningful func([]byte) bool) ([]inputPart, error) {
	d.Lock()
	defer d.Unlock()
	data := req.Data
	if req.Op == "mouse" {
		ev, ok := parseMouseOp(data)
		if !ok {
			return nil, nil
		}
		wasOwner := len(d.viewers) > 0 && d.viewers[0] == v
		out, err := d.routeMouseLocked(v, master, data, ev, false)
		if err != nil {
			return nil, err
		}
		var parts []inputPart
		if !wasOwner && len(d.viewers) > 0 && d.viewers[0] == v {
			if seq := d.promotionFocusSeqLocked(v); len(seq) > 0 {
				parts = append(parts, inputPart{data: seq, protocol: true, focus: true})
			}
		}
		if len(out) > 0 {
			parts = append(parts, inputPart{data: out, mouse: true})
		}
		return parts, nil
	}
	if len(data) == 0 {
		return nil, nil
	}
	if len(v.replyBuf) == 0 && v.pasteEnd == 0 && !v.caps.paste5522.active && !v.caps.inOSC52 && bytes.IndexByte(data, 0x1b) < 0 {
		meaningful := checkMeaningful(data)
		if !meaningful {
			return []inputPart{{data: data}}, nil
		}
		wasOwner := len(d.viewers) > 0 && d.viewers[0] == v
		if err := d.activateUserInput(v, master); err != nil {
			return nil, err
		}
		d.caps.discardStartupQueries()
		if !wasOwner && len(d.viewers) > 0 && d.viewers[0] == v {
			if seq := d.promotionFocusSeqLocked(v); len(seq) > 0 {
				return []inputPart{{data: seq, protocol: true, focus: true}, {data: data, user: true}}, nil
			}
		}
		return []inputPart{{data: data, user: true}}, nil
	}
	allowOSC52 := len(d.viewers) > 0 && d.viewers[0] == v && v.history == nil && !v.pending
	tokens := v.parseViewportWrite(data, d.mouseTrack, d.mouseEncoding, allowOSC52)
	var parts []inputPart
	promoted := false
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch tok.kind {
		case tokenFocusIn, tokenFocusOut:
			// Coalesce contiguous focus transitions. Track focus metadata for
			// disconnect promotion and focused native resizes, but never resize
			// the PTY, swap ownership, or repaint viewers on focus alone.
			last := tok.kind
			for i+1 < len(tokens) && (tokens[i+1].kind == tokenFocusIn || tokens[i+1].kind == tokenFocusOut) {
				i++
				last = tokens[i].kind
			}
			v.caps.focusKnown = true
			if last == tokenFocusIn {
				v.focused = true
				d.nextFocusSeq++
				v.focusSeq = d.nextFocusSeq
				if d.appFocusMode && d.appFocus != 1 {
					parts = append(parts, inputPart{data: []byte("\x1b[I"), protocol: true, focus: true})
					d.appFocus = 1
				}
			} else {
				v.focused = false
				if d.appFocusMode && d.appFocus != -1 && !d.anyPhysicalFocusedLocked() {
					parts = append(parts, inputPart{data: []byte("\x1b[O"), protocol: true, focus: true})
					d.appFocus = -1
				}
			}
		case tokenReply:
			if v == d.viewers[0] && !promoted {
				parts = append(parts, inputPart{data: tok.data, protocol: true})
			}
		case tokenInBandResize:
			if d.acceptInBandResizeLocked(v, tok.data, promoted) {
				parts = append(parts, inputPart{data: tok.data, protocol: true})
			}
		case tokenOSC5522Data, tokenOSC52Data:
			// Forward clipboard replies only on live primary so drafts
			// stay guarded and passive/history viewers never leak clipboard bytes.
			if len(d.viewers) > 0 && d.viewers[0] == v && v.history == nil && !v.pending {
				d.caps.discardStartupQueries()
				parts = append(parts, inputPart{data: tok.data, user: true})
			}
		case tokenPassiveKey:
			// Bare Kitty modifiers (Shift/Ctrl/Alt/Super) and key-release (:3)
			// events never promote passive panes, exit scrollback, or dirty drafts.
			if len(d.viewers) > 0 && d.viewers[0] == v && v.history == nil && !v.pending {
				parts = append(parts, inputPart{data: tok.data, protocol: true})
			}
		case tokenMouse:
			ev, ok := parseWriteMouse(tok.data, d.mouseTrack, d.mouseEncoding)
			if !ok {
				continue
			}
			wasOwner := len(d.viewers) > 0 && d.viewers[0] == v
			out, err := d.routeMouseLocked(v, master, tok.data, ev, promoted)
			if err != nil {
				return nil, err
			}
			if !wasOwner && len(d.viewers) > 0 && d.viewers[0] == v {
				if seq := d.promotionFocusSeqLocked(v); len(seq) > 0 {
					parts = append(parts, inputPart{data: seq, protocol: true, focus: true})
				}
			}
			if len(out) > 0 {
				parts = append(parts, inputPart{data: out, mouse: true})
			}
		case tokenUser:
			meaningful := checkMeaningful(tok.data)
			if v.intent.flushPendingEsc() {
				meaningful = true
			}
			if meaningful {
				wasOwner := len(d.viewers) > 0 && d.viewers[0] == v
				if err := d.activateUserInput(v, master); err != nil {
					return nil, err
				}
				d.caps.discardStartupQueries()
				if !wasOwner && len(d.viewers) > 0 && d.viewers[0] == v {
					promoted = true
					if seq := d.promotionFocusSeqLocked(v); len(seq) > 0 {
						parts = append(parts, inputPart{data: seq, protocol: true, focus: true})
					}
				}
			}
			parts = append(parts, inputPart{data: tok.data, user: meaningful, flushEsc: true})
		}
	}
	return parts, nil
}

func (d *display) routeMouseLocked(v *viewer, master *os.File, data []byte, ev mouseEvent, promoted bool) ([]byte, error) {
	if v.history != nil {
		if v.wheelCapture && ev.encoding == ansi.ModeMouseExtSgr && (ev.wheelUp || ev.wheelDown) {
			lines := 3
			if ev.wheelDown {
				lines = -3
			}
			d.scrollLocked(v, lines)
			return nil, nil
		}
		if ev.isRelease {
			v.dropRelease = false
		} else if !ev.isMotion && !ev.isWheel {
			v.dropRelease = true
		}
		return nil, nil
	}
	if v != d.viewers[0] {
		if v.wheelCapture && ev.encoding == ansi.ModeMouseExtSgr && (ev.wheelUp || ev.wheelDown) {
			lines := 3
			if ev.wheelDown {
				lines = -3
			}
			d.scrollLocked(v, lines)
			return nil, nil
		}
		// Never resize the PTY, swap ownership, or reinterpret projected
		// mouse coordinates on passive clicks. Track press/release so a
		// later promotion never leaks a trailing drag or orphan release.
		if ev.isRelease {
			v.dropRelease = false
		} else if !ev.isMotion && !ev.isWheel {
			v.dropRelease = true
		}
		return nil, nil
	}
	if promoted || v.pending {
		if ev.isRelease {
			v.dropRelease = false
		} else if !ev.isMotion && !ev.isWheel {
			v.dropRelease = true
		}
		return nil, nil
	}
	if d.mouseTrack == 0 {
		if v.wheelCapture && ev.encoding == ansi.ModeMouseExtSgr && (ev.wheelUp || ev.wheelDown) {
			lines := 3
			if ev.wheelDown {
				lines = -3
			}
			d.scrollLocked(v, lines)
			return nil, nil
		}
		if ev.isRelease {
			v.dropRelease = false
		}
		return nil, nil
	}
	if ev.encoding != d.mouseEncoding {
		if ev.isRelease {
			v.dropRelease = false
		}
		return nil, nil
	}
	if v.dropRelease {
		if ev.isRelease {
			v.dropRelease = false
			return nil, nil
		}
		if ev.isMotion {
			return nil, nil
		}
		v.dropRelease = false
	}
	return data, nil
}

func (d *display) activateUserInput(v *viewer, master *os.File) error {
	wasHistory := v.history != nil
	if wasHistory {
		v.history = nil
		if d.viewers[0] == v || !d.viewers[0].viewport || d.active == v {
			d.refresh(v)
		}
	}
	if err := d.activate(v, master); err != nil {
		return err
	}
	if wasHistory {
		d.markGraphicsRedrawLocked(v)
	}
	return nil
}

func (d *display) activate(v *viewer, master *os.File) error {
	if !d.viewers[0].viewport || d.active == v {
		return nil
	}
	prev := d.active
	d.active = v
	if d.viewers[0] == v {
		return nil
	}
	oldW, oldH := d.vt.Width(), d.vt.Height()
	if err := d.layout(master, nil, false, false); err != nil {
		d.active = prev
		return err
	}
	if len(d.viewers) > 0 && d.viewers[0] == v && d.vt.Width() == oldW && d.vt.Height() == oldH {
		d.markGraphicsRedrawLocked(v)
	}
	return nil
}
