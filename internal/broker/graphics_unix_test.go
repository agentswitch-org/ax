//go:build darwin || linux

package broker

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
)

type capturedAPC struct {
	body string
	x, y int
	alt  bool
}

type capturedSixel struct {
	params []int
	data   string
	x, y   int
	alt    bool
}

// graphicsTermSim emulates a receiving terminal using cvt + APC/DCS hooks to
// verify text grid, cursor, Kitty APCs, and Sixel DCS placements together.
type graphicsTermSim struct {
	emu    *cvt.Emulator
	apcs   []capturedAPC
	sixels []capturedSixel
}

func newGraphicsTermSim(cols, rows int) *graphicsTermSim {
	s := &graphicsTermSim{emu: cvt.NewEmulator(cols, rows)}
	s.emu.RegisterApcHandler(func(data []byte) bool {
		pos := s.emu.CursorPosition()
		s.apcs = append(s.apcs, capturedAPC{
			body: string(data),
			x:    pos.X,
			y:    pos.Y,
			alt:  s.emu.IsAltScreen(),
		})
		return true
	})
	s.emu.RegisterDcsHandler('q', func(params ansi.Params, data []byte) bool {
		pos := s.emu.CursorPosition()
		ps := make([]int, len(params))
		for i, p := range params {
			ps[i] = p.Param(-1)
		}
		s.sixels = append(s.sixels, capturedSixel{
			params: ps,
			data:   string(data),
			x:      pos.X,
			y:      pos.Y,
			alt:    s.emu.IsAltScreen(),
		})
		return true
	})
	return s
}

func (s *graphicsTermSim) close() { _ = s.emu.Close() }

func (s *graphicsTermSim) write(b []byte) {
	_, _ = s.emu.Write(b)
}

func (s *graphicsTermSim) clearEvents() {
	s.apcs = nil
	s.sixels = nil
}

func makeSyntheticPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8((x * 17) & 0xff), G: uint8((y * 31) & 0xff), B: 0x80, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zlibCompress(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func assertTotalBytesInvariant(t *testing.T, g *graphicsState) {
	t.Helper()
	if g == nil {
		return
	}
	want := 0
	for _, img := range g.images {
		want += len(img.data)
	}
	for s := range g.screens {
		for i := range g.screens[s].placements {
			pl := &g.screens[s].placements[i]
			if pl.anonImg != nil {
				want += len(pl.anonImg.data)
			}
			if pl.sixel != nil {
				want += len(pl.sixel.data)
			}
		}
	}
	if g.totalBytes != want {
		t.Fatalf("graphicsState.totalBytes = %d, want exact sum %d", g.totalBytes, want)
	}
	if g.totalBytes > graphicsMaxTotalBytes {
		t.Fatalf("graphicsState.totalBytes = %d exceeds cap %d", g.totalBytes, graphicsMaxTotalBytes)
	}
	if len(g.images) > graphicsMaxKittyImages {
		t.Fatalf("kitty image count = %d exceeds cap %d", len(g.images), graphicsMaxKittyImages)
	}
	for s := range g.screens {
		if len(g.screens[s].placements) > graphicsMaxPlacements {
			t.Fatalf("screen %d placement count = %d exceeds cap %d", s, len(g.screens[s].placements), graphicsMaxPlacements)
		}
	}
}

func assertAllKittyQuietAndDirect(t *testing.T, apcs []capturedAPC) {
	t.Helper()
	for i, a := range apcs {
		if !strings.HasPrefix(a.body, "G") {
			continue
		}
		hdr, payload, _ := strings.Cut(a.body[1:], ";")
		if !strings.Contains(","+hdr+",", ",q=2,") {
			t.Fatalf("replayed Kitty APC %d missing q=2: %q", i, a.body)
		}
		for _, bad := range []string{",t=f", ",t=t", ",t=s", "a=q", ",d=a,", ",d=A,"} {
			if strings.Contains(","+hdr+",", bad) {
				t.Fatalf("replayed Kitty APC %d contains forbidden %q: %q", i, bad, a.body)
			}
		}
		if payload != "" && !isValidBase64Bytes([]byte(payload)) {
			t.Fatalf("replayed Kitty APC %d has non-base64 payload: %q", i, a.body)
		}
	}
}

func TestGraphicsKittyPassiveReconnectAndForegroundUntouched(t *testing.T) {
	t.Run("direct RGBA RGB PNG zlib chunked passive and reconnect", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(80, 24)
		defer d.vt.Close()

		v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v1)

		v2, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
		if err != nil {
			t.Fatal(err)
		}
		sim2 := newGraphicsTermSim(80, 24)
		defer sim2.close()
		sim2.write(nextPaint(t, v2))

		// 1. Direct RGBA (f=32, default) with q=0 omitted: primary gets raw verbatim,
		// passive gets canonical q=2 + C=1 at exact anchor (5, 3).
		rgba := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0xff}, 4) // 2x2 RGBA = 16 bytes
		rgbaB64 := base64.StdEncoding.EncodeToString(rgba)
		rawRGBA := fmt.Sprintf("\x1b[4;6H\x1b_Ga=T,s=2,v=2,c=4,r=2,i=7,p=1;%s\x1b\\", rgbaB64)
		d.output([]byte(rawRGBA))
		if got := string(nextPaint(t, v1)); got != rawRGBA {
			t.Fatalf("primary raw Kitty RGBA altered:\ngot:  %q\nwant: %q", got, rawRGBA)
		}
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		assertAllKittyQuietAndDirect(t, sim2.apcs)
		if len(sim2.apcs) != 2 {
			t.Fatalf("passive expected transmit+place (2 APCs), got %d: %+v", len(sim2.apcs), sim2.apcs)
		}
		if !strings.HasPrefix(sim2.apcs[0].body, "Ga=t,t=d,f=32,s=2,v=2,i=7,q=2;") || !strings.HasSuffix(sim2.apcs[0].body, ";"+rgbaB64) {
			t.Fatalf("passive transmit unexpected: %q", sim2.apcs[0].body)
		}
		if sim2.apcs[1].body != "Ga=p,i=7,p=1,c=4,r=2,C=1,q=2" || sim2.apcs[1].x != 5 || sim2.apcs[1].y != 3 {
			t.Fatalf("passive placement unexpected: %+v", sim2.apcs[1])
		}

		// 2. Unrelated text/spinner tick emits ZERO Kitty bytes on passive viewer.
		d.output([]byte("\x1b[24;1Hspinner-1"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if len(sim2.apcs) != 0 {
			t.Fatalf("spinner tick re-emitted Kitty APCs: %+v", sim2.apcs)
		}

		// 3. Second placement of already-uploaded i=7 does NOT re-upload pixels.
		d.output([]byte("\x1b[8;11H\x1b_Ga=p,i=7,p=2,c=4,r=2\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		assertAllKittyQuietAndDirect(t, sim2.apcs)
		if len(sim2.apcs) != 1 || sim2.apcs[0].body != "Ga=p,i=7,p=2,c=4,r=2,C=1,q=2" || sim2.apcs[0].x != 10 || sim2.apcs[0].y != 7 {
			t.Fatalf("second placement re-uploaded or misplaced: %+v", sim2.apcs)
		}

		// 4. Chunked PNG (f=100, >4096 b64 bytes) split across PTY reads with empty final m=0 chunk.
		bigPNG := makeSyntheticPNG(t, 64, 64)
		bigB64 := base64.StdEncoding.EncodeToString(bigPNG)
		if len(bigB64) <= 100 {
			t.Fatalf("synthetic PNG unexpectedly small: %d", len(bigB64))
		}
		mid := len(bigB64) / 2
		chunk1 := fmt.Sprintf("\x1b[12;3H\x1b_Ga=T,t=d,f=100,i=8,c=10,r=5,m=1;%s\x1b\\", bigB64[:mid])
		chunk2 := fmt.Sprintf("\x1b_Gm=1;%s\x1b\\", bigB64[mid:])
		chunk3 := "\x1b_Gm=0;\x1b\\"
		// Feed chunk1 split mid-escape to test split read resilience.
		d.output([]byte(chunk1[:len(chunk1)-7]))
		if got := string(nextPaint(t, v1)); got != chunk1[:len(chunk1)-7] {
			t.Fatalf("primary split chunk1 altered")
		}
		if v2.out.count != 0 {
			t.Fatalf("passive flushed incomplete APC mid-escape: %q", nextPaint(t, v2))
		}
		d.output([]byte(chunk1[len(chunk1)-7:]))
		nextPaint(t, v1)
		// Still m=1 -> passive must NOT receive partial image yet.
		sim2.clearEvents()
		for v2.out.count > 0 {
			sim2.write(nextPaint(t, v2))
		}
		if len(sim2.apcs) != 0 {
			t.Fatalf("passive received incomplete chunked upload during m=1: %+v", sim2.apcs)
		}
		d.output([]byte(chunk2))
		nextPaint(t, v1)
		d.output([]byte(chunk3))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		assertAllKittyQuietAndDirect(t, sim2.apcs)
		// Reassemble transmitted PNG from passive APCs and verify byte-for-byte equality.
		var reassembled strings.Builder
		sawPlace8 := false
		for _, a := range sim2.apcs {
			hdr, pay, _ := strings.Cut(a.body[1:], ";")
			if strings.HasPrefix(hdr, "a=t,") || strings.HasPrefix(hdr, "m=") {
				if len(pay) > graphicsMaxKittyReplyChunk {
					t.Fatalf("replayed Kitty chunk exceeded 4096 bytes: %d", len(pay))
				}
				reassembled.WriteString(pay)
			} else if strings.HasPrefix(hdr, "a=p,i=8,") {
				sawPlace8 = true
				if a.x != 2 || a.y != 11 {
					t.Fatalf("PNG placement anchor = (%d,%d), want (2,11)", a.x, a.y)
				}
			}
		}
		if !sawPlace8 || reassembled.String() != bigB64 {
			t.Fatalf("chunked PNG mismatch on passive: sawPlace=%v len=%d want=%d", sawPlace8, reassembled.Len(), len(bigB64))
		}

		// 5. Zlib-compressed RGB (f=24, o=z) + transmit-only a=t (i=42) for later placement.
		rgbRaw := bytes.Repeat([]byte{0xaa, 0xbb, 0xcc}, 16) // 4x4 RGB = 48 bytes
		rgbZ := base64.StdEncoding.EncodeToString(zlibCompress(t, rgbRaw))
		d.output([]byte(fmt.Sprintf("\x1b_Ga=t,f=24,o=z,s=4,v=4,i=42;%s\x1b\\", rgbZ)))
		nextPaint(t, v1)
		// Passive should NOT upload unused transmit-only i=42 yet.
		sim2.clearEvents()
		for v2.out.count > 0 {
			sim2.write(nextPaint(t, v2))
		}
		if len(sim2.apcs) != 0 {
			t.Fatalf("passive eagerly uploaded unplaced a=t image: %+v", sim2.apcs)
		}

		// Move cursor away from the last image before reconnecting so we prove
		// cursor restoration lands at canonical (10, 23), not at the last graphic.
		d.output([]byte("\x1b[24;11H"))
		nextPaint(t, v1)
		for v2.out.count > 0 {
			nextPaint(t, v2)
		}

		// 6. Reconnect after primary detaches: new primary receives ALL active placements
		// PLUS stored a=t image i=42 so future raw a=p,i=42 works natively.
		d.leave(v1, master)
		d.leave(v2, master)
		v3, err := d.join(nil, 3, request{Viewport: true, Cols: 80, Rows: 24}, master)
		if err != nil {
			t.Fatal(err)
		}
		sim3 := newGraphicsTermSim(80, 24)
		defer sim3.close()
		sim3.write(nextPaint(t, v3))
		assertAllKittyQuietAndDirect(t, sim3.apcs)
		var sawImg7, sawImg8, sawImg42, sawP1, sawP2, sawP8 bool
		for _, a := range sim3.apcs {
			switch {
			case strings.HasPrefix(a.body, "Ga=t,t=d,f=32,s=2,v=2,i=7,q=2;"):
				sawImg7 = true
			case strings.HasPrefix(a.body, "Ga=t,t=d,f=100,i=8,"):
				sawImg8 = true
			case strings.HasPrefix(a.body, "Ga=t,t=d,f=24,s=4,v=4,o=z,i=42,q=2;"):
				sawImg42 = true
			case a.body == "Ga=p,i=7,p=1,c=4,r=2,C=1,q=2" && a.x == 5 && a.y == 3:
				sawP1 = true
			case a.body == "Ga=p,i=7,p=2,c=4,r=2,C=1,q=2" && a.x == 10 && a.y == 7:
				sawP2 = true
			case a.body == "Ga=p,i=8,c=10,r=5,C=1,q=2" && a.x == 2 && a.y == 11:
				sawP8 = true
			}
		}
		if !sawImg7 || !sawImg8 || !sawImg42 || !sawP1 || !sawP2 || !sawP8 {
			t.Fatalf("reconnect primary missing graphics: img7=%v img8=%v img42=%v p1=%v p2=%v p8=%v apcs=%+v",
				sawImg7, sawImg8, sawImg42, sawP1, sawP2, sawP8, sim3.apcs)
		}
		if got := sim3.emu.CursorPosition(); got.X != 10 || got.Y != 23 {
			t.Fatalf("cursor not restored after graphics replay: got %v, want (10,23)", got)
		}
		assertTotalBytesInvariant(t, d.graphics)
	})

	t.Run("headless emission anonymous images multi-I ordering and virtual U=1", func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()

		pxA := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
		pxB := base64.StdEncoding.EncodeToString([]byte{5, 6, 7, 8})
		pxC := base64.StdEncoding.EncodeToString([]byte{9, 10, 11, 12})

		// Emit while completely headless (0 viewers):
		// - Anonymous a=T at (1, 1)
		// - Two distinct images sharing image number I=42 at (2, 3) and (2, 5)
		// - Unicode placeholder virtual placement U=1 for i=55
		d.output([]byte(
			"\x1b[2;2H\x1b_Ga=T,f=32,s=1,v=1,c=2,r=1;" + pxA + "\x1b\\" +
				"\x1b[4;3H\x1b_Ga=T,f=32,s=1,v=1,I=42,c=2,r=1;" + pxB + "\x1b\\" +
				"\x1b[6;3H\x1b_Ga=T,f=32,s=1,v=1,I=42,c=2,r=1;" + pxC + "\x1b\\" +
				"\x1b_Ga=T,U=1,f=32,s=1,v=1,i=55,c=3,r=2;" + pxA + "\x1b\\",
		))

		v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		sim := newGraphicsTermSim(80, 24)
		defer sim.close()
		sim.write(nextPaint(t, v1))
		assertAllKittyQuietAndDirect(t, sim.apcs)

		// Verify I=42 chronological interleaving: transmit pxB -> place at (2,3) -> transmit pxC -> place at (2,5),
		// and anonymous a=T is projected under a private projID (a=t + a=p,p=1) for targeted cleanup.
		var seqLog []string
		var anonProjID string
		for _, a := range sim.apcs {
			switch {
			case strings.Contains(a.body, "a=t,") && strings.Contains(a.body, "I=42") && strings.HasSuffix(a.body, ";"+pxB):
				seqLog = append(seqLog, "tB")
			case strings.Contains(a.body, "a=t,") && strings.Contains(a.body, "I=42") && strings.HasSuffix(a.body, ";"+pxC):
				seqLog = append(seqLog, "tC")
			case strings.HasPrefix(a.body, "Ga=p,I=42,") && a.x == 2 && a.y == 3:
				seqLog = append(seqLog, "pB")
			case strings.HasPrefix(a.body, "Ga=p,I=42,") && a.x == 2 && a.y == 5:
				seqLog = append(seqLog, "pC")
			case strings.HasPrefix(a.body, "Ga=t,t=d,f=32,s=1,v=1,i=") && strings.HasSuffix(a.body, ",q=2;"+pxA) && !strings.Contains(a.body, ",i=55,"):
				rest := strings.TrimPrefix(a.body, "Ga=t,t=d,f=32,s=1,v=1,i=")
				anonProjID, _, _ = strings.Cut(rest, ",")
				seqLog = append(seqLog, "tAnon")
			case anonProjID != "" && a.body == "Ga=p,i="+anonProjID+",p=1,c=2,r=1,C=1,q=2" && a.x == 1 && a.y == 1:
				seqLog = append(seqLog, "pAnon")
			case a.body == "Ga=p,i=55,c=3,r=2,U=1,q=2":
				seqLog = append(seqLog, "virt55")
			}
		}
		gotOrder := strings.Join(seqLog, ",")
		// tB must precede pB, which must precede tC, which must precede pC.
		idxTB := strings.Index(gotOrder, "tB")
		idxPB := strings.Index(gotOrder, "pB")
		idxTC := strings.Index(gotOrder, "tC")
		idxPC := strings.Index(gotOrder, "pC")
		if idxTB < 0 || idxPB < 0 || idxTC < 0 || idxPC < 0 || !(idxTB < idxPB && idxPB < idxTC && idxTC < idxPC) {
			t.Fatalf("I=42 chronological order broken: %q (apcs=%+v)", gotOrder, sim.apcs)
		}
		if !strings.Contains(gotOrder, "tAnon") || !strings.Contains(gotOrder, "pAnon") || !strings.Contains(gotOrder, "virt55") {
			t.Fatalf("missing anon projection or virtual placement: %q (apcs=%+v)", gotOrder, sim.apcs)
		}
		assertTotalBytesInvariant(t, d.graphics)
	})
}

func TestGraphicsSixelPassiveReconnectOverwriteAndErase(t *testing.T) {
	d := newDisplay(80, 24)
	defer d.vt.Close()

	v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v1)
	v2, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sim2 := newGraphicsTermSim(80, 24)
	defer sim2.close()
	sim2.write(nextPaint(t, v2))

	// 1. Sixel at (4, 2) with params 0;1;0: primary gets raw verbatim, passive gets canonical Sixel,
	// and ZERO Kitty APCs are emitted on a Sixel-only session.
	sixelBody := `"1;1;16;12#0;2;100;0;0#0!16~-!16~`
	rawSixel := "\x1b[3;5H\x1bP0;1;0q" + sixelBody + "\x1b\\"
	d.output([]byte(rawSixel))
	if got := string(nextPaint(t, v1)); got != rawSixel {
		t.Fatalf("primary raw Sixel altered: %q", got)
	}
	sim2.clearEvents()
	sim2.write(nextPaint(t, v2))
	if len(sim2.apcs) != 0 {
		t.Fatalf("Sixel-only session emitted unexpected Kitty APCs: %+v", sim2.apcs)
	}
	if len(sim2.sixels) != 1 || sim2.sixels[0].data != sixelBody || sim2.sixels[0].x != 4 || sim2.sixels[0].y != 2 {
		t.Fatalf("passive Sixel mismatch: %+v", sim2.sixels)
	}

	// 2. Spinner on unrelated row 23 does NOT re-emit Sixel on passive viewer.
	d.output([]byte("\x1b[24;1Htick"))
	nextPaint(t, v1)
	sim2.clearEvents()
	sim2.write(nextPaint(t, v2))
	if len(sim2.sixels) != 0 {
		t.Fatalf("unrelated row update redundantly re-emitted Sixel: %+v", sim2.sixels)
	}

	// 3. Text update on the SAME row OUTSIDE Sixel columns (col 50) repaints row 2 with \x1b[K,
	// so passive viewer MUST re-emit surviving Sixel after row 2 text!
	d.output([]byte("\x1b[3;51Hside-label"))
	nextPaint(t, v1)
	sim2.clearEvents()
	out := nextPaint(t, v2)
	sim2.write(out)
	if len(sim2.sixels) != 1 || sim2.sixels[0].x != 4 || sim2.sixels[0].y != 2 {
		t.Fatalf("same-row non-overlapping update failed to preserve Sixel: %+v", sim2.sixels)
	}
	if !strings.Contains(termLine(sim2.emu, 2), "side-label") {
		t.Fatalf("same-row text missing: %q", termLine(sim2.emu, 2))
	}
	// Verify Sixel appears AFTER the row text in the synchronized frame.
	if bytes.Index(out, []byte("side-label")) > bytes.Index(out, []byte("\x1bP0;1;0q")) {
		t.Fatalf("Sixel emitted before text EL would be erased by text repaint: %q", out)
	}

	// 4. Text overwrite INSIDE Sixel columns invalidates the Sixel (no zombie replay over text).
	d.output([]byte("\x1b[3;5HOVER"))
	nextPaint(t, v1)
	sim2.clearEvents()
	sim2.write(nextPaint(t, v2))
	if len(sim2.sixels) != 0 {
		t.Fatalf("overwritten Sixel was zombied over new text: %+v", sim2.sixels)
	}
	if !strings.Contains(termLine(sim2.emu, 2), "OVER") {
		t.Fatalf("overwriting text missing: %q", termLine(sim2.emu, 2))
	}

	// 5. Same-chunk overwrite: Sixel immediately overwritten by text in one output() call.
	d.output([]byte("\x1b[6;1H\x1bPq#0;2;0;100;0#0!8~\x1b\\\x1b[6;1HREPLACED"))
	nextPaint(t, v1)
	sim2.clearEvents()
	sim2.write(nextPaint(t, v2))
	if len(sim2.sixels) != 0 {
		t.Fatalf("same-chunk overwritten Sixel leaked: %+v", sim2.sixels)
	}

	// 6. Erase via EL (\x1b[2K) on a blank line with Sixel forces row repaint (\x1b[K) to wipe pixels.
	d.output([]byte("\x1b[10;1H\x1bPq#0;2;0;0;100#0!8~\x1b\\"))
	nextPaint(t, v1)
	sim2.clearEvents()
	sim2.write(nextPaint(t, v2))
	if len(sim2.sixels) != 1 {
		t.Fatalf("expected Sixel at row 9: %+v", sim2.sixels)
	}
	d.output([]byte("\x1b[10;1H\x1b[2K"))
	nextPaint(t, v1)
	eraseFrame := nextPaint(t, v2)
	if !bytes.Contains(eraseFrame, []byte("\x1b[10;1H")) || !bytes.Contains(eraseFrame, []byte("\x1b[K")) {
		t.Fatalf("erasing Sixel on blank row did not emit row clear: %q", eraseFrame)
	}
	if bytes.Contains(eraseFrame, []byte("\x1b[2J")) {
		t.Fatalf("erasing Sixel emitted destructive ED2: %q", eraseFrame)
	}

	// 7. DECSDM (?80h) anchors Sixel at (0,0) and reconnecting viewer receives it with ?80l reset.
	d.output([]byte("\x1b[?80h\x1b[15;20H\x1bPq#0;2;50;50;50#0!8~\x1b\\"))
	nextPaint(t, v1)
	sim2.clearEvents()
	frame80 := nextPaint(t, v2)
	sim2.write(frame80)
	if !bytes.Contains(frame80, []byte("\x1b[?80l")) || len(sim2.sixels) != 1 || sim2.sixels[0].x != 0 || sim2.sixels[0].y != 0 {
		t.Fatalf("DECSDM ?80h anchor failed: frame=%q sixels=%+v", frame80, sim2.sixels)
	}

	// Reconnect receives the Sixel cleanly.
	v3, err := d.join(nil, 3, request{Viewport: true, Cols: 80, Rows: 24}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sim3 := newGraphicsTermSim(80, 24)
	defer sim3.close()
	sim3.write(nextPaint(t, v3))
	if len(sim3.sixels) != 1 || sim3.sixels[0].x != 0 || sim3.sixels[0].y != 0 {
		t.Fatalf("reconnecting viewer missed DECSDM Sixel: %+v", sim3.sixels)
	}
	assertTotalBytesInvariant(t, d.graphics)
}

func TestGraphicsDifferentGeometryCroppingAndSafeDegradation(t *testing.T) {
	t.Run("larger smaller panned Kitty crop and Sixel safe degradation", func(t *testing.T) {
		d := newDisplay(120, 40)
		defer d.vt.Close()

		owner, err := d.join(nil, 1, request{Viewport: true, Cols: 120, Rows: 40}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, owner)

		// Put text at bottom row 39 so a 60x20 passive viewport pans to origin (0, 20).
		png200x100 := makeSyntheticPNG(t, 200, 100)
		pngB64 := base64.StdEncoding.EncodeToString(png200x100)
		pxSmall := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})

		// - Kitty i=1 at (10, 15) with c=20, r=10 -> rows 15..24 -> top 5 rows clipped by origin.Y=20!
		// - Kitty i=2 at (5, 25) with c=10, r=5 -> completely inside 60x20 viewport at (5, 5)!
		// - Kitty i=3 at (0, 2) with c=10, r=5 -> completely above origin.Y=20 (must be omitted)!
		// - Kitty i=4 at (55, 25) with NO c/r (200x100 px -> est 25x7) -> overflows right without explicit c/r -> safe degradation!
		// - Sixel 1 at (2, 26) 16x12 px -> fits cleanly at (2, 6)!
		// - Sixel 2 at (2, 18) 16x12 px -> above origin.Y=20 -> omitted!
		// - Sixel 3 at (2, 38) 16x120 px (20 bands = 120px) -> would scroll past row 19 -> safely degraded!
		tallSixel := "#0;2;100;0;0#0" + strings.Repeat("!16~-", 19) + "!16~"
		d.output([]byte(
			"\x1b[40;1Hfooter-row-39" +
				"\x1b[16;11H\x1b_Ga=T,f=100,i=1,p=1,c=20,r=10;" + pngB64 + "\x1b\\" +
				"\x1b[26;6H\x1b_Ga=T,f=32,s=1,v=1,i=2,p=1,c=10,r=5;" + pxSmall + "\x1b\\" +
				"\x1b[3;1H\x1b_Ga=T,f=32,s=1,v=1,i=3,p=1,c=10,r=5;" + pxSmall + "\x1b\\" +
				"\x1b[26;56H\x1b_Ga=T,f=100,i=4;" + pngB64 + "\x1b\\" +
				"\x1b[27;3H\x1bPq#0;2;0;100;0#0!16~-!16~\x1b\\" +
				"\x1b[19;3H\x1bPq#0;2;0;0;100#0!16~-!16~\x1b\\" +
				"\x1b[39;3H\x1bPq" + tallSixel + "\x1b\\",
		))
		nextPaint(t, owner)

		// 1. Larger passive viewer (150x50): sees all 4 Kitty placements uncropped + non-scrolling Sixels.
		big, err := d.join(nil, 2, request{Viewport: true, Cols: 150, Rows: 50}, nil)
		if err != nil {
			t.Fatal(err)
		}
		simBig := newGraphicsTermSim(150, 50)
		defer simBig.close()
		simBig.write(nextPaint(t, big))
		assertAllKittyQuietAndDirect(t, simBig.apcs)
		bigPlaces := 0
		for _, a := range simBig.apcs {
			if strings.HasPrefix(a.body, "Ga=p,") {
				bigPlaces++
			}
		}
		if bigPlaces != 4 {
			t.Fatalf("larger passive viewer expected 4 Kitty placements, got %d: %+v", bigPlaces, simBig.apcs)
		}
		if len(simBig.sixels) != 3 {
			// On 150x50, row 38 + 10 rows = 48 <= 50, so even tallSixel fits without scrolling!
			t.Fatalf("larger passive viewer expected 3 Sixels, got %d: %+v", len(simBig.sixels), simBig.sixels)
		}

		// 2. Smaller passive viewer (60x20, origin=(0,20)):
		small, err := d.join(nil, 3, request{Viewport: true, Cols: 60, Rows: 20}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if small.origin.X != 0 || small.origin.Y != 20 {
			t.Fatalf("small origin = %v, want (0,20)", small.origin)
		}
		simSmall := newGraphicsTermSim(60, 20)
		defer simSmall.close()
		simSmall.write(nextPaint(t, small))
		assertAllKittyQuietAndDirect(t, simSmall.apcs)

		var sawCropped1, sawFull2, sawBad3, sawBad4 bool
		for _, a := range simSmall.apcs {
			switch {
			case a.body == "Ga=p,i=1,p=1,y=50,w=200,h=50,c=20,r=5,C=1,q=2" && a.x == 10 && a.y == 0:
				sawCropped1 = true
			case a.body == "Ga=p,i=2,p=1,c=10,r=5,C=1,q=2" && a.x == 5 && a.y == 5:
				sawFull2 = true
			case strings.Contains(a.body, "i=3"):
				sawBad3 = true
			case strings.Contains(a.body, "i=4"):
				sawBad4 = true
			}
		}
		if !sawCropped1 || !sawFull2 || sawBad3 || sawBad4 {
			t.Fatalf("smaller passive Kitty projection wrong: cropped1=%v full2=%v bad3=%v bad4=%v apcs=%+v",
				sawCropped1, sawFull2, sawBad3, sawBad4, simSmall.apcs)
		}
		if len(simSmall.sixels) != 1 || simSmall.sixels[0].x != 2 || simSmall.sixels[0].y != 6 {
			t.Fatalf("smaller passive Sixel projection wrong (must omit top-clipped & bottom-scrolling): %+v", simSmall.sixels)
		}
	})

	t.Run("canonical shrink shifts placements and drops scrolled-off", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(80, 24)
		defer d.vt.Close()
		v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v1)

		px := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
		d.output([]byte(
			"\x1b[2;1H\x1b_Ga=T,f=32,s=1,v=1,i=1,c=4,r=2;" + px + "\x1b\\" +
				"\x1b[20;1H\x1b_Ga=T,f=32,s=1,v=1,i=2,c=4,r=2;" + px + "\x1b\\" +
				"\x1b[24;1Hprompt>",
		))
		nextPaint(t, v1)

		// Shrink canonical PTY 80x24 -> 80x10 (shifts dy = 14 rows off top):
		// i=1 (row 1 -> -13) dropped; i=2 (row 19 -> row 5) survives!
		if err := d.resize(v1, master, 80, 10); err != nil {
			t.Fatal(err)
		}
		v2, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 10}, master)
		if err != nil {
			t.Fatal(err)
		}
		sim := newGraphicsTermSim(80, 10)
		defer sim.close()
		sim.write(nextPaint(t, v2))
		assertAllKittyQuietAndDirect(t, sim.apcs)
		saw1, saw2 := false, false
		for _, a := range sim.apcs {
			if strings.HasPrefix(a.body, "Ga=p,i=1,") {
				saw1 = true
			}
			if a.body == "Ga=p,i=2,c=4,r=2,C=1,q=2" && a.x == 0 && a.y == 5 {
				saw2 = true
			}
		}
		if saw1 || !saw2 {
			t.Fatalf("after shrink expected only i=2 at (0,5): saw1=%v saw2=%v apcs=%+v", saw1, saw2, sim.apcs)
		}
		assertTotalBytesInvariant(t, d.graphics)
	})
}

func TestGraphicsDeletionsScrollResetsAltScreenResyncAndCleanup(t *testing.T) {
	t.Run("all Kitty deletion selectors lowercase vs uppercase free", func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()
		v1, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		nextPaint(t, v1)
		v2, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		sim2 := newGraphicsTermSim(80, 24)
		defer sim2.close()
		sim2.write(nextPaint(t, v2))

		px := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
		d.output([]byte(
			"\x1b[1;1H\x1b_Ga=T,f=32,s=1,v=1,i=10,p=1,c=4,r=2,z=-1;" + px + "\x1b\\" +
				"\x1b[1;10H\x1b_Ga=p,i=10,p=2,c=4,r=2,z=5\x1b\\" +
				"\x1b[5;1H\x1b_Ga=T,f=32,s=1,v=1,i=11,p=1,c=4,r=2,z=2;" + px + "\x1b\\" +
				"\x1b[10;1H\x1b_Ga=T,f=32,s=1,v=1,i=12,p=1,c=4,r=2,z=2;" + px + "\x1b\\" +
				"\x1b[15;1H\x1b_Ga=T,f=32,s=1,v=1,I=77,c=4,r=2;" + px + "\x1b\\",
		))
		nextPaint(t, v1)
		sim2.write(nextPaint(t, v2))

		// d=i with p=1 deletes only p=1 of i=10 (keeps p=2 and stored image i=10).
		d.output([]byte("\x1b_Ga=d,d=i,i=10,p=1\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if len(sim2.apcs) != 1 || sim2.apcs[0].body != "Ga=d,d=i,i=10,p=1,q=2" {
			t.Fatalf("d=i,p=1 passive diff wrong: %+v", sim2.apcs)
		}
		// Re-placing i=10,p=1 must NOT re-upload i=10 pixels.
		d.output([]byte("\x1b[1;1H\x1b_Ga=p,i=10,p=1,c=4,r=2,z=-1\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if len(sim2.apcs) != 1 || !strings.HasPrefix(sim2.apcs[0].body, "Ga=p,i=10,p=1,") {
			t.Fatalf("re-place after lowercase delete re-uploaded image: %+v", sim2.apcs)
		}

		// d=c deletes placement at cursor (0, 0) -> removes i=10,p=1.
		d.output([]byte("\x1b[1;1H\x1b_Ga=d,d=c\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if len(sim2.apcs) != 1 || sim2.apcs[0].body != "Ga=d,d=i,i=10,p=1,q=2" {
			t.Fatalf("d=c passive diff wrong: %+v", sim2.apcs)
		}

		// d=q deletes at 1-based cell (10, 1) with z=5 -> removes i=10,p=2.
		d.output([]byte("\x1b_Ga=d,d=q,x=10,y=1,z=5\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if len(sim2.apcs) != 1 || sim2.apcs[0].body != "Ga=d,d=i,i=10,p=2,q=2" {
			t.Fatalf("d=q passive diff wrong: %+v", sim2.apcs)
		}

		// d=I frees image i=10 completely -> passive receives d=I,i=10,q=2!
		d.output([]byte("\x1b_Ga=d,d=I,i=10\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if len(sim2.apcs) != 1 || sim2.apcs[0].body != "Ga=d,d=I,i=10,q=2" {
			t.Fatalf("d=I passive cleanup wrong: %+v", sim2.apcs)
		}
		if d.graphics.findKittyImage(10, 0) != nil {
			t.Fatal("d=I did not free stored image 10")
		}

		// d=y deletes row 5 (1-based y=5 -> 0-based row 4 -> hits i=11 at row 4..5).
		d.output([]byte("\x1b_Ga=d,d=y,y=5\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if len(sim2.apcs) != 1 || sim2.apcs[0].body != "Ga=d,d=i,i=11,p=1,q=2" {
			t.Fatalf("d=y passive diff wrong: %+v", sim2.apcs)
		}

		// d=R deletes & frees ID range [11, 12] (frees both i=11 and i=12).
		d.output([]byte("\x1b_Ga=d,d=R,x=11,y=12\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if d.graphics.findKittyImage(11, 0) != nil || d.graphics.findKittyImage(12, 0) != nil {
			t.Fatal("d=R did not free range [11,12]")
		}

		// d=N deletes & frees image number I=77.
		d.output([]byte("\x1b_Ga=d,d=N,I=77\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if d.graphics.findKittyImage(0, 77) != nil || len(d.graphics.screens[0].placements) != 0 {
			t.Fatalf("d=N did not delete/free I=77: imgs=%d pls=%d", len(d.graphics.images), len(d.graphics.screens[0].placements))
		}
		assertTotalBytesInvariant(t, d.graphics)
	})

	t.Run("in-order scroll tracking within single chunk and alt-screen preservation", func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()
		v1, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		nextPaint(t, v1)

		pxA := base64.StdEncoding.EncodeToString([]byte{1, 1, 1, 1})
		pxB := base64.StdEncoding.EncodeToString([]byte{2, 2, 2, 2})

		// Single chunk: place i=1 at bottom row 23, scroll 3 lines via \r\n\r\n\r\n, place i=2 at row 23.
		d.output([]byte(
			"\x1b[24;1H\x1b_Ga=T,f=32,s=1,v=1,i=1,p=1,c=2,r=1;" + pxA + "\x1b\\" +
				"\r\n\r\n\r\n" +
				"\x1b_Ga=T,f=32,s=1,v=1,i=2,p=1,c=2,r=1;" + pxB + "\x1b\\",
		))
		nextPaint(t, v1)

		// Also test CSI S (scroll up 2) and CSI T (scroll down 1): net -1 row -> i=1 at 19, i=2 at 22.
		d.output([]byte("\x1b[2S\x1b[1T"))
		nextPaint(t, v1)

		v2, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		sim2 := newGraphicsTermSim(80, 24)
		defer sim2.close()
		sim2.write(nextPaint(t, v2))
		var row1, row2 = -1, -1
		for _, a := range sim2.apcs {
			if strings.HasPrefix(a.body, "Ga=p,i=1,") {
				row1 = a.y
			}
			if strings.HasPrefix(a.body, "Ga=p,i=2,") {
				row2 = a.y
			}
		}
		if row1 != 19 || row2 != 22 {
			t.Fatalf("in-order scroll positions wrong: i=1 row=%d (want 19), i=2 row=%d (want 22)", row1, row2)
		}

		// Enter alt screen, place i=3 on alt screen, exit alt screen -> main placements (i=1, i=2) restored!
		d.output([]byte("\x1b[?1049h\x1b[2;2H\x1b_Ga=T,f=32,s=1,v=1,i=3,p=1,c=2,r=1;" + pxA + "\x1b\\"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if !sim2.emu.IsAltScreen() {
			t.Fatal("passive did not enter alt screen")
		}
		sawAlt3 := false
		for _, a := range sim2.apcs {
			if a.body == "Ga=p,i=3,p=1,c=2,r=1,C=1,q=2" && a.x == 1 && a.y == 1 && a.alt {
				sawAlt3 = true
			}
		}
		if !sawAlt3 {
			t.Fatalf("passive missing alt-screen placement i=3: %+v", sim2.apcs)
		}

		d.output([]byte("\x1b[?1049l"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		if sim2.emu.IsAltScreen() {
			t.Fatal("passive did not exit alt screen")
		}
		sawMain1, sawMain2 := false, false
		for _, a := range sim2.apcs {
			if a.body == "Ga=p,i=1,p=1,c=2,r=1,C=1,q=2" && a.y == 19 {
				sawMain1 = true
			}
			if a.body == "Ga=p,i=2,p=1,c=2,r=1,C=1,q=2" && a.y == 22 {
				sawMain2 = true
			}
		}
		if !sawMain1 || !sawMain2 {
			t.Fatalf("exiting alt screen did not restore main placements: saw1=%v saw2=%v apcs=%+v", sawMain1, sawMain2, sim2.apcs)
		}

		// RIS clears everything and sends targeted d=I cleanup ONLY for images v2 tracked
		// (never synthetic blanket d=A/d=a), and sends ZERO Kitty APCs to a new post-RIS viewer.
		d.output([]byte("\x1bc"))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		assertAllKittyQuietAndDirect(t, sim2.apcs)
		sawDel1, sawDel2, sawDel3 := false, false, false
		for _, a := range sim2.apcs {
			switch a.body {
			case "Ga=d,d=I,i=1,q=2":
				sawDel1 = true
			case "Ga=d,d=I,i=2,q=2":
				sawDel2 = true
			case "Ga=d,d=I,i=3,q=2":
				sawDel3 = true
			}
		}
		if !sawDel1 || !sawDel2 || !sawDel3 {
			t.Fatalf("RIS did not emit targeted d=I cleanup for tracked images: %+v", sim2.apcs)
		}
		if len(d.graphics.images) != 0 || d.graphics.totalBytes != 0 {
			t.Fatalf("RIS left graphics memory retained: imgs=%d bytes=%d", len(d.graphics.images), d.graphics.totalBytes)
		}

		vPostRIS, _ := d.join(nil, 3, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		simPost := newGraphicsTermSim(80, 24)
		defer simPost.close()
		simPost.write(nextPaint(t, vPostRIS))
		if len(simPost.apcs) != 0 {
			t.Fatalf("brand-new post-RIS viewer received unnecessary Kitty APCs: %+v", simPost.apcs)
		}
	})

	t.Run("scrollback enter-return picker redraw and deferred push failure resync", func(t *testing.T) {
		d := newDisplay(80, 10)
		defer d.vt.Close()
		v1, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 10}, nil)
		nextPaint(t, v1)

		var lines bytes.Buffer
		for i := range 20 {
			fmt.Fprintf(&lines, "line-%02d\r\n", i)
		}
		px := base64.StdEncoding.EncodeToString([]byte{3, 4, 5, 6})
		lines.WriteString("\x1b[2;3H\x1b_Ga=T,f=32,s=1,v=1,i=20,p=1,c=2,r=1;" + px + "\x1b\\")
		lines.WriteString("\x1b[5;1H\x1bPq#0;2;0;100;0#0!8~\x1b\\")
		d.output(lines.Bytes())
		nextPaint(t, v1)

		// 1. Scroll into history: single atomic frame hides ONLY tracked placement i=20,p=1 (never d=a/d=A).
		d.scroll(v1, 5)
		if v1.out.count != 1 {
			t.Fatalf("expected 1 atomic history frame, got %d", v1.out.count)
		}
		histFrame := nextPaint(t, v1)
		if !bytes.Contains(histFrame, []byte("\x1b_Ga=d,d=i,i=20,p=1,q=2\x1b\\")) {
			t.Fatalf("entering history did not emit targeted placement clear: %q", histFrame)
		}
		if bytes.Contains(histFrame, []byte("d=a")) || bytes.Contains(histFrame, []byte("d=A")) {
			t.Fatalf("entering history emitted forbidden blanket delete: %q", histFrame)
		}
		// Return to live: re-places i=20 WITHOUT re-uploading pixels, and restores Sixel!
		d.scroll(v1, 0)
		sim := newGraphicsTermSim(80, 10)
		defer sim.close()
		sim.write(nextPaint(t, v1))
		assertAllKittyQuietAndDirect(t, sim.apcs)
		if len(sim.apcs) != 1 || sim.apcs[0].body != "Ga=p,i=20,p=1,c=2,r=1,C=1,q=2" {
			t.Fatalf("return from history should reuse uploaded Kitty image: %+v", sim.apcs)
		}
		if len(sim.sixels) != 1 || sim.sixels[0].y != 4 {
			t.Fatalf("return from history lost Sixel: %+v", sim.sixels)
		}

		// 2. Picker round-trip (Op:"redraw" sets v1.syncModes=true) emits targeted d=I,i=20 (never d=A) + re-upload + placement + Sixel.
		v1.alt, v1.focusMode, v1.syncModes = false, false, true
		v1.caps.resetTerminalState()
		d.refresh(v1)
		sim.clearEvents()
		sim.write(nextPaint(t, v1))
		assertAllKittyQuietAndDirect(t, sim.apcs)
		if len(sim.apcs) < 3 || sim.apcs[0].body != "Ga=d,d=I,i=20,q=2" || !strings.HasPrefix(sim.apcs[1].body, "Ga=t,") || sim.apcs[2].body != "Ga=p,i=20,p=1,c=2,r=1,C=1,q=2" {
			t.Fatalf("picker redraw did not perform targeted Kitty resync: %+v", sim.apcs)
		}
		if len(sim.sixels) != 1 {
			t.Fatalf("picker redraw did not restore Sixel: %+v", sim.sixels)
		}

		// 3a. Busy-queue deferral on passive viewer delivers delta i=21 without re-uploading i=20.
		v2, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 10}, nil)
		sim2 := newGraphicsTermSim(80, 10)
		defer sim2.close()
		sim2.write(nextPaint(t, v2))
		v2.writing = true
		filler := bytes.Repeat([]byte("x"), 1<<20)
		for v2.out.push(filler) {
		}
		d.output([]byte("\x1b[3;3H\x1b_Ga=T,f=32,s=1,v=1,i=21,p=1,c=2,r=1;" + px + "\x1b\\"))
		nextPaint(t, v1)
		for {
			_, dirty, ok := v2.out.next()
			if !ok {
				t.Fatal("queue closed unexpectedly")
			}
			if dirty {
				d.flushProjected(v2)
				break
			}
		}
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		assertAllKittyQuietAndDirect(t, sim2.apcs)
		if len(sim2.apcs) != 2 || !strings.HasPrefix(sim2.apcs[0].body, "Ga=t,") || sim2.apcs[1].body != "Ga=p,i=21,p=1,c=2,r=1,C=1,q=2" {
			t.Fatalf("busy deferral delta wrong: %+v", sim2.apcs)
		}

		// 3b. Actual v.out.push failure inside paint() marks graphics desynced and targeted-resyncs on flushProjected.
		v2.out.mu.Lock()
		v2.out.bytes = viewerQueueBudget - 4
		v2.out.mu.Unlock()
		d.Lock()
		d.paint(v2, true) // push fails -> sets v2.syncModes=true, graphicsMarkDesynced, markDirty
		d.Unlock()
		if !v2.syncModes || !v2.graphics.desynced {
			t.Fatalf("failed push did not mark desynced: syncModes=%v desynced=%v", v2.syncModes, v2.graphics.desynced)
		}
		v2.out.mu.Lock()
		v2.out.bytes = 0
		v2.out.mu.Unlock()
		_, dirty, ok := v2.out.next()
		if !ok || !dirty {
			t.Fatalf("expected dirty wakeup after push failure: dirty=%v ok=%v", dirty, ok)
		}
		d.flushProjected(v2)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		assertAllKittyQuietAndDirect(t, sim2.apcs)
		sawDel20, sawDel21, saw20, saw21 := false, false, false, false
		for _, a := range sim2.apcs {
			switch {
			case a.body == "Ga=d,d=I,i=20,q=2":
				sawDel20 = true
			case a.body == "Ga=d,d=I,i=21,q=2":
				sawDel21 = true
			case strings.HasPrefix(a.body, "Ga=p,i=20,"):
				saw20 = true
			case strings.HasPrefix(a.body, "Ga=p,i=21,"):
				saw21 = true
			}
		}
		if !sawDel20 || !sawDel21 || !saw20 || !saw21 {
			t.Fatalf("push-failure targeted resync wrong: del20=%v del21=%v saw20=%v saw21=%v apcs=%+v", sawDel20, sawDel21, saw20, saw21, sim2.apcs)
		}
	})

	t.Run("promotion demotion no-duplicate DECSTR and image replacement", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(80, 24)
		defer d.vt.Close()
		v1, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v1)
		v2, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
		sim2 := newGraphicsTermSim(80, 24)
		defer sim2.close()
		sim2.write(nextPaint(t, v2))

		px1 := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
		px2 := base64.StdEncoding.EncodeToString([]byte{9, 8, 7, 6})
		// Emit placed i=7 AND transmit-only i=42.
		d.output([]byte(
			"\x1b[2;2H\x1b_Ga=T,f=32,s=1,v=1,i=7,p=1,c=2,r=1;" + px1 + "\x1b\\" +
				"\x1b_Ga=t,f=32,s=1,v=1,i=42;" + px2 + "\x1b\\",
		))
		nextPaint(t, v1)
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		// v2 has i=7 placed, NOT i=42 yet.
		if len(sim2.apcs) != 2 {
			t.Fatalf("passive expected only i=7 transmit+place, got %+v", sim2.apcs)
		}

		// Promote v2 to primary at same size: must upload stored i=42 WITHOUT duplicating i=7!
		if err := d.activate(v2, master); err != nil {
			t.Fatal(err)
		}
		sim2.clearEvents()
		sim2.write(nextPaint(t, v2))
		assertAllKittyQuietAndDirect(t, sim2.apcs)
		if len(sim2.apcs) != 1 || !strings.HasPrefix(sim2.apcs[0].body, "Ga=t,t=d,f=32,s=1,v=1,i=42,q=2;") {
			t.Fatalf("promoted primary duplicated existing i=7 or missed stored i=42: %+v", sim2.apcs)
		}
		// Demoted v1 already shows i=7,p=1 at the exact same (1,1): ZERO blanket deletes and ZERO duplicate re-placement.
		sim1 := newGraphicsTermSim(80, 24)
		defer sim1.close()
		sim1.write(nextPaint(t, v1))
		assertAllKittyQuietAndDirect(t, sim1.apcs)
		if len(sim1.apcs) != 0 {
			t.Fatalf("same-size demoted v1 emitted redundant Kitty deletes/placements: %+v", sim1.apcs)
		}

		// Replacing i=7 with new pixels updates passive v1 cleanly (no duplicate placement).
		d.output([]byte("\x1b[4;4H\x1b_Ga=T,f=32,s=1,v=1,i=7,p=1,c=2,r=1;" + px2 + "\x1b\\"))
		nextPaint(t, v2)
		sim1.clearEvents()
		sim1.write(nextPaint(t, v1))
		assertAllKittyQuietAndDirect(t, sim1.apcs)
		sawNewTransmit, sawNewPlace := false, false
		for _, a := range sim1.apcs {
			if strings.HasPrefix(a.body, "Ga=t,t=d,f=32,s=1,v=1,i=7,q=2;"+px2) {
				sawNewTransmit = true
			}
			if a.body == "Ga=p,i=7,p=1,c=2,r=1,C=1,q=2" && a.x == 3 && a.y == 3 {
				sawNewPlace = true
			}
		}
		if !sawNewTransmit || !sawNewPlace {
			t.Fatalf("image replacement did not update passive cleanly: %+v", sim1.apcs)
		}

		// DECSTR aborts an incomplete m=1 upload without erasing existing retained image i=7.
		d.output([]byte("\x1b_Ga=T,f=32,s=1,v=1,i=99,m=1;" + px1[:4] + "\x1b\\\x1b[!p"))
		nextPaint(t, v2)
		if d.graphics.pending.active {
			t.Fatal("DECSTR did not abort pending chunked upload")
		}
		if d.graphics.findKittyImage(7, 0) == nil || len(d.graphics.screens[0].placements) != 1 {
			t.Fatalf("DECSTR unexpectedly deleted existing image i=7")
		}
		assertTotalBytesInvariant(t, d.graphics)
	})
}

func TestGraphicsSecurityNoUnsafeReplayAndMalformedBoundaries(t *testing.T) {
	t.Run("no host file shm temp unlink OSC52 queries or animation replay", func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()
		v1, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		nextPaint(t, v1)
		v2, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		nextPaint(t, v2)

		// Create a real private synthetic temp file and verify broker NEVER reads or unlinks it.
		tmpFile := filepath.Join(t.TempDir(), "secret.png")
		if err := os.WriteFile(tmpFile, makeSyntheticPNG(t, 2, 2), 0600); err != nil {
			t.Fatal(err)
		}
		pathB64 := base64.StdEncoding.EncodeToString([]byte(tmpFile))
		shmB64 := base64.StdEncoding.EncodeToString([]byte("/ax-test-shm"))

		unsafeStream := strings.Join([]string{
			"\x1b_Ga=T,t=f,f=100,i=1;" + pathB64 + "\x1b\\",
			"\x1b_Ga=T,t=t,f=100,i=2;" + pathB64 + "\x1b\\",
			"\x1b_Ga=T,t=s,f=32,s=1,v=1,i=3;" + shmB64 + "\x1b\\",
			"\x1b_Ga=t,t=f,f=100,i=4,m=1;" + pathB64[:8] + "\x1b\\\x1b_Gm=0;" + pathB64[8:] + "\x1b\\",
			"\x1b_Ga=p,i=4\x1b\\",
			"\x1b_Ga=q,i=99,s=1,v=1,f=24;AAAA\x1b\\",
			"\x1b_Ga=f,i=1,s=1,v=1;AAAA\x1b\\",
			"\x1b_Ga=a,i=1,s=3\x1b\\",
			"\x1b_Ga=T,f=32,s=1,v=1,i=5,S=4,O=0;AAAA\x1b\\",
			"\x1b_Ga=T,f=32,s=1,v=1,i=6,P=1,Q=1;AAAA\x1b\\",
			"\x1b]52;c;c2VjcmV0\x07",
			"\x1b]9;notify-secret\x07",
			"\x1b]99;i=1;kitty-notify\x1b\\",
			"\x1b]1337;File=inline=1:c2VjcmV0\x07",
			"\x1b[6n\x1b[c\x1b[?u",
			"\x1bP+q544e\x1b\\\x1bP$qm\x1b\\",
			"\x1b_NonKittyAPC\x1b\\",
		}, "")
		d.output([]byte(unsafeStream))
		nextPaint(t, v1)

		// Temp file must still exist untouched.
		if _, err := os.Stat(tmpFile); err != nil {
			t.Fatalf("temp file was unlinked/touched by broker: %v", err)
		}

		// Passive viewer and brand-new reconnecting viewer must receive ZERO of the unsafe sequences.
		var passiveOut bytes.Buffer
		for v2.out.count > 0 {
			passiveOut.Write(nextPaint(t, v2))
		}
		v3, _ := d.join(nil, 3, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		reconOut := nextPaint(t, v3)

		for name, out := range map[string]string{"passive": passiveOut.String(), "reconnect": string(reconOut)} {
			for _, forbidden := range []string{
				pathB64, shmB64, "t=f", "t=t", "t=s", "a=q", "a=f", "a=a",
				"52;c;", "c2VjcmV0", "notify-secret", "kitty-notify",
				"1337;File", "\x1b[6n", "\x1b[c", "\x1b[?u", "+q544e", "$qm", "NonKittyAPC",
			} {
				if strings.Contains(out, forbidden) {
					t.Fatalf("%s leaked unsafe sequence %q: %q", name, forbidden, out)
				}
			}
		}
		if len(d.graphics.images) != 0 || len(d.graphics.screens[0].placements) != 0 || d.graphics.totalBytes != 0 {
			t.Fatalf("unsafe payloads retained in graphics store: imgs=%d pls=%d bytes=%d",
				len(d.graphics.images), len(d.graphics.screens[0].placements), d.graphics.totalBytes)
		}
	})

	t.Run("malformed Kitty and Sixel boundary rejections", func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()

		// Build a 1 KiB zlib bomb expanding to > graphicsMaxKittyZlibOut (5 MiB zeros).
		bomb := zlibCompress(t, make([]byte, graphicsMaxKittyZlibOut+64))
		bombB64 := base64.StdEncoding.EncodeToString(bomb)

		// Build a valid PNG header with trailing garbage after IEND.
		goodPNG := makeSyntheticPNG(t, 2, 2)
		trailingPNG := append(bytes.Clone(goodPNG), []byte("GARBAGE")...)

		// Build a fake PNG with oversized 65535x65535 IHDR dimensions.
		hugePNG := bytes.Clone(goodPNG)
		binary.BigEndian.PutUint32(hugePNG[16:20], 65535)
		binary.BigEndian.PutUint32(hugePNG[20:24], 65535)

		malformed := []string{
			// Bad Kitty headers & base64
			"\x1b_Ga=T,f=32,s=1,v=1;!!!NOT_B64!!!\x1b\\",
			"\x1b_Ga=T,f=32,s=1,v=1;AA=A\x1b\\",
			"\x1b_Ga=T,f=32,s=1,v=1;A\x1b\\",
			"\x1b_Ga=T,f=32,s=1,v=1;AAAA;EXTRA\x1b\\",
			"\x1b_Ga=T,f=32,s=1,v=1,;AAAA\x1b\\",
			"\x1b_Ga=T,f=32,s=1,s=1,v=1;AAAA\x1b\\",
			"\x1b_Ga=T,f=32,s=-1,v=1;AAAA\x1b\\",
			"\x1b_Ga=T,f=32,s=99999999999,v=1;AAAA\x1b\\",
			"\x1b_Ga=T,f=99,s=1,v=1;AAAA\x1b\\",
			"\x1b_Ga=T,f=32,s=2,v=2;AAAA\x1b\\",                                             // wrong byte len (4 != 16)
			"\x1b_Ga=T,f=24,s=2,v=2;AAAA\x1b\\",                                             // wrong byte len (4 != 12)
			"\x1b_Ga=T,f=32,s=1,v=1,i=1,I=2;AAAA\x1b\\",                                     // both i and I
			"\x1b_Ga=T,U=1,f=32,s=1,v=1;AAAA\x1b\\",                                         // anonymous U=1
			"\x1b_Ga=T,f=100;QUFBQQ==\x1b\\",                                                // fake PNG "AAAA"
			"\x1b_Ga=T,f=100;" + base64.StdEncoding.EncodeToString(goodPNG[:20]) + "\x1b\\", // truncated PNG
			"\x1b_Ga=T,f=100;" + base64.StdEncoding.EncodeToString(trailingPNG) + "\x1b\\",  // trailing after IEND
			"\x1b_Ga=T,f=100;" + base64.StdEncoding.EncodeToString(hugePNG) + "\x1b\\",      // huge IHDR dims
			"\x1b_Ga=T,f=32,o=z,s=2048,v=1024;" + bombB64 + "\x1b\\",                        // >4 MiB expected zlib bomb
			"\x1b_Ga=T,f=32,o=z,s=1,v=1;" + bombB64 + "\x1b\\",                              // expanding past expectedLen
			"\x1b_Ga=T,f=32,o=z,s=1,v=1;AAAA\x1b\\",                                         // invalid zlib stream
			"\x1b_Ga=T,f=32,s=1,v=1,x=5,y=5;AAAA\x1b\\",                                     // crop out of bounds
			"\x1b_Ga=T,foo=bar,f=32,s=1,v=1;AAAA\x1b\\",                                     // unknown key
			// Bad Sixels
			"\x1bPq\x1b\\",
			"\x1bP1;2;3;4q~\x1b\\",                          // > 3 params
			"\x1bP99;0;0q~\x1b\\",                           // P1 out of range
			"\x1bP0;9;0q~\x1b\\",                            // P2 out of range
			"\x1bP0:1q~\x1b\\",                              // subparam
			"\x1bPq!999999999~\x1b\\",                       // RLE bomb
			"\x1bPq!3000~!3000~\x1b\\",                      // horizontal > 4096
			"\x1bPq" + strings.Repeat("~-", 700) + "\x1b\\", // vertical > 4096
			"\x1bPq\"1;1;99999;99999~\x1b\\",                // raster bomb
			"\x1bPq#0;3;0;0;0~\x1b\\",                       // invalid Pu=3
			"\x1bPq#0;2;101;0;0~\x1b\\",                     // RGB > 100
			"\x1bPqBAD BYTES\x1b\\",                         // illegal space byte (0x20)
			"\x1bPq~foo:bar<baz>\x1b\\",                     // illegal ':', '<', '>'
			"\x1bPq123;456~\x1b\\",                          // stray digits/semicolon outside command
			"\x1bPq~\x07~\x1b\\",                            // embedded C0 BEL
			"\x1bPq~\x7f~\x1b\\",                            // embedded DEL
			"\x1bPq~é~\x1b\\",                               // non-ASCII UTF-8
			"\x1bPq#0;2;0;0;0#0\x1b\\",                      // no pixels
			"\x1bPq" + strings.Repeat("~", graphicsMaxSixelBytes+16) + "\x1b\\", // oversized Sixel
		}

		for _, seq := range malformed {
			d.output([]byte(seq))
		}
		if d.graphics != nil && (len(d.graphics.images) != 0 || len(d.graphics.screens[0].placements) != 0 || d.graphics.totalBytes != 0) {
			t.Fatalf("malformed sequence accepted into store: imgs=%d pls=%d bytes=%d",
				len(d.graphics.images), len(d.graphics.screens[0].placements), d.graphics.totalBytes)
		}

		// Oversized m=1 chunked upload aborts cleanly, swallows its m=0 continuation,
		// and subsequent valid image succeeds.
		bigChunk := strings.Repeat("AAAA", (graphicsMaxKittyChunkB64/4)+10)
		valid1x1RGBA := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
		d.output([]byte("\x1b_Ga=T,f=32,s=1,v=1,i=50,m=1;" + bigChunk + "\x1b\\\x1b_Gm=1;" + valid1x1RGBA + "\x1b\\\x1b_Gm=0;" + valid1x1RGBA + "\x1b\\"))
		if d.graphics.findKittyImage(50, 0) != nil || d.graphics.pending.active {
			t.Fatalf("oversized chunked upload not aborted cleanly")
		}
		d.output([]byte("\x1b_Ga=T,f=32,s=1,v=1,i=51;" + valid1x1RGBA + "\x1b\\"))
		if d.graphics.findKittyImage(51, 0) == nil {
			t.Fatal("valid image after aborted chunked upload was rejected")
		}
		assertTotalBytesInvariant(t, d.graphics)
	})

	t.Run("bounded total bytes image count placement count and frame amplification", func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()

		// Upload 48 distinct 128 KiB images (> graphicsMaxKittyImages=32 and > graphicsMaxTotalBytes=1 MiB).
		// 128 KiB = 256 x 128 x 4 RGBA -> at most 8 fit in 1 MiB.
		chunk128K := make([]byte, 256*128*4)
		b64 := base64.StdEncoding.EncodeToString(chunk128K)
		for i := 1; i <= 48; i++ {
			d.output([]byte(fmt.Sprintf("\x1b[1;1H\x1b_Ga=T,f=32,s=256,v=128,i=%d,c=4,r=2;%s\x1b\\", i, b64)))
			assertTotalBytesInvariant(t, d.graphics)
		}
		if d.graphics.findKittyImage(48, 0) == nil {
			t.Fatal("newest image evicted")
		}
		if d.graphics.findKittyImage(1, 0) != nil {
			t.Fatal("oldest image was not evicted under 1 MiB byte budget")
		}
		if len(d.graphics.images) > 8 {
			t.Fatalf("retained %d x 128KiB images, exceeds 1 MiB cap", len(d.graphics.images))
		}

		// Spam > graphicsMaxPlacements (32) placements of image 48.
		for range 50 {
			d.output([]byte("\x1b[1;1H\x1b_Ga=p,i=48,c=2,r=1\x1b\\"))
		}
		assertTotalBytesInvariant(t, d.graphics)
		if len(d.graphics.screens[0].placements) != graphicsMaxPlacements {
			t.Fatalf("placement count = %d, want capped %d", len(d.graphics.screens[0].placements), graphicsMaxPlacements)
		}

		// Full reconnect frame size must remain strictly bounded below graphicsMaxFrameBytes.
		v, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		frame := nextPaint(t, v)
		if len(frame) > graphicsMaxFrameBytes+64<<10 {
			t.Fatalf("full reconnect frame amplified to %d bytes (limit %d)", len(frame), graphicsMaxFrameBytes)
		}

		// Multi-image I= appends must NOT amplify by re-uploading previously uploaded I= images.
		d2 := newDisplay(80, 24)
		defer d2.vt.Close()
		p1, _ := d2.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		nextPaint(t, p1)
		p2, _ := d2.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		sim2 := newGraphicsTermSim(80, 24)
		defer sim2.close()
		sim2.write(nextPaint(t, p2))
		img16K := base64.StdEncoding.EncodeToString(make([]byte, 64*64*4))
		for row := 1; row <= 5; row++ {
			d2.output([]byte(fmt.Sprintf("\x1b[%d;1H\x1b_Ga=T,f=32,s=64,v=64,I=42,c=2,r=1;%s\x1b\\", row, img16K)))
			nextPaint(t, p1)
			sim2.clearEvents()
			out := nextPaint(t, p2)
			sim2.write(out)
			assertAllKittyQuietAndDirect(t, sim2.apcs)
			// Each incremental append must transmit ONLY 1 new image (not delete & re-upload prior ones).
			transmits := 0
			for _, a := range sim2.apcs {
				if strings.HasPrefix(a.body, "Ga=d,") {
					t.Fatalf("row %d: newest I=42 append triggered amplification delete: %+v", row, sim2.apcs)
				}
				if strings.HasPrefix(a.body, "Ga=t,") {
					transmits++
				}
			}
			if transmits != 1 {
				t.Fatalf("row %d: expected 1 transmit, got %d", row, transmits)
			}
		}

		// Frame headroom guard: when paint buffer is already near maxFrame, emitGraphics safely
		// degrades without exceeding maxFrame and without falsely marking skipped images uploaded.
		var bigBuf bytes.Buffer
		bigBuf.Write(bytes.Repeat([]byte("a"), maxFrame-graphicsMaxFrameHeadroom-32))
		d2.Lock()
		vCap := &viewer{cols: 80, rows: 24, viewport: true}
		d2.emitGraphics(&bigBuf, vCap, uv.Position{}, true, false, false, false)
		d2.Unlock()
		if bigBuf.Len() > maxFrame-graphicsMaxFrameHeadroom {
			t.Fatalf("emitGraphics breached maxFrame headroom: %d > %d", bigBuf.Len(), maxFrame-graphicsMaxFrameHeadroom)
		}
		if vCap.graphics != nil && len(vCap.graphics.uploaded) != 0 {
			t.Fatalf("skipped image under tight frame budget was falsely marked uploaded: %+v", vCap.graphics.uploaded)
		}
	})
}

func TestGraphicsHeadlessAndNoGraphicsPathCheap(t *testing.T) {
	d := newDisplay(100, 30)
	defer d.vt.Close()

	// Headless text + ANSI styles + OSC 8 + alt screen + resize without any graphics.
	var payload bytes.Buffer
	for i := range 200 {
		fmt.Fprintf(&payload, "\x1b[38;2;120;200;255mline-%03d \x1b]8;;https://example.com/%d\x1b\\link\x1b]8;;\x1b\\\x1b[0m\r\n", i, i)
	}
	d.output(payload.Bytes())
	d.output([]byte("\x1b[?1049h\x1b[2J\x1b[Halt-text\x1b[?1049l\x1b[!p"))
	if d.graphics != nil {
		t.Fatal("no-graphics headless session allocated graphicsState")
	}

	v1, _ := d.join(nil, 1, request{Viewport: true, Cols: 100, Rows: 30}, nil)
	f1 := nextPaint(t, v1)
	v2, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
	f2 := nextPaint(t, v2)
	if v1.graphics != nil || v2.graphics != nil || d.graphics != nil {
		t.Fatal("no-graphics viewers allocated graphics tracking state")
	}
	for _, seq := range []string{"\x1b_G", "\x1bPq", "\x1b[?80"} {
		if bytes.Contains(f1, []byte(seq)) || bytes.Contains(f2, []byte(seq)) {
			t.Fatalf("no-graphics frame emitted unexpected sequence %q", seq)
		}
	}

	// Verify writeGridWithGraphics adds zero extra overhead on plain text chunks.
	plain := []byte("ordinary terminal output line without escapes\r\n")
	d.Lock()
	defer d.Unlock()
	allocs := testing.AllocsPerRun(50, func() {
		d.writeGridWithGraphics(plain)
	})
	if allocs > 5 {
		t.Fatalf("no-graphics writeGridWithGraphics allocated unexpectedly: %.1f allocs/op", allocs)
	}
}

func TestGraphicsRealPTYPassiveAndReconnect(t *testing.T) {
	spec := isolate(t)
	spec.Cols, spec.Rows = 80, 24
	pngData := makeSyntheticPNG(t, 4, 4)
	pngB64 := base64.StdEncoding.EncodeToString(pngData)
	spec.Argv = []string{"/bin/sh", "-c", fmt.Sprintf(`
stty raw -echo
printf '\033[?2004h\033[2;3H\033_Ga=T,t=d,f=100,i=9,p=1,c=4,r=2;%s\033\\\033[6;1H\033Pq#0;2;0;100;0#0!8~\033\\\033[10;1HREADY\r\n'
while IFS= read -r line; do :; done
`, pngB64)}
	info := start(t, spec)
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		return err == nil && st.PTYReady()
	})

	startViewer := func(cols, rows uint16) (*exec.Cmd, *os.File) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", info.ID, info.RunID)
		cmd.Env = append(os.Environ(), "TERM=xterm-256color", "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
		f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = f.Close()
			if cmd.ProcessState == nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		return cmd, f
	}

	// First viewer attaches after headless emission: must receive replayed PNG + Sixel with q=2.
	cmd1, tty1 := startViewer(80, 24)
	out1 := until(t, tty1, "READY")
	if !strings.Contains(out1, pngB64) || !strings.Contains(out1, "a=p,i=9,p=1,c=4,r=2,C=1,q=2") || !strings.Contains(out1, "\x1bPq#0;2;0;100;0#0!8~\x1b\\") {
		t.Fatalf("initial reconnecting viewer missed headless Kitty/Sixel: %q", out1)
	}

	// Passive smaller viewer (60x20) attaches: must also receive both Kitty + Sixel cleanly.
	cmd2, tty2 := startViewer(60, 20)
	out2 := until(t, tty2, "READY")
	if !strings.Contains(out2, pngB64) || !strings.Contains(out2, "a=p,i=9,p=1,c=4,r=2,C=1,q=2") || !strings.Contains(out2, "\x1bPq#0;2;0;100;0#0!8~\x1b\\") {
		t.Fatalf("passive viewer missed Kitty/Sixel: %q", out2)
	}

	// Detach viewer 1 and verify readiness remains clean (no unsolicited replies or draft corruption).
	_, _ = tty1.Write([]byte{0x1d})
	drainViewer(t, cmd1, tty1, true)
	st, err := Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if st.UnsubmittedDraft || st.InputSeq != 0 {
		t.Fatalf("graphics replay corrupted readiness: %+v", st)
	}
	_, _ = tty2.Write([]byte{0x1d})
	drainViewer(t, cmd2, tty2, true)
}

func TestGraphicsTargetedCleanupNoBlanketDeleteOrRawAnonClear(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(80, 24)
	defer d.vt.Close()

	// Helper verifying no frame EVER emits blanket d=a or d=A or touches unrelated outer image i=99999.
	checkNoBlanketOrUnrelated := func(t *testing.T, phase string, frame []byte) {
		t.Helper()
		s := string(frame)
		for _, forbidden := range []string{"d=a", "d=A", "i=99999"} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("%s emitted forbidden %q: %q", phase, forbidden, s)
			}
		}
	}

	v1, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
	checkNoBlanketOrUnrelated(t, "v1-join", nextPaint(t, v1))
	v2, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
	sim2 := newGraphicsTermSim(80, 24)
	defer sim2.close()
	f := nextPaint(t, v2)
	checkNoBlanketOrUnrelated(t, "v2-join", f)
	sim2.write(f)

	// Populate history lines so scrollback works.
	var lines bytes.Buffer
	for i := range 30 {
		fmt.Fprintf(&lines, "hist-%02d\r\n", i)
	}
	d.output(lines.Bytes())
	nextPaint(t, v1)
	for v2.out.count > 0 {
		nextPaint(t, v2)
	}

	// Emit an anonymous raw Kitty a=T (no i=, no I=):
	// - Primary v1 gets raw anonymous bytes untouched (no projID injected).
	// - Passive v2 gets projected private projID (a=t,i=<projID> + a=p,i=<projID>,p=1).
	px := base64.StdEncoding.EncodeToString([]byte{0xde, 0xad, 0xbe, 0xef})
	rawAnon := "\x1b[5;3H\x1b_Ga=T,f=32,s=1,v=1,c=4,r=2;" + px + "\x1b\\"
	d.output([]byte(rawAnon))
	if got := string(nextPaint(t, v1)); got != rawAnon {
		t.Fatalf("foreground raw anonymous Kitty altered: got %q want %q", got, rawAnon)
	}

	sim2.clearEvents()
	f2 := nextPaint(t, v2)
	checkNoBlanketOrUnrelated(t, "v2-anon-proj", f2)
	sim2.write(f2)
	assertAllKittyQuietAndDirect(t, sim2.apcs)
	if len(sim2.apcs) != 2 || !strings.HasPrefix(sim2.apcs[0].body, "Ga=t,t=d,f=32,s=1,v=1,i=") {
		t.Fatalf("passive anonymous projection unexpected: %+v", sim2.apcs)
	}
	rest := strings.TrimPrefix(sim2.apcs[0].body, "Ga=t,t=d,f=32,s=1,v=1,i=")
	projID, _, _ := strings.Cut(rest, ",")
	if projID == "" || projID == "0" || projID == "99999" {
		t.Fatalf("invalid projected anonymous ID %q", projID)
	}
	if sim2.apcs[1].body != "Ga=p,i="+projID+",p=1,c=4,r=2,C=1,q=2" || sim2.apcs[1].x != 2 || sim2.apcs[1].y != 4 {
		t.Fatalf("passive anonymous placement unexpected: %+v", sim2.apcs[1])
	}

	// 1. Raw anonymous foreground viewer v1 entering scrollback, returning, and redrawing
	// must NEVER emit blanket d=a or d=A!
	d.scroll(v1, 5)
	checkNoBlanketOrUnrelated(t, "v1-raw-anon-scrollback", nextPaint(t, v1))
	d.scroll(v1, 0)
	checkNoBlanketOrUnrelated(t, "v1-raw-anon-live", nextPaint(t, v1))

	// 2. Passive viewer v2 entering scrollback hides ONLY its projID placement (d=i,i=<projID>,p=1)
	// and returning re-places WITHOUT re-uploading pixels!
	d.scroll(v2, 5)
	hist2 := nextPaint(t, v2)
	checkNoBlanketOrUnrelated(t, "v2-anon-scrollback", hist2)
	if !bytes.Contains(hist2, []byte("\x1b_Ga=d,d=i,i="+projID+",p=1,q=2\x1b\\")) {
		t.Fatalf("passive scrollback did not emit targeted projID hide: %q", hist2)
	}
	d.scroll(v2, 0)
	sim2.clearEvents()
	live2 := nextPaint(t, v2)
	checkNoBlanketOrUnrelated(t, "v2-anon-return", live2)
	sim2.write(live2)
	assertAllKittyQuietAndDirect(t, sim2.apcs)
	if len(sim2.apcs) != 1 || sim2.apcs[0].body != "Ga=p,i="+projID+",p=1,c=4,r=2,C=1,q=2" {
		t.Fatalf("passive return from history should reuse uploaded projID: %+v", sim2.apcs)
	}

	// 3. Scrolling canonical screen up 1 line moves projected anonymous placement cleanly via a=p ONLY (no re-upload, no d=a).
	d.output([]byte("\x1b[1S"))
	nextPaint(t, v1)
	sim2.clearEvents()
	moved2 := nextPaint(t, v2)
	checkNoBlanketOrUnrelated(t, "v2-anon-scroll-move", moved2)
	sim2.write(moved2)
	assertAllKittyQuietAndDirect(t, sim2.apcs)
	if len(sim2.apcs) != 1 || sim2.apcs[0].body != "Ga=p,i="+projID+",p=1,c=4,r=2,C=1,q=2" || sim2.apcs[0].y != 3 {
		t.Fatalf("projected anonymous move should re-place in place without re-upload: %+v", sim2.apcs)
	}

	// 4. Promote v2 (holding projID) to primary, emit live text, then demote/clear via ED 2:
	// projID tracking must survive promotion and emit ONLY targeted d=I,i=<projID> on cleanup.
	if err := d.activate(v2, master); err != nil {
		t.Fatal(err)
	}
	checkNoBlanketOrUnrelated(t, "v2-promote", nextPaint(t, v2))
	checkNoBlanketOrUnrelated(t, "v1-demote", nextPaint(t, v1))
	d.output([]byte("live-text-after-promote"))
	nextPaint(t, v2)
	for v1.out.count > 0 {
		checkNoBlanketOrUnrelated(t, "v1-text", nextPaint(t, v1))
	}

	// ED 2 clears placements: passive v1 receives ONLY targeted d=I,i=<projID> (never d=a/d=A).
	d.output([]byte("\x1b[2J"))
	nextPaint(t, v2)
	sim1 := newGraphicsTermSim(80, 24)
	defer sim1.close()
	f1 := nextPaint(t, v1)
	checkNoBlanketOrUnrelated(t, "v1-ed2-cleanup", f1)
	sim1.write(f1)
	assertAllKittyQuietAndDirect(t, sim1.apcs)
	if len(sim1.apcs) != 1 || sim1.apcs[0].body != "Ga=d,d=I,i="+projID+",q=2" {
		t.Fatalf("ED 2 did not emit targeted projID free on passive viewer: %+v", sim1.apcs)
	}

	// 5. Same-size demotion with fresh raw anonymous foreground placement: NO duplicate re-emit and NO blanket delete.
	d.output([]byte("\x1b[6;4H\x1b_Ga=T,f=32,s=1,v=1,c=2,r=1;" + px + "\x1b\\"))
	nextPaint(t, v2) // v2 is currently primary, sees raw anonymous!
	for v1.out.count > 0 {
		nextPaint(t, v1)
	}
	if err := d.activate(v1, master); err != nil {
		t.Fatal(err)
	}
	checkNoBlanketOrUnrelated(t, "v1-repromote", nextPaint(t, v1))
	sim2.clearEvents()
	demoteV2 := nextPaint(t, v2)
	checkNoBlanketOrUnrelated(t, "v2-raw-anon-demote", demoteV2)
	sim2.write(demoteV2)
	if len(sim2.apcs) != 0 {
		t.Fatalf("same-size demotion of raw anonymous primary emitted unexpected deletes/duplicates: %+v", sim2.apcs)
	}
}

func TestGraphicsWriteGridLinearNoQuadraticScan(t *testing.T) {
	px := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
	imgSeq := "\x1b_Ga=T,f=32,s=1,v=1,i=77,p=1,c=2,r=1;" + px + "\x1b\\"

	var manyLines bytes.Buffer
	for range 20000 {
		manyLines.WriteString("simple line output\r\n")
	}
	manyLines.WriteString(imgSeq)
	payload := manyLines.Bytes()

	cases := []struct {
		name  string
		setup string
	}{
		{"no_prior_graphics", ""},
		{"prior_scrollable_placement", "\x1b[1;1H\x1b_Ga=T,f=32,s=1,v=1,i=1,p=1,c=2,r=1;" + px + "\x1b\\"},
		{"prior_virtual_placement", "\x1b_Ga=T,U=1,f=32,s=1,v=1,i=2,c=2,r=1;" + px + "\x1b\\"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newDisplay(80, 24)
			defer d.vt.Close()
			if tc.setup != "" {
				d.output([]byte(tc.setup))
			}
			start := time.Now()
			d.output(payload)
			elapsed := time.Since(start)
			if elapsed > 2*time.Second {
				t.Fatalf("writeGridWithGraphics took %v on 20k lines + trailing image (suspected quadratic scan)", elapsed)
			}
			if d.graphics == nil || d.graphics.findKittyImage(77, 0) == nil {
				t.Fatal("trailing image after 20k simple lines was missed")
			}
			// Image must be anchored at the bottom row (23) after 20k newlines.
			foundAt23 := false
			for _, pl := range d.graphics.screens[0].placements {
				if pl.kind == graphicKitty && pl.kitty.placementID == 1 && !pl.kitty.virtual && pl.row == 23 {
					foundAt23 = true
				}
			}
			if !foundAt23 {
				t.Fatalf("trailing image row wrong: %+v", d.graphics.screens[0].placements)
			}
		})
	}

	// Verify ESC split across chunk boundary immediately preceding '_' still captures image cleanly.
	d := newDisplay(80, 24)
	defer d.vt.Close()
	d.output([]byte("hello\x1b"))
	d.output([]byte("_Ga=T,f=32,s=1,v=1,i=88,c=2,r=1;" + px + "\x1b\\"))
	if d.graphics == nil || d.graphics.findKittyImage(88, 0) == nil {
		t.Fatal("split ESC + _G Kitty image missed")
	}
}
