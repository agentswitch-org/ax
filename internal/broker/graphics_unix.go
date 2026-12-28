//go:build darwin || linux

package broker

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"hash/fnv"
	"image/png"
	"io"
	"slices"
	"strconv"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

const (
	// Strict retention, placement, and per-frame replay bounds: well below
	// maxFrame (8 MiB) and cvt's 4 MiB parser buffer so truncated payloads
	// are rejected and full-frame replay amplification stays tightly bounded.
	graphicsMaxTotalBytes      = 1 << 20     // 1 MiB total retained decoded Kitty + Sixel payloads per display
	graphicsMaxKittyImageBytes = 512 << 10   // 512 KiB max decoded payload per Kitty image (~683 KiB base64)
	graphicsMaxKittyChunkB64   = 1 << 20     // 1 MiB max accumulated base64 bytes during m=1 chunked upload
	graphicsMaxKittyZlibOut    = 2 << 20     // 2 MiB max decompressed verification cap for o=z
	graphicsMaxSixelBytes      = 512 << 10   // 512 KiB max Sixel DCS payload bytes
	graphicsMaxFrameBytes      = 1536 << 10  // 1.5 MiB hard cap on graphics bytes emitted in one paint() frame
	graphicsMaxFrameHeadroom   = 256 << 10   // always keep >=256 KiB headroom under maxFrame
	graphicsMaxKittyImages     = 32          // max retained Kitty image objects per display
	graphicsMaxPlacements      = 32          // max active placements per screen (main / alt)
	graphicsMaxPixelDim        = 4096        // max pixel width or height for Kitty / Sixel
	graphicsMaxPixels          = 4096 * 4096 // max total pixels (16 MP)
	graphicsMaxKittyReplyChunk = 4096        // canonical base64 chunk size on Kitty replay
	graphicsDefaultCellPxW     = 8           // fallback cell width in px when in-band pixel size unavailable
	graphicsDefaultCellPxH     = 16          // fallback cell height in px when in-band pixel size unavailable
	graphicsMinSixelCellPxH    = 12          // conservative min cell height for Sixel bottom-scroll safety
	graphicsMaxSixelColors     = 4096        // max Sixel color register index
	graphicsMaxSixelParams     = 3           // max Sixel DCS params P1;P2;P3
	graphicsMaxCellSpan        = 512         // matches max display cols
	graphicsMaxRowSpan         = 256         // matches max display rows

	// Private Kitty ID range for projected anonymous placements (fits signed int32 & uint32).
	kittyAnonProjIDMin = 0x7f000001
	kittyAnonProjIDMax = 0x7fffffff
)

var (
	escAPC = []byte{0x1b, '_'}
	escDCS = []byte{0x1b, 'P'}
	escST  = []byte{0x1b, '\\'}
	pngSig = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
)

type graphicKind uint8

const (
	graphicKitty graphicKind = iota + 1
	graphicSixel
)

type kittyImage struct {
	seq         uint64
	id          uint32 // harness i= (for g.images) or private projID (for pl.anonImg)
	number      uint32 // harness I=
	format      uint8  // 24, 32, or 100
	compression byte   // 0 or 'z'
	width       uint32
	height      uint32
	data        []byte
}

type kittyPlacementSpec struct {
	placementID uint32
	srcX, srcY  uint32
	srcW, srcH  uint32
	cellOffX    uint32
	cellOffY    uint32
	cols, rows  uint32
	zIndex      int32
	virtual     bool
}

type sixelImage struct {
	params [graphicsMaxSixelParams]int
	nParam int
	width  uint32
	height uint32
	data   []byte
}

type graphicPlacement struct {
	seq          uint64
	kind         graphicKind
	col, row     int
	imageSeq     uint64
	anonImg      *kittyImage // non-nil only for anonymous a=T; id holds private projID
	kitty        kittyPlacementSpec
	sixel        *sixelImage
	sixelRowHash []uint64
	sixelCols    int
	sixelRows    int
	placedNow    bool
}

type graphicsScreen struct {
	placements []graphicPlacement
	unretained bool
}

type kittyParsedCmd struct {
	action            byte
	medium            byte
	format            uint8
	compression       byte
	deleteSel         byte
	hasAction         bool
	more              bool
	id, number        uint32
	placementID       uint32
	width, height     uint32
	x, y, w, h        uint32
	cellOffX          uint32
	cellOffY          uint32
	cols, rows        uint32
	zIndex            int32
	virtual           bool
	relative          bool
	hasFileSizeOffset bool
}

type pendingKittyUpload struct {
	active, invalid, alt bool
	col, row             int
	cmd                  kittyParsedCmd
	b64                  []byte
}

type graphicsModes struct {
	sixelDisplayMode     bool
	sixelDisplayModeEver bool
	leftRightMargin      bool
	left, right          int
}

type graphicsState struct {
	nextSeq    uint64
	nextProjID uint32
	cols, rows int
	top        int
	bottom     int
	modes      graphicsModes
	totalBytes int
	images     []*kittyImage
	screens    [2]graphicsScreen // 0 = main, 1 = alt
	pending    pendingKittyUpload
	kittyReset uint64
}

type uploadedKitty struct {
	id  uint32
	num uint32
}

type viewerKittyPlacement struct {
	seq        uint64
	imageSeq   uint64
	vx, vy     int
	cols, rows uint32
	srcX, srcY uint32
	srcW, srcH uint32
	cellOffX   uint32
	cellOffY   uint32
	zIndex     int32
	imageID    uint32 // harness i= or private projID (0 for I= or rawAnon)
	imageNum   uint32
	placeID    uint32
	virtual    bool
	rawAnon    bool // true when live primary received raw anonymous a=T (no tracked ID)
	anonImg    *kittyImage
}

type viewerSixelPlacement struct {
	seq      uint64
	vx, vy   int
	spanCols int
	spanRows int
	sixel    *sixelImage
}

type viewerGraphics struct {
	initialized    bool
	alt            bool
	kittyReset     uint64
	uploaded       map[uint64]uploadedKitty // imageSeq -> tracked {id, num} uploaded to this viewer
	kittyVisible   []viewerKittyPlacement
	savedMainKitty []viewerKittyPlacement
	sixelVisible   []viewerSixelPlacement
	sawRawSixel    bool
	desynced       bool
	paintedRows    []bool
}

func (d *display) setupGraphics() {
	// Track pre-graphics margins and DECSDM cheaply without allocating graphicsState.
	var preModes graphicsModes

	d.vt.RegisterApcHandler(func(data []byte) bool {
		if len(data) < 2 || data[0] != 'G' {
			return false
		}
		g := d.ensureGraphics(&preModes)
		pos := d.vt.CursorPosition()
		cellW, cellH := d.cellPixels()
		g.handleKittyAPC(data[1:], d.vt.IsAltScreen(), pos.X, pos.Y, cellW, cellH)
		return true
	})

	d.vt.RegisterDcsHandler('q', func(params ansi.Params, data []byte) bool {
		g := d.ensureGraphics(&preModes)
		pos := d.vt.CursorPosition()
		cellW, cellH := d.cellPixels()
		g.handleSixelDCS(params, data, d.vt, d.vt.IsAltScreen(), pos.X, pos.Y, cellW, cellH)
		return true
	})

	d.vt.RegisterEscHandler('c', func() bool {
		preModes = graphicsModes{}
		if d.graphics != nil {
			d.graphics.fullReset(d.vt.Width(), d.vt.Height())
		}
		return false
	})

	d.vt.RegisterEscHandler('D', func() bool {
		if d.graphics == nil || !d.graphics.hasActivePlacements() {
			return false
		}
		pos := d.vt.CursorPosition()
		top, bottom := d.graphics.verticalMargins(d.vt.Height())
		left, right := d.graphics.horizontalMargins(d.vt.Width())
		if pos.Y == bottom-1 && pos.X >= left && pos.X < right {
			d.graphics.scrollUp(d.vt.IsAltScreen(), top, bottom, 1)
		}
		return false
	})

	d.vt.RegisterEscHandler('M', func() bool {
		if d.graphics == nil || !d.graphics.hasActivePlacements() {
			return false
		}
		pos := d.vt.CursorPosition()
		top, bottom := d.graphics.verticalMargins(d.vt.Height())
		left, right := d.graphics.horizontalMargins(d.vt.Width())
		if pos.Y == top && pos.X >= left && pos.X < right {
			d.graphics.scrollDown(d.vt.IsAltScreen(), top, bottom, 1)
		}
		return false
	})

	d.vt.RegisterCsiHandler(ansi.Command(0, '!', 'p'), func(ansi.Params) bool {
		preModes = graphicsModes{}
		if d.graphics != nil {
			d.graphics.softReset(d.vt.Width(), d.vt.Height())
		}
		return false
	})

	d.vt.RegisterCsiHandler('r', func(params ansi.Params) bool {
		if d.graphics == nil {
			return false
		}
		h := d.vt.Height()
		top, _, _ := params.Param(0, 1)
		bottom, _, hasBottom := params.Param(1, h)
		if top < 1 {
			top = 1
		}
		if !hasBottom || bottom < 1 || bottom > h {
			bottom = h
		}
		if top < bottom {
			d.graphics.top, d.graphics.bottom = top-1, bottom
		}
		return false
	})

	d.vt.RegisterCsiHandler('s', func(params ansi.Params) bool {
		m := &preModes
		if d.graphics != nil {
			m = &d.graphics.modes
		}
		if !m.leftRightMargin {
			return false
		}
		w := d.vt.Width()
		left, _, _ := params.Param(0, 1)
		right, _, hasRight := params.Param(1, w)
		if left < 1 {
			left = 1
		}
		if !hasRight || right < 1 || right > w {
			right = w
		}
		if left < right {
			m.left, m.right = left-1, right
		}
		return false
	})

	for _, cmd := range []int{ansi.Command('?', 0, 'h'), ansi.Command('?', 0, 'l')} {
		on := cmd == ansi.Command('?', 0, 'h')
		d.vt.RegisterCsiHandler(cmd, func(params ansi.Params) bool {
			m := &preModes
			if d.graphics != nil {
				m = &d.graphics.modes
			}
			for _, raw := range params {
				if raw.HasMore() {
					continue
				}
				switch raw.Param(-1) {
				case 80:
					m.sixelDisplayMode = on
					if on {
						m.sixelDisplayModeEver = true
					}
				case 69:
					m.leftRightMargin = on
					if !on {
						m.left, m.right = 0, 0
					}
				}
			}
			return false
		})
	}

	for _, cmd := range []int{'S', 'T', 'L', 'M'} {
		d.vt.RegisterCsiHandler(cmd, func(params ansi.Params) bool {
			if d.graphics == nil || !d.graphics.hasActivePlacements() {
				return false
			}
			n, _, _ := params.Param(0, 1)
			if n < 1 {
				n = 1
			}
			top, bottom := d.graphics.verticalMargins(d.vt.Height())
			switch cmd {
			case 'S':
				d.graphics.scrollUp(d.vt.IsAltScreen(), top, bottom, n)
			case 'T':
				d.graphics.scrollDown(d.vt.IsAltScreen(), top, bottom, n)
			case 'L', 'M':
				pos := d.vt.CursorPosition()
				left, right := d.graphics.horizontalMargins(d.vt.Width())
				if pos.Y >= top && pos.Y < bottom && pos.X >= left && pos.X < right {
					if cmd == 'L' {
						d.graphics.scrollDown(d.vt.IsAltScreen(), pos.Y, bottom, n)
					} else {
						d.graphics.scrollUp(d.vt.IsAltScreen(), pos.Y, bottom, n)
					}
				}
			}
			return false
		})
	}

	d.vt.RegisterCsiHandler('J', func(params ansi.Params) bool {
		if d.graphics == nil {
			return false
		}
		n, _, _ := params.Param(0, 0)
		pos := d.vt.CursorPosition()
		d.graphics.handleED(d.vt.IsAltScreen(), n, pos.X, pos.Y, d.vt.Width(), d.vt.Height())
		return false
	})

	d.vt.RegisterCsiHandler('K', func(params ansi.Params) bool {
		if d.graphics == nil || !d.graphics.hasActiveSixel(d.vt.IsAltScreen()) {
			return false
		}
		n, _, _ := params.Param(0, 0)
		pos := d.vt.CursorPosition()
		d.graphics.handleEL(d.vt.IsAltScreen(), n, pos.X, pos.Y, d.vt.Width())
		return false
	})

	for _, cmd := range []int{'X', 'P', '@'} {
		d.vt.RegisterCsiHandler(cmd, func(params ansi.Params) bool {
			if d.graphics == nil || !d.graphics.hasActiveSixel(d.vt.IsAltScreen()) {
				return false
			}
			n, _, _ := params.Param(0, 1)
			if n < 1 {
				n = 1
			}
			pos := d.vt.CursorPosition()
			endX := d.vt.Width()
			if cmd == 'X' {
				endX = min(endX, pos.X+n)
			}
			d.graphics.eraseSixelRect(d.vt.IsAltScreen(), pos.X, pos.Y, endX, pos.Y+1)
			return false
		})
	}
}

func (d *display) ensureGraphics(pre *graphicsModes) *graphicsState {
	if d.graphics == nil {
		top, bottom := d.top, d.bottom
		h := d.vt.Height()
		if top < 0 || top >= h || bottom <= top || bottom > h {
			top, bottom = 0, h
		}
		d.graphics = &graphicsState{
			cols:   d.vt.Width(),
			rows:   h,
			top:    top,
			bottom: bottom,
			modes:  *pre,
		}
	}
	return d.graphics
}

func (d *display) graphicsAltScreen(on bool) {
	if d.graphics != nil {
		d.graphics.altScreen(on, d.vt.Width(), d.vt.Height())
	}
}

func (d *display) graphicsResize(cols, rows, dx, dy int) {
	if d.graphics != nil {
		d.graphics.resize(d.vt.IsAltScreen(), cols, rows, dx, dy)
	}
}

func (d *display) graphicsClearPlacedNow() {
	if d.graphics == nil {
		return
	}
	for s := range d.graphics.screens {
		for i := range d.graphics.screens[s].placements {
			d.graphics.screens[s].placements[i].placedNow = false
		}
	}
}

func (d *display) cellPixels() (int, int) {
	if r := d.caps.lastInBandResize; r.valid && r.cols > 0 && r.rows > 0 && r.wpx > 0 && r.hpx > 0 {
		return max(1, int(r.wpx)/int(r.cols)), max(1, int(r.hpx)/int(r.rows))
	}
	return graphicsDefaultCellPxW, graphicsDefaultCellPxH
}

func nextGraphicIntro(data []byte) int {
	a := bytes.Index(data, escAPC)
	b := bytes.Index(data, escDCS)
	if a < 0 {
		return b
	}
	if b < 0 || a < b {
		return a
	}
	return b
}

// nextStringTermEnd returns the byte offset immediately after the earliest
// 7-bit ST (ESC \) or 8-bit ST (0x9C) in data, or len(data) if none is found.
func nextStringTermEnd(data []byte) int {
	st7 := bytes.Index(data, escST)
	st8 := bytes.IndexByte(data, 0x9c)
	end := len(data)
	if st7 >= 0 {
		end = st7 + len(escST)
	}
	if st8 >= 0 && st8+1 < end {
		end = st8 + 1
	}
	return end
}

// writeGridWithGraphics preserves O(N) single-pass performance on both text-only
// and graphics-bearing buffers. Simple lines before a graphic (or after all
// placements scroll off) flush in one writeGrid call without per-line scanning.
func (d *display) writeGridWithGraphics(data []byte) int {
	active := d.graphics != nil && d.graphics.hasScrollablePlacements(d.vt.IsAltScreen())
	st := d.boundary.State()
	nextIntro := -2 // -2: unsearched, -1: none remaining, >=0: offset in data
	if !active && st == parser.GroundState {
		nextIntro = nextGraphicIntro(data)
		if nextIntro < 0 {
			return d.writeGrid(data)
		}
	}

	off := 0
	for off < len(data) {
		active = d.graphics != nil && d.graphics.hasScrollablePlacements(d.vt.IsAltScreen())
		st = d.boundary.State()

		// Inside an in-progress APC/DCS body: advance directly to its ST in one call.
		if st == parser.ApcStringState || st == parser.DcsStringState {
			segLen := nextStringTermEnd(data[off:])
			wasSync := d.syncing
			m := d.writeGrid(data[off : off+segLen])
			off += m
			if d.graphics != nil {
				d.graphics.checkSixelOverwrites(d.vt, d.vt.IsAltScreen())
			}
			if m < segLen || (wasSync && !d.syncing) {
				break
			}
			continue
		}

		if !active {
			if st == parser.EscapeState && (data[off] == '_' || data[off] == 'P') {
				segLen := 1 + nextStringTermEnd(data[off+1:])
				wasSync := d.syncing
				m := d.writeGrid(data[off : off+segLen])
				off += m
				if d.graphics != nil {
					d.graphics.checkSixelOverwrites(d.vt, d.vt.IsAltScreen())
				}
				if m < segLen || (wasSync && !d.syncing) {
					break
				}
				continue
			}
			if nextIntro == -2 || (nextIntro >= 0 && nextIntro < off) {
				if i := nextGraphicIntro(data[off:]); i >= 0 {
					nextIntro = off + i
				} else {
					nextIntro = -1
				}
			}
			if nextIntro < 0 {
				return off + d.writeGrid(data[off:])
			}
			if nextIntro > off {
				segLen := nextIntro - off
				wasSync := d.syncing
				m := d.writeGrid(data[off:nextIntro])
				off += m
				if m < segLen || (wasSync && !d.syncing) {
					break
				}
				continue
			}
			// off == nextIntro: feed the introducer and body through ST in one call.
			segLen := 2 + nextStringTermEnd(data[off+2:])
			wasSync := d.syncing
			m := d.writeGrid(data[off : off+segLen])
			off += m
			if d.graphics != nil {
				d.graphics.checkSixelOverwrites(d.vt, d.vt.IsAltScreen())
			}
			if m < segLen || (wasSync && !d.syncing) {
				break
			}
			continue
		}

		// Active placements exist: split around linefeeds in GroundState for exact scroll order.
		idx := bytes.IndexAny(data[off:], "\n\v\f")
		if idx < 0 {
			segLen := len(data) - off
			wasSync := d.syncing
			wrapScrolls, wrapAlt, wrapTop, wrapBottom := d.pendingASCIIWrapScrolls(data[off:])
			m := d.writeGrid(data[off:])
			off += m
			if wrapScrolls > 0 && m == segLen {
				d.graphics.scrollUp(wrapAlt, wrapTop, wrapBottom, wrapScrolls)
			}
			d.graphics.checkSixelOverwrites(d.vt, d.vt.IsAltScreen())
			if wasSync && !d.syncing {
				break
			}
			break
		}
		if idx > 0 {
			wasSync := d.syncing
			sub := data[off : off+idx]
			wrapScrolls, wrapAlt, wrapTop, wrapBottom := d.pendingASCIIWrapScrolls(sub)
			m := d.writeGrid(sub)
			off += m
			if wrapScrolls > 0 && m == idx {
				d.graphics.scrollUp(wrapAlt, wrapTop, wrapBottom, wrapScrolls)
			}
			d.graphics.checkSixelOverwrites(d.vt, d.vt.IsAltScreen())
			if m < idx || (wasSync && !d.syncing) {
				break
			}
		}
		willScroll := false
		var scrollAlt bool
		var scrollTop, scrollBottom int
		if d.boundary.State() == parser.GroundState && d.graphics.hasScrollablePlacements(d.vt.IsAltScreen()) {
			pos := d.vt.CursorPosition()
			scrollAlt = d.vt.IsAltScreen()
			scrollTop, scrollBottom = d.graphics.verticalMargins(d.vt.Height())
			left, right := d.graphics.horizontalMargins(d.vt.Width())
			if pos.Y == scrollBottom-1 && pos.X >= left && pos.X < right {
				willScroll = true
			}
		}
		wasSync := d.syncing
		m := d.writeGrid(data[off : off+1])
		off += m
		if willScroll {
			d.graphics.scrollUp(scrollAlt, scrollTop, scrollBottom, 1)
		}
		if wasSync && !d.syncing {
			break
		}
	}
	return off
}

func (d *display) pendingASCIIWrapScrolls(sub []byte) (int, bool, int, int) {
	if len(sub) == 0 || d.graphics == nil || !d.graphics.hasActivePlacements() ||
		d.boundary.State() != parser.GroundState || !d.wrap.autoWrap {
		return 0, false, 0, 0
	}
	pos := d.vt.CursorPosition()
	top, bottom := d.graphics.verticalMargins(d.vt.Height())
	left, right := d.graphics.horizontalMargins(d.vt.Width())
	if pos.Y != bottom-1 || left != 0 || right != d.vt.Width() || right <= 0 {
		return 0, false, 0, 0
	}
	for _, b := range sub {
		if b < 0x20 || b >= 0x7f {
			return 0, false, 0, 0
		}
	}
	rem := right - pos.X
	if d.wrap.atPhantom {
		rem = 0
	}
	if len(sub) <= rem {
		return 0, false, 0, 0
	}
	return 1 + (len(sub)-rem-1)/right, d.vt.IsAltScreen(), top, bottom
}

// --- graphicsState lifecycle and coordinate tracking ---

func (g *graphicsState) screen(alt bool) *graphicsScreen {
	if alt {
		return &g.screens[1]
	}
	return &g.screens[0]
}

func (g *graphicsState) nextID() uint64 {
	g.nextSeq++
	return g.nextSeq
}

func (g *graphicsState) allocProjID() uint32 {
	if g.nextProjID < kittyAnonProjIDMin || g.nextProjID > kittyAnonProjIDMax {
		var r [4]byte
		_, _ = rand.Read(r[:])
		span := uint32(kittyAnonProjIDMax - kittyAnonProjIDMin)
		g.nextProjID = kittyAnonProjIDMin + (binary.BigEndian.Uint32(r[:]) % span)
	}
	for range 128 {
		id := g.nextProjID
		if g.nextProjID == kittyAnonProjIDMax {
			g.nextProjID = kittyAnonProjIDMin
		} else {
			g.nextProjID++
		}
		if !g.isIDInUse(id) {
			return id
		}
	}
	return g.nextProjID
}

func (g *graphicsState) isIDInUse(id uint32) bool {
	for _, img := range g.images {
		if img.id == id {
			return true
		}
	}
	for s := range g.screens {
		for i := range g.screens[s].placements {
			if pl := &g.screens[s].placements[i]; pl.anonImg != nil && pl.anonImg.id == id {
				return true
			}
		}
	}
	return false
}

func (g *graphicsState) hasActivePlacements() bool {
	return len(g.screens[0].placements) > 0 || len(g.screens[1].placements) > 0
}

func (g *graphicsState) hasScrollablePlacements(alt bool) bool {
	for i := range g.screen(alt).placements {
		pl := &g.screen(alt).placements[i]
		if pl.kind != graphicKitty || !pl.kitty.virtual {
			return true
		}
	}
	return false
}

func (g *graphicsState) hasActiveSixel(alt bool) bool {
	for i := range g.screen(alt).placements {
		if g.screen(alt).placements[i].kind == graphicSixel {
			return true
		}
	}
	return false
}

func (g *graphicsState) verticalMargins(h int) (int, int) {
	if g.top < 0 || g.top >= h || g.bottom <= g.top || g.bottom > h {
		return 0, h
	}
	return g.top, g.bottom
}

func (g *graphicsState) horizontalMargins(w int) (int, int) {
	if !g.modes.leftRightMargin || g.modes.left < 0 || g.modes.right <= g.modes.left || g.modes.right > w {
		return 0, w
	}
	return g.modes.left, g.modes.right
}

func (g *graphicsState) fullReset(cols, rows int) {
	g.cols, g.rows = cols, rows
	g.top, g.bottom = 0, rows
	g.modes = graphicsModes{}
	g.pending = pendingKittyUpload{}
	g.images = nil
	g.screens[0] = graphicsScreen{}
	g.screens[1] = graphicsScreen{}
	g.totalBytes = 0
	g.kittyReset++
}

func (g *graphicsState) softReset(cols, rows int) {
	g.cols, g.rows = cols, rows
	g.top, g.bottom = 0, rows
	g.modes = graphicsModes{}
	g.pending = pendingKittyUpload{}
}

func (g *graphicsState) altScreen(_ bool, cols, rows int) {
	g.cols, g.rows = cols, rows
	g.top, g.bottom = 0, rows
	g.pending = pendingKittyUpload{}
	g.clearScreenPlacements(true)
}

func (g *graphicsState) clearScreenPlacements(alt bool) {
	scr := g.screen(alt)
	for i := range scr.placements {
		g.releasePlacementPayload(&scr.placements[i])
	}
	scr.placements = nil
	scr.unretained = false
}

func (g *graphicsState) releasePlacementPayload(pl *graphicPlacement) {
	if pl.anonImg != nil {
		g.totalBytes -= len(pl.anonImg.data)
		pl.anonImg = nil
	}
	if pl.sixel != nil {
		g.totalBytes -= len(pl.sixel.data)
		pl.sixel = nil
	}
}

func (g *graphicsState) resize(alt bool, cols, rows, dx, dy int) {
	g.cols, g.rows = cols, rows
	g.top, g.bottom = 0, rows
	g.modes.left, g.modes.right = 0, 0
	scr := g.screen(alt)
	kept := scr.placements[:0]
	for i := range scr.placements {
		pl := scr.placements[i]
		if pl.kind == graphicKitty && pl.kitty.virtual {
			kept = append(kept, pl)
			continue
		}
		pl.col -= dx
		pl.row -= dy
		spanC, spanR := g.placementSpan(&pl, graphicsDefaultCellPxW, graphicsDefaultCellPxH)
		if pl.col+spanC <= 0 || pl.row+spanR <= 0 || pl.col >= cols || pl.row >= rows {
			g.releasePlacementPayload(&pl)
			continue
		}
		if pl.kind == graphicSixel && (pl.col < 0 || pl.row < 0) {
			g.releasePlacementPayload(&pl)
			scr.unretained = true
			continue
		}
		kept = append(kept, pl)
	}
	clear(scr.placements[len(kept):])
	scr.placements = kept
}

func (g *graphicsState) scrollUp(alt bool, top, bottom, n int) {
	if n <= 0 || top >= bottom {
		return
	}
	scr := g.screen(alt)
	kept := scr.placements[:0]
	for i := range scr.placements {
		pl := scr.placements[i]
		if pl.kind == graphicKitty && pl.kitty.virtual {
			kept = append(kept, pl)
			continue
		}
		_, spanR := g.placementSpan(&pl, graphicsDefaultCellPxW, graphicsDefaultCellPxH)
		if pl.row >= top && pl.row < bottom {
			pl.row -= n
			if pl.row+spanR <= top || (pl.kind == graphicSixel && pl.row < top) {
				g.releasePlacementPayload(&pl)
				continue
			}
		} else if pl.kind == graphicSixel && pl.row < top && pl.row+spanR > top {
			g.releasePlacementPayload(&pl)
			continue
		}
		kept = append(kept, pl)
	}
	clear(scr.placements[len(kept):])
	scr.placements = kept
}

func (g *graphicsState) scrollDown(alt bool, top, bottom, n int) {
	if n <= 0 || top >= bottom {
		return
	}
	scr := g.screen(alt)
	kept := scr.placements[:0]
	for i := range scr.placements {
		pl := scr.placements[i]
		if pl.kind == graphicKitty && pl.kitty.virtual {
			kept = append(kept, pl)
			continue
		}
		if pl.row >= top && pl.row < bottom {
			pl.row += n
			if pl.row >= bottom {
				g.releasePlacementPayload(&pl)
				continue
			}
		}
		kept = append(kept, pl)
	}
	clear(scr.placements[len(kept):])
	scr.placements = kept
}

func (g *graphicsState) handleED(alt bool, mode, curX, curY, cols, rows int) {
	switch mode {
	case 0:
		g.eraseSixelRect(alt, curX, curY, cols, curY+1)
		if curY+1 < rows {
			g.eraseSixelRect(alt, 0, curY+1, cols, rows)
		}
	case 1:
		if curY > 0 {
			g.eraseSixelRect(alt, 0, 0, cols, curY)
		}
		g.eraseSixelRect(alt, 0, curY, curX+1, curY+1)
	case 2:
		g.clearScreenPlacements(alt)
	}
}

func (g *graphicsState) handleEL(alt bool, mode, curX, curY, cols int) {
	switch mode {
	case 0:
		g.eraseSixelRect(alt, curX, curY, cols, curY+1)
	case 1:
		g.eraseSixelRect(alt, 0, curY, curX+1, curY+1)
	case 2:
		g.eraseSixelRect(alt, 0, curY, cols, curY+1)
	}
}

func (g *graphicsState) eraseSixelRect(alt bool, x0, y0, x1, y1 int) {
	if x0 >= x1 || y0 >= y1 {
		return
	}
	scr := g.screen(alt)
	kept := scr.placements[:0]
	for i := range scr.placements {
		pl := scr.placements[i]
		if pl.kind == graphicSixel &&
			pl.col < x1 && pl.col+max(1, pl.sixelCols) > x0 &&
			pl.row < y1 && pl.row+max(1, pl.sixelRows) > y0 {
			g.releasePlacementPayload(&pl)
			continue
		}
		kept = append(kept, pl)
	}
	clear(scr.placements[len(kept):])
	scr.placements = kept
}

func hashGridRowSpan(vt *cvt.Emulator, y, x0, x1 int) uint64 {
	h := fnv.New64a()
	var buf [2]byte
	for x := x0; x < x1; x++ {
		c := vt.CellAt(x, y)
		if c == nil {
			buf[0] = 0
			_, _ = h.Write(buf[:1])
			continue
		}
		buf[0], buf[1] = byte(c.Width), byte(c.Style.Attrs)
		_, _ = h.Write(buf[:2])
		_, _ = h.Write([]byte(c.Content))
		buf[0] = 0xff
		_, _ = h.Write(buf[:1])
	}
	return h.Sum64()
}

func (g *graphicsState) snapshotSixelHashes(vt *cvt.Emulator, col, row, spanC, spanR int) []uint64 {
	y0, y1 := max(0, row), min(vt.Height(), row+max(1, spanR))
	x0, x1 := max(0, col), min(vt.Width(), col+max(1, spanC))
	if y0 >= y1 || x0 >= x1 {
		return nil
	}
	out := make([]uint64, y1-y0)
	for y := y0; y < y1; y++ {
		out[y-y0] = hashGridRowSpan(vt, y, x0, x1)
	}
	return out
}

func (g *graphicsState) checkSixelOverwrites(vt *cvt.Emulator, alt bool) {
	scr := g.screen(alt)
	if len(scr.placements) == 0 {
		return
	}
	w, h := vt.Width(), vt.Height()
	touched := vt.Touched()
	kept := scr.placements[:0]
	for i := range scr.placements {
		pl := scr.placements[i]
		if pl.kind == graphicSixel {
			y0, y1 := max(0, pl.row), min(h, pl.row+max(1, pl.sixelRows))
			x0, x1 := max(0, pl.col), min(w, pl.col+max(1, pl.sixelCols))
			overwritten := false
			for y := y0; y < y1; y++ {
				if !pl.placedNow && y < len(touched) && touched[y] != nil &&
					touched[y].FirstCell < x1 && touched[y].LastCell > x0 {
					overwritten = true
					break
				}
				if rowIdx := y - y0; rowIdx < len(pl.sixelRowHash) && hashGridRowSpan(vt, y, x0, x1) != pl.sixelRowHash[rowIdx] {
					overwritten = true
					break
				}
			}
			if overwritten {
				g.releasePlacementPayload(&pl)
				continue
			}
		}
		kept = append(kept, pl)
	}
	clear(scr.placements[len(kept):])
	scr.placements = kept
}

// --- Kitty Graphics Protocol parser, validator, and store ---

func (g *graphicsState) handleKittyAPC(body []byte, alt bool, curX, curY, cellW, cellH int) {
	if len(body) == 0 {
		return
	}
	if len(body) > graphicsMaxKittyChunkB64 {
		g.abortPending(alt)
		g.screen(alt).unretained = true
		if semi := bytes.IndexByte(body[:min(len(body), 512)], ';'); semi >= 0 {
			if cmd, ok := parseKittyHeader(body[:semi]); ok && cmd.more {
				g.pending = pendingKittyUpload{active: true, invalid: true, alt: alt, cmd: cmd}
			}
		}
		return
	}

	hdrBytes, payloadBytes, hasSemi := bytes.Cut(body, []byte{';'})
	if hasSemi && bytes.IndexByte(payloadBytes, ';') >= 0 {
		g.abortPending(alt)
		g.screen(alt).unretained = true
		return
	}
	cmd, ok := parseKittyHeader(hdrBytes)
	if !ok {
		g.abortPending(alt)
		g.screen(alt).unretained = true
		return
	}

	// Continuation of an in-progress chunked upload (m=1).
	if g.pending.active {
		if !cmd.hasAction || cmd.action == g.pending.cmd.action {
			if g.pending.invalid {
				if !cmd.more {
					g.pending = pendingKittyUpload{}
				}
				return
			}
			if len(payloadBytes) > 0 {
				if len(g.pending.b64)+len(payloadBytes) > graphicsMaxKittyChunkB64 || !isValidBase64Bytes(payloadBytes) {
					g.pending.invalid = true
					g.pending.b64 = nil
					g.screen(g.pending.alt).unretained = true
					if !cmd.more {
						g.pending = pendingKittyUpload{}
					}
					return
				}
				g.pending.b64 = append(g.pending.b64, payloadBytes...)
			}
			if !cmd.more {
				p := g.pending
				g.pending = pendingKittyUpload{}
				g.finishKittyTransmit(p.cmd, p.b64, p.alt, p.col, p.row)
			}
			return
		}
		g.pending = pendingKittyUpload{}
	}

	action := cmd.action
	if !cmd.hasAction {
		action = 't'
	}

	switch action {
	case 'q':
		return
	case 'f', 'a', 'c':
		g.screen(alt).unretained = true
		if cmd.more {
			g.pending = pendingKittyUpload{active: true, invalid: true, alt: alt, cmd: cmd}
		}
	case 'd':
		if len(payloadBytes) == 0 && !cmd.more {
			g.handleKittyDelete(cmd, alt, curX, curY, cellW, cellH)
		}
	case 'p':
		if len(payloadBytes) == 0 && !cmd.more {
			g.handleKittyPlace(cmd, alt, curX, curY)
		}
	case 't', 'T':
		if (cmd.medium != 0 && cmd.medium != 'd') || cmd.relative || (cmd.id > 0 && cmd.number > 0) || cmd.hasFileSizeOffset {
			g.screen(alt).unretained = true
			if cmd.more {
				g.pending = pendingKittyUpload{active: true, invalid: true, alt: alt, cmd: cmd}
			}
			return
		}
		if cmd.more {
			if len(payloadBytes) > graphicsMaxKittyChunkB64 || !isValidBase64Bytes(payloadBytes) {
				g.screen(alt).unretained = true
				g.pending = pendingKittyUpload{active: true, invalid: true, alt: alt, cmd: cmd}
				return
			}
			cmd.action = action
			g.pending = pendingKittyUpload{active: true, alt: alt, col: curX, row: curY, cmd: cmd, b64: bytes.Clone(payloadBytes)}
			return
		}
		cmd.action = action
		if !isValidBase64Bytes(payloadBytes) {
			g.screen(alt).unretained = true
			return
		}
		g.finishKittyTransmit(cmd, payloadBytes, alt, curX, curY)
	default:
		g.screen(alt).unretained = true
	}
}

func (g *graphicsState) abortPending(alt bool) {
	if g.pending.active {
		g.pending = pendingKittyUpload{}
		g.screen(alt).unretained = true
	}
}

func parseKittyHeader(hdr []byte) (kittyParsedCmd, bool) {
	cmd := kittyParsedCmd{format: 32}
	if len(hdr) == 0 {
		return cmd, true
	}
	var seen [128]bool
	for len(hdr) > 0 {
		part := hdr
		if i := bytes.IndexByte(hdr, ','); i >= 0 {
			part = hdr[:i]
			hdr = hdr[i+1:]
			if len(hdr) == 0 {
				return kittyParsedCmd{}, false
			}
		} else {
			hdr = nil
		}
		k, v, ok := bytes.Cut(part, []byte{'='})
		if !ok || len(k) != 1 || len(v) == 0 || k[0] >= 128 || seen[k[0]] {
			return kittyParsedCmd{}, false
		}
		key := k[0]
		seen[key] = true
		switch key {
		case 'a':
			if len(v) != 1 || bytes.IndexByte([]byte("tTpdqfac"), v[0]) < 0 {
				return kittyParsedCmd{}, false
			}
			cmd.action, cmd.hasAction = v[0], true
		case 't':
			if len(v) != 1 || bytes.IndexByte([]byte("dfts"), v[0]) < 0 {
				return kittyParsedCmd{}, false
			}
			cmd.medium = v[0]
		case 'f':
			n, ok := parseUint32Strict(v)
			if !ok || (n != 24 && n != 32 && n != 100) {
				return kittyParsedCmd{}, false
			}
			cmd.format = uint8(n)
		case 'o':
			if len(v) != 1 || v[0] != 'z' {
				return kittyParsedCmd{}, false
			}
			cmd.compression = 'z'
		case 'd':
			if len(v) != 1 || bytes.IndexByte([]byte("aAiInNcCpPqQxXyYzZrRfF"), v[0]) < 0 {
				return kittyParsedCmd{}, false
			}
			cmd.deleteSel = v[0]
		case 'm', 'C', 'U':
			n, ok := parseUint32Strict(v)
			if !ok || n > 1 {
				return kittyParsedCmd{}, false
			}
			if key == 'm' {
				cmd.more = n == 1
			} else if key == 'U' {
				cmd.virtual = n == 1
			}
		case 'q':
			if n, ok := parseUint32Strict(v); !ok || n > 2 {
				return kittyParsedCmd{}, false
			}
		case 'i', 'I', 'p', 'x', 'y':
			n, ok := parseUint32Strict(v)
			if !ok {
				return kittyParsedCmd{}, false
			}
			switch key {
			case 'i':
				cmd.id = n
			case 'I':
				cmd.number = n
			case 'p':
				cmd.placementID = n
			case 'x':
				cmd.x = n
			case 'y':
				cmd.y = n
			}
		case 's', 'v', 'w', 'h', 'X', 'Y':
			n, ok := parseUint32Strict(v)
			if !ok || n > graphicsMaxPixelDim {
				return kittyParsedCmd{}, false
			}
			switch key {
			case 's':
				cmd.width = n
			case 'v':
				cmd.height = n
			case 'w':
				cmd.w = n
			case 'h':
				cmd.h = n
			case 'X':
				cmd.cellOffX = n
			case 'Y':
				cmd.cellOffY = n
			}
		case 'c':
			n, ok := parseUint32Strict(v)
			if !ok || n > graphicsMaxCellSpan {
				return kittyParsedCmd{}, false
			}
			cmd.cols = n
		case 'r':
			n, ok := parseUint32Strict(v)
			if !ok || n > graphicsMaxRowSpan {
				return kittyParsedCmd{}, false
			}
			cmd.rows = n
		case 'z':
			n, ok := parseInt32Strict(v)
			if !ok {
				return kittyParsedCmd{}, false
			}
			cmd.zIndex = n
		case 'P', 'Q', 'H', 'V':
			if _, ok := parseInt32Strict(v); !ok {
				return kittyParsedCmd{}, false
			}
			cmd.relative = true
		case 'S', 'O':
			if _, ok := parseUint32Strict(v); !ok {
				return kittyParsedCmd{}, false
			}
			cmd.hasFileSizeOffset = true
		default:
			return kittyParsedCmd{}, false
		}
	}
	return cmd, true
}

func parseUint32Strict(b []byte) (uint32, bool) {
	if len(b) == 0 || len(b) > 10 {
		return 0, false
	}
	var v uint64
	for _, ch := range b {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		v = v*10 + uint64(ch-'0')
		if v > 0xffffffff {
			return 0, false
		}
	}
	return uint32(v), true
}

func parseInt32Strict(b []byte) (int32, bool) {
	if len(b) == 0 || len(b) > 11 {
		return 0, false
	}
	neg := b[0] == '-'
	if neg {
		b = b[1:]
		if len(b) == 0 {
			return 0, false
		}
	}
	var v int64
	limit := int64(0x7fffffff)
	if neg {
		limit = int64(0x80000000)
	}
	for _, ch := range b {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		v = v*10 + int64(ch-'0')
		if v > limit {
			return 0, false
		}
	}
	if neg {
		return int32(-v), true
	}
	return int32(v), true
}

func isValidBase64Bytes(b []byte) bool {
	for _, ch := range b {
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '+' || ch == '/' || ch == '=') {
			return false
		}
	}
	return true
}

func decodeKittyBase64(b64 []byte) ([]byte, bool) {
	if len(b64) == 0 || len(b64) > graphicsMaxKittyChunkB64 {
		return nil, false
	}
	pad := 0
	for i := len(b64) - 1; i >= 0 && b64[i] == '='; i-- {
		pad++
		if pad > 2 {
			return nil, false
		}
	}
	if bytes.IndexByte(b64[:len(b64)-pad], '=') >= 0 {
		return nil, false
	}
	enc := base64.StdEncoding
	if pad == 0 && len(b64)%4 != 0 {
		if len(b64)%4 == 1 {
			return nil, false
		}
		enc = base64.RawStdEncoding
	} else if len(b64)%4 != 0 {
		return nil, false
	}
	maxOut := enc.DecodedLen(len(b64))
	if maxOut > graphicsMaxKittyImageBytes+4 {
		return nil, false
	}
	out := make([]byte, maxOut)
	n, err := enc.Decode(out, b64)
	if err != nil || n == 0 || n > graphicsMaxKittyImageBytes {
		return nil, false
	}
	return out[:n], true
}

func validatePNG(data []byte) (uint32, uint32, bool) {
	if len(data) < 45 || !bytes.Equal(data[:8], pngSig) {
		return 0, 0, false
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > graphicsMaxPixelDim || cfg.Height > graphicsMaxPixelDim ||
		int64(cfg.Width)*int64(cfg.Height) > graphicsMaxPixels {
		return 0, 0, false
	}
	pos := 8
	sawIHDR, sawIDAT, sawIEND := false, false, false
	for pos < len(data) {
		if sawIEND || len(data)-pos < 12 {
			return 0, 0, false
		}
		chunkLen := binary.BigEndian.Uint32(data[pos : pos+4])
		if uint64(chunkLen) > uint64(len(data)-pos-12) {
			return 0, 0, false
		}
		typ := data[pos+4 : pos+8]
		for _, ch := range typ {
			if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z')) {
				return 0, 0, false
			}
		}
		if pos == 8 {
			if string(typ) != "IHDR" || chunkLen != 13 {
				return 0, 0, false
			}
			sawIHDR = true
		}
		switch string(typ) {
		case "IDAT":
			sawIDAT = true
		case "IEND":
			if chunkLen != 0 {
				return 0, 0, false
			}
			sawIEND = true
		}
		pos += 12 + int(chunkLen)
	}
	if !sawIHDR || !sawIDAT || !sawIEND || pos != len(data) {
		return 0, 0, false
	}
	return uint32(cfg.Width), uint32(cfg.Height), true
}

func validateKittyPayload(cmd kittyParsedCmd, decoded []byte) (uint32, uint32, bool) {
	if len(decoded) == 0 || len(decoded) > graphicsMaxKittyImageBytes {
		return 0, 0, false
	}
	switch cmd.format {
	case 24, 32:
		if cmd.width == 0 || cmd.height == 0 ||
			cmd.width > graphicsMaxPixelDim || cmd.height > graphicsMaxPixelDim ||
			int64(cmd.width)*int64(cmd.height) > graphicsMaxPixels {
			return 0, 0, false
		}
		expected := int64(cmd.width) * int64(cmd.height) * int64(cmd.format/8)
		if cmd.compression == 'z' {
			if expected > graphicsMaxKittyZlibOut {
				return 0, 0, false
			}
			zr, err := zlib.NewReader(bytes.NewReader(decoded))
			if err != nil {
				return 0, 0, false
			}
			n, err := io.Copy(io.Discard, io.LimitReader(zr, expected+1))
			if err != nil || zr.Close() != nil || n != expected {
				return 0, 0, false
			}
			return cmd.width, cmd.height, true
		}
		if int64(len(decoded)) != expected {
			return 0, 0, false
		}
		return cmd.width, cmd.height, true

	case 100:
		pngBytes := decoded
		if cmd.compression == 'z' {
			zr, err := zlib.NewReader(bytes.NewReader(decoded))
			if err != nil {
				return 0, 0, false
			}
			raw, err := io.ReadAll(io.LimitReader(zr, graphicsMaxKittyImageBytes+1))
			if err != nil || zr.Close() != nil || len(raw) > graphicsMaxKittyImageBytes {
				return 0, 0, false
			}
			pngBytes = raw
		}
		return validatePNG(pngBytes)
	default:
		return 0, 0, false
	}
}

func (g *graphicsState) finishKittyTransmit(cmd kittyParsedCmd, b64 []byte, alt bool, curX, curY int) {
	decoded, ok := decodeKittyBase64(b64)
	if !ok {
		g.screen(alt).unretained = true
		return
	}
	imgW, imgH, ok := validateKittyPayload(cmd, decoded)
	if !ok {
		g.screen(alt).unretained = true
		return
	}
	if cmd.action == 't' && cmd.id == 0 && cmd.number == 0 {
		return
	}
	if cmd.virtual && cmd.id == 0 && cmd.number == 0 {
		g.screen(alt).unretained = true
		return
	}

	img := &kittyImage{
		seq:         g.nextID(),
		id:          cmd.id,
		number:      cmd.number,
		format:      cmd.format,
		compression: cmd.compression,
		width:       imgW,
		height:      imgH,
		data:        decoded,
	}

	if cmd.id > 0 || cmd.number > 0 {
		if cmd.id > 0 {
			g.replaceKittyImageByID(cmd.id)
		}
		if !g.ensureBudget(len(img.data), true, alt) {
			g.screen(alt).unretained = true
			return
		}
		g.images = append(g.images, img)
		g.totalBytes += len(img.data)
		if cmd.action == 'T' {
			g.addKittyPlacement(img, nil, cmd, alt, curX, curY)
		}
		return
	}

	// Anonymous a=T: assign a private non-colliding projection ID for targeted replay cleanup.
	img.id = g.allocProjID()
	if !g.ensureBudget(len(img.data), false, alt) {
		g.screen(alt).unretained = true
		return
	}
	if g.addKittyPlacement(img, img, cmd, alt, curX, curY) {
		g.totalBytes += len(img.data)
	}
}

func (g *graphicsState) replaceKittyImageByID(id uint32) {
	for i := len(g.images) - 1; i >= 0; i-- {
		if g.images[i].id == id {
			oldSeq := g.images[i].seq
			g.totalBytes -= len(g.images[i].data)
			g.images = slices.Delete(g.images, i, i+1)
			g.removePlacementsByImageSeq(oldSeq)
		}
	}
	// If a harness explicitly picks an ID matching an active anonymous projID, rotate the projID.
	for s := range g.screens {
		for i := range g.screens[s].placements {
			if pl := &g.screens[s].placements[i]; pl.anonImg != nil && pl.anonImg.id == id {
				pl.anonImg.id = g.allocProjID()
			}
		}
	}
}

func (g *graphicsState) removePlacementsByImageSeq(imageSeq uint64) {
	for s := range g.screens {
		scr := &g.screens[s]
		kept := scr.placements[:0]
		for i := range scr.placements {
			pl := scr.placements[i]
			if pl.kind == graphicKitty && pl.anonImg == nil && pl.imageSeq == imageSeq {
				g.releasePlacementPayload(&pl)
				continue
			}
			kept = append(kept, pl)
		}
		clear(scr.placements[len(kept):])
		scr.placements = kept
	}
}

func (g *graphicsState) findKittyImage(id, number uint32) *kittyImage {
	for i := len(g.images) - 1; i >= 0; i-- {
		if id > 0 && g.images[i].id == id {
			return g.images[i]
		}
		if id == 0 && number > 0 && g.images[i].number == number {
			return g.images[i]
		}
	}
	return nil
}

func (g *graphicsState) findKittyImageBySeq(seq uint64) *kittyImage {
	for _, img := range g.images {
		if img.seq == seq {
			return img
		}
	}
	return nil
}

func (g *graphicsState) isImageReferenced(imageSeq uint64) bool {
	for s := range g.screens {
		for i := range g.screens[s].placements {
			pl := &g.screens[s].placements[i]
			if pl.kind == graphicKitty && pl.anonImg == nil && pl.imageSeq == imageSeq {
				return true
			}
		}
	}
	return false
}

func (g *graphicsState) handleKittyPlace(cmd kittyParsedCmd, alt bool, curX, curY int) {
	if cmd.relative || (cmd.id == 0 && cmd.number == 0) || (cmd.id > 0 && cmd.number > 0) {
		g.screen(alt).unretained = true
		return
	}
	img := g.findKittyImage(cmd.id, cmd.number)
	if img == nil {
		g.screen(alt).unretained = true
		return
	}
	g.addKittyPlacement(img, nil, cmd, alt, curX, curY)
}

func (g *graphicsState) addKittyPlacement(img, anon *kittyImage, cmd kittyParsedCmd, alt bool, curX, curY int) bool {
	if cmd.x >= img.width || cmd.y >= img.height {
		return false
	}
	srcW := cmd.w
	if srcW > 0 && cmd.x+srcW > img.width {
		srcW = img.width - cmd.x
	}
	srcH := cmd.h
	if srcH > 0 && cmd.y+srcH > img.height {
		srcH = img.height - cmd.y
	}
	scr := g.screen(alt)
	if anon == nil && cmd.placementID > 0 {
		kept := scr.placements[:0]
		for i := range scr.placements {
			pl := scr.placements[i]
			if pl.kind == graphicKitty && pl.anonImg == nil && pl.imageSeq == img.seq && pl.kitty.placementID == cmd.placementID {
				g.releasePlacementPayload(&pl)
				continue
			}
			kept = append(kept, pl)
		}
		clear(scr.placements[len(kept):])
		scr.placements = kept
	}
	for len(scr.placements) >= graphicsMaxPlacements {
		g.releasePlacementPayload(&scr.placements[0])
		scr.placements = scr.placements[1:]
		scr.unretained = true
	}
	scr.placements = append(scr.placements, graphicPlacement{
		seq:      g.nextID(),
		kind:     graphicKitty,
		col:      curX,
		row:      curY,
		imageSeq: img.seq,
		anonImg:  anon,
		kitty: kittyPlacementSpec{
			placementID: cmd.placementID,
			srcX:        cmd.x,
			srcY:        cmd.y,
			srcW:        srcW,
			srcH:        srcH,
			cellOffX:    cmd.cellOffX,
			cellOffY:    cmd.cellOffY,
			cols:        cmd.cols,
			rows:        cmd.rows,
			zIndex:      cmd.zIndex,
			virtual:     cmd.virtual,
		},
	})
	return true
}

func (g *graphicsState) handleKittyDelete(cmd kittyParsedCmd, alt bool, curX, curY, cellW, cellH int) {
	sel := cmd.deleteSel
	if sel == 0 {
		sel = 'a'
	}
	free := sel >= 'A' && sel <= 'Z'
	lower := sel
	if free {
		lower = sel - 'A' + 'a'
	}
	if lower == 'f' {
		return
	}

	scr := g.screen(alt)
	freedCandidates := make(map[uint64]struct{})

	match := func(pl *graphicPlacement) bool {
		if pl.kind != graphicKitty {
			return false
		}
		var img *kittyImage
		if pl.anonImg == nil {
			img = g.findKittyImageBySeq(pl.imageSeq)
		}
		switch lower {
		case 'a':
			return true
		case 'i':
			return img != nil && img.id != 0 && img.id == cmd.id && (cmd.placementID == 0 || pl.kitty.placementID == cmd.placementID)
		case 'n':
			return img != nil && img.number != 0 && img.number == cmd.number && (cmd.placementID == 0 || pl.kitty.placementID == cmd.placementID)
		case 'c':
			if pl.kitty.virtual {
				return false
			}
			spanC, spanR := g.placementSpan(pl, cellW, cellH)
			return curX >= pl.col && curX < pl.col+spanC && curY >= pl.row && curY < pl.row+spanR
		case 'p', 'q':
			if pl.kitty.virtual {
				return false
			}
			tx, ty := int(max(1, cmd.x))-1, int(max(1, cmd.y))-1
			spanC, spanR := g.placementSpan(pl, cellW, cellH)
			hit := tx >= pl.col && tx < pl.col+spanC && ty >= pl.row && ty < pl.row+spanR
			return hit && (lower != 'q' || pl.kitty.zIndex == cmd.zIndex)
		case 'x':
			if pl.kitty.virtual {
				return false
			}
			tx := int(max(1, cmd.x)) - 1
			spanC, _ := g.placementSpan(pl, cellW, cellH)
			return tx >= pl.col && tx < pl.col+spanC
		case 'y':
			if pl.kitty.virtual {
				return false
			}
			ty := int(max(1, cmd.y)) - 1
			_, spanR := g.placementSpan(pl, cellW, cellH)
			return ty >= pl.row && ty < pl.row+spanR
		case 'z':
			return pl.kitty.zIndex == cmd.zIndex
		case 'r':
			return img != nil && img.id != 0 && cmd.x > 0 && cmd.y >= cmd.x && img.id >= cmd.x && img.id <= cmd.y
		default:
			return false
		}
	}

	kept := scr.placements[:0]
	for i := range scr.placements {
		pl := scr.placements[i]
		if match(&pl) {
			if pl.anonImg == nil && pl.imageSeq != 0 {
				freedCandidates[pl.imageSeq] = struct{}{}
			}
			g.releasePlacementPayload(&pl)
			continue
		}
		kept = append(kept, pl)
	}
	clear(scr.placements[len(kept):])
	scr.placements = kept

	if lower == 'a' {
		scr.unretained = false
	}
	if !free {
		return
	}

	keptImgs := g.images[:0]
	for _, img := range g.images {
		drop := false
		switch lower {
		case 'a':
			drop = !g.isImageReferenced(img.seq)
		case 'i':
			drop = img.id != 0 && img.id == cmd.id && !g.isImageReferenced(img.seq)
		case 'n':
			drop = img.number != 0 && img.number == cmd.number && !g.isImageReferenced(img.seq)
		case 'r':
			drop = img.id != 0 && cmd.x > 0 && cmd.y >= cmd.x && img.id >= cmd.x && img.id <= cmd.y && !g.isImageReferenced(img.seq)
		default:
			_, ok := freedCandidates[img.seq]
			drop = ok && !g.isImageReferenced(img.seq)
		}
		if drop {
			g.totalBytes -= len(img.data)
			continue
		}
		keptImgs = append(keptImgs, img)
	}
	clear(g.images[len(keptImgs):])
	g.images = keptImgs

	if lower == 'a' && len(g.images) == 0 && len(g.screens[0].placements) == 0 && len(g.screens[1].placements) == 0 {
		g.kittyReset++
	}
}

// --- Sixel Graphics Protocol parser & validator ---

func (g *graphicsState) handleSixelDCS(params ansi.Params, data []byte, vt *cvt.Emulator, alt bool, curX, curY, cellW, cellH int) {
	sx, ok := validateSixel(params, data)
	if !ok {
		g.screen(alt).unretained = true
		return
	}
	if !g.ensureBudget(len(sx.data), false, alt) {
		g.screen(alt).unretained = true
		return
	}
	col, row := curX, curY
	if g.modes.sixelDisplayMode {
		col, row = 0, 0
	}
	spanC := max(1, (int(sx.width)+cellW-1)/cellW)
	spanR := max(1, (int(sx.height)+cellH-1)/cellH)

	scr := g.screen(alt)
	for len(scr.placements) >= graphicsMaxPlacements {
		g.releasePlacementPayload(&scr.placements[0])
		scr.placements = scr.placements[1:]
		scr.unretained = true
	}
	scr.placements = append(scr.placements, graphicPlacement{
		seq:          g.nextID(),
		kind:         graphicSixel,
		col:          col,
		row:          row,
		sixel:        sx,
		sixelCols:    spanC,
		sixelRows:    spanR,
		sixelRowHash: g.snapshotSixelHashes(vt, col, row, spanC, spanR),
		placedNow:    true,
	})
	g.totalBytes += len(sx.data)
}

func validateSixel(params ansi.Params, data []byte) (*sixelImage, bool) {
	if len(data) == 0 || len(data) > graphicsMaxSixelBytes || len(params) > graphicsMaxSixelParams {
		return nil, false
	}
	pVals := [graphicsMaxSixelParams]int{-1, -1, -1}
	for i, raw := range params {
		if raw.HasMore() {
			return nil, false
		}
		v := raw.Param(-1)
		if v < -1 || v > 65535 || (i == 0 && v > 9) || (i == 1 && v > 2) {
			return nil, false
		}
		pVals[i] = v
	}

	curX, maxX, bands := 0, 0, 1
	hasPixels, bandHasPixels := false, false
	var rasterW, rasterH uint32

	parseNum := func(i, maxVal int) (int, int, bool) {
		start, val := i, 0
		for i < len(data) && data[i] >= '0' && data[i] <= '9' {
			val = val*10 + int(data[i]-'0')
			if val > maxVal {
				return 0, i, false
			}
			i++
		}
		return val, i, i > start
	}

	for i := 0; i < len(data); {
		ch := data[i]
		switch {
		case ch >= '?' && ch <= '~':
			curX++
			if curX > graphicsMaxPixelDim {
				return nil, false
			}
			maxX = max(maxX, curX)
			hasPixels, bandHasPixels = true, true
			i++
		case ch == '$':
			curX = 0
			i++
		case ch == '-':
			curX = 0
			bands++
			if bands*6 > graphicsMaxPixelDim {
				return nil, false
			}
			bandHasPixels = false
			i++
		case ch == '!':
			cnt, next, ok := parseNum(i+1, graphicsMaxPixelDim)
			if !ok || cnt == 0 || next >= len(data) || data[next] < '?' || data[next] > '~' {
				return nil, false
			}
			curX += cnt
			if curX > graphicsMaxPixelDim {
				return nil, false
			}
			maxX = max(maxX, curX)
			hasPixels, bandHasPixels = true, true
			i = next + 1
		case ch == '"':
			i++
			var vals [4]int
			count := 0
			for count < 4 {
				limit := 65535
				if count >= 2 {
					limit = graphicsMaxPixelDim
				}
				v, next, ok := parseNum(i, limit)
				if !ok {
					return nil, false
				}
				vals[count] = v
				count++
				i = next
				if i < len(data) && data[i] == ';' {
					i++
					continue
				}
				break
			}
			if count < 2 || (i < len(data) && data[i] == ';') {
				return nil, false
			}
			if count >= 3 {
				rasterW = max(rasterW, uint32(vals[2]))
			}
			if count >= 4 {
				rasterH = max(rasterH, uint32(vals[3]))
			}
		case ch == '#':
			_, next, ok := parseNum(i+1, graphicsMaxSixelColors)
			if !ok {
				return nil, false
			}
			i = next
			if i < len(data) && data[i] == ';' {
				pu, n1, ok := parseNum(i+1, 2)
				if !ok || (pu != 1 && pu != 2) || n1 >= len(data) || data[n1] != ';' {
					return nil, false
				}
				maxXVal := 100
				if pu == 1 {
					maxXVal = 360
				}
				_, n2, ok := parseNum(n1+1, maxXVal)
				if !ok || n2 >= len(data) || data[n2] != ';' {
					return nil, false
				}
				_, n3, ok := parseNum(n2+1, 100)
				if !ok || n3 >= len(data) || data[n3] != ';' {
					return nil, false
				}
				_, n4, ok := parseNum(n3+1, 100)
				if !ok || (n4 < len(data) && data[n4] == ';') {
					return nil, false
				}
				i = n4
			}
		default:
			return nil, false
		}
	}

	if !hasPixels {
		return nil, false
	}
	effBands := bands
	if !bandHasPixels && effBands > 1 {
		effBands--
	}
	pxW := max(uint32(maxX), rasterW)
	pxH := max(uint32(effBands*6), rasterH)
	if pxW == 0 || pxH == 0 || pxW > graphicsMaxPixelDim || pxH > graphicsMaxPixelDim || int64(pxW)*int64(pxH) > graphicsMaxPixels {
		return nil, false
	}
	return &sixelImage{params: pVals, nParam: len(params), width: pxW, height: pxH, data: bytes.Clone(data)}, true
}

// --- Budget & deterministic eviction ---

func (g *graphicsState) ensureBudget(needBytes int, addingStoredImage, activeAlt bool) bool {
	if needBytes > graphicsMaxTotalBytes {
		return false
	}
	if addingStoredImage {
		for len(g.images) >= graphicsMaxKittyImages {
			if !g.evictOneKittyImage() {
				return false
			}
		}
	}
	for g.totalBytes+needBytes > graphicsMaxTotalBytes {
		if g.evictOldestUnreferencedImage() || g.evictOldestPlacement(!activeAlt) || g.evictOldestPlacement(activeAlt) || g.evictOneKittyImage() {
			continue
		}
		return false
	}
	return true
}

func (g *graphicsState) evictOldestUnreferencedImage() bool {
	for i, img := range g.images {
		if !g.isImageReferenced(img.seq) {
			g.totalBytes -= len(img.data)
			g.images = slices.Delete(g.images, i, i+1)
			return true
		}
	}
	return false
}

func (g *graphicsState) evictOneKittyImage() bool {
	if g.evictOldestUnreferencedImage() {
		return true
	}
	if len(g.images) == 0 {
		return false
	}
	img := g.images[0]
	g.totalBytes -= len(img.data)
	g.images = g.images[1:]
	for s := range g.screens {
		scr := &g.screens[s]
		before := len(scr.placements)
		kept := scr.placements[:0]
		for i := range scr.placements {
			pl := scr.placements[i]
			if pl.kind == graphicKitty && pl.anonImg == nil && pl.imageSeq == img.seq {
				continue
			}
			kept = append(kept, pl)
		}
		if len(kept) != before {
			clear(scr.placements[len(kept):])
			scr.placements = kept
			scr.unretained = true
		}
	}
	return true
}

func (g *graphicsState) evictOldestPlacement(alt bool) bool {
	scr := g.screen(alt)
	if len(scr.placements) == 0 {
		return false
	}
	pl := scr.placements[0]
	scr.placements = scr.placements[1:]
	scr.unretained = true
	if pl.anonImg != nil || pl.sixel != nil {
		g.releasePlacementPayload(&pl)
		return true
	}
	if pl.imageSeq != 0 && !g.isImageReferenced(pl.imageSeq) {
		for i, img := range g.images {
			if img.seq == pl.imageSeq {
				g.totalBytes -= len(img.data)
				g.images = slices.Delete(g.images, i, i+1)
				break
			}
		}
	}
	return true
}

// --- Geometry projection, cropping, and safe degradation ---

func (g *graphicsState) placementSpan(pl *graphicPlacement, cellW, cellH int) (int, int) {
	if pl.kind == graphicSixel {
		if pl.sixelCols > 0 && pl.sixelRows > 0 {
			return pl.sixelCols, pl.sixelRows
		}
		return max(1, (int(pl.sixel.width)+cellW-1)/cellW), max(1, (int(pl.sixel.height)+cellH-1)/cellH)
	}
	img := pl.anonImg
	if img == nil {
		img = g.findKittyImageBySeq(pl.imageSeq)
	}
	if img == nil {
		return 1, 1
	}
	srcW, srcH := pl.kitty.srcW, pl.kitty.srcH
	if srcW == 0 {
		srcW = img.width - pl.kitty.srcX
	}
	if srcH == 0 {
		srcH = img.height - pl.kitty.srcY
	}
	c, r := int(pl.kitty.cols), int(pl.kitty.rows)
	switch {
	case c > 0 && r > 0:
		return c, r
	case c > 0:
		estR := int((uint64(srcH)*uint64(c)*uint64(cellW) + uint64(srcW)*uint64(cellH) - 1) / max(1, uint64(srcW)*uint64(cellH)))
		return c, max(1, estR)
	case r > 0:
		estC := int((uint64(srcW)*uint64(r)*uint64(cellH) + uint64(srcH)*uint64(cellW) - 1) / max(1, uint64(srcH)*uint64(cellW)))
		return max(1, estC), r
	default:
		return max(1, (int(srcW)+cellW-1)/cellW), max(1, (int(srcH)+cellH-1)/cellH)
	}
}

func (g *graphicsState) projectPlacements(alt bool, origin uv.Position, vCols, vRows, canonW, canonH, cellW, cellH int, rawPrimary bool) ([]viewerKittyPlacement, []viewerSixelPlacement) {
	scr := g.screen(alt)
	if len(scr.placements) == 0 || vCols <= 0 || vRows <= 0 {
		return nil, nil
	}
	sameOrLarger := origin.X == 0 && origin.Y == 0 && vCols >= canonW && vRows >= canonH
	var kitties []viewerKittyPlacement
	var sixels []viewerSixelPlacement
	for i := range scr.placements {
		pl := &scr.placements[i]
		switch pl.kind {
		case graphicKitty:
			if kp, ok := g.projectKitty(pl, origin, vCols, vRows, sameOrLarger, cellW, cellH, rawPrimary); ok {
				kitties = append(kitties, kp)
			}
		case graphicSixel:
			if sp, ok := g.projectSixel(pl, origin, vCols, vRows, sameOrLarger, cellW, cellH); ok {
				sixels = append(sixels, sp)
			}
		}
	}
	return kitties, sixels
}

func (g *graphicsState) projectKitty(pl *graphicPlacement, origin uv.Position, vCols, vRows int, sameOrLarger bool, cellW, cellH int, rawPrimary bool) (viewerKittyPlacement, bool) {
	img := pl.anonImg
	if img == nil {
		img = g.findKittyImageBySeq(pl.imageSeq)
	}
	if img == nil {
		return viewerKittyPlacement{}, false
	}

	imageID, imageNum, placeID, rawAnon := img.id, img.number, pl.kitty.placementID, false
	if pl.anonImg != nil {
		if rawPrimary {
			// Live foreground primary received raw anonymous a=T (no AX projID).
			imageID, placeID, rawAnon = 0, 0, true
		} else {
			// Projected anonymous placement uses private projID + placeID=1 for targeted cleanup.
			placeID = 1
		}
	}

	mk := func(vx, vy int, cols, rows, sx, sy, sw, sh, ox, oy uint32) viewerKittyPlacement {
		return viewerKittyPlacement{
			seq: pl.seq, imageSeq: pl.imageSeq, vx: vx, vy: vy,
			cols: cols, rows: rows, srcX: sx, srcY: sy, srcW: sw, srcH: sh,
			cellOffX: ox, cellOffY: oy, zIndex: pl.kitty.zIndex,
			imageID: imageID, imageNum: imageNum, placeID: placeID,
			virtual: pl.kitty.virtual, rawAnon: rawAnon, anonImg: pl.anonImg,
		}
	}

	if pl.kitty.virtual {
		return mk(0, 0, pl.kitty.cols, pl.kitty.rows, pl.kitty.srcX, pl.kitty.srcY, pl.kitty.srcW, pl.kitty.srcH, pl.kitty.cellOffX, pl.kitty.cellOffY), true
	}
	if sameOrLarger && pl.col >= 0 && pl.col < vCols && pl.row >= 0 && pl.row < vRows {
		return mk(pl.col, pl.row, pl.kitty.cols, pl.kitty.rows, pl.kitty.srcX, pl.kitty.srcY, pl.kitty.srcW, pl.kitty.srcH, pl.kitty.cellOffX, pl.kitty.cellOffY), true
	}

	spanC, spanR := g.placementSpan(pl, cellW, cellH)
	visLeft, visTop := max(pl.col, origin.X), max(pl.row, origin.Y)
	visRight, visBottom := min(pl.col+spanC, origin.X+vCols), min(pl.row+spanR, origin.Y+vRows)
	if visLeft >= visRight || visTop >= visBottom {
		return viewerKittyPlacement{}, false
	}
	if visLeft == pl.col && visTop == pl.row && visRight == pl.col+spanC && visBottom == pl.row+spanR {
		return mk(pl.col-origin.X, pl.row-origin.Y, pl.kitty.cols, pl.kitty.rows, pl.kitty.srcX, pl.kitty.srcY, pl.kitty.srcW, pl.kitty.srcH, pl.kitty.cellOffX, pl.kitty.cellOffY), true
	}

	// Partial crop requires explicit cell dimensions (c, r) and no sub-cell pixel offset.
	if pl.kitty.cols == 0 || pl.kitty.rows == 0 || pl.kitty.cellOffX != 0 || pl.kitty.cellOffY != 0 {
		return viewerKittyPlacement{}, false
	}
	baseX, baseY := pl.kitty.srcX, pl.kitty.srcY
	baseW, baseH := pl.kitty.srcW, pl.kitty.srcH
	if baseW == 0 {
		baseW = img.width - baseX
	}
	if baseH == 0 {
		baseH = img.height - baseY
	}
	visC, visR := visRight-visLeft, visBottom-visTop
	cropX := baseX + uint32(uint64(visLeft-pl.col)*uint64(baseW)/uint64(spanC))
	cropY := baseY + uint32(uint64(visTop-pl.row)*uint64(baseH)/uint64(spanR))
	cropW := uint32(uint64(visC) * uint64(baseW) / uint64(spanC))
	cropH := uint32(uint64(visR) * uint64(baseH) / uint64(spanR))
	if cropW == 0 || cropH == 0 || cropX+cropW > img.width || cropY+cropH > img.height {
		return viewerKittyPlacement{}, false
	}
	return mk(visLeft-origin.X, visTop-origin.Y, uint32(visC), uint32(visR), cropX, cropY, cropW, cropH, 0, 0), true
}

func (g *graphicsState) projectSixel(pl *graphicPlacement, origin uv.Position, vCols, vRows int, sameOrLarger bool, cellW, cellH int) (viewerSixelPlacement, bool) {
	if pl.sixel == nil || pl.col < origin.X || pl.row < origin.Y {
		return viewerSixelPlacement{}, false
	}
	vx, vy := pl.col-origin.X, pl.row-origin.Y
	if vx >= vCols || vy >= vRows {
		return viewerSixelPlacement{}, false
	}
	minCellH := min(cellH, graphicsMinSixelCellPxH)
	safeRows := max(1, (int(pl.sixel.height)+minCellH-1)/minCellH)
	if vy+safeRows > vRows {
		return viewerSixelPlacement{}, false
	}
	spanC := max(1, (int(pl.sixel.width)+cellW-1)/cellW)
	if !sameOrLarger && vx+spanC > vCols {
		return viewerSixelPlacement{}, false
	}
	return viewerSixelPlacement{
		seq: pl.seq, vx: vx, vy: vy, spanCols: spanC,
		spanRows: max(safeRows, max(1, (int(pl.sixel.height)+cellH-1)/cellH)),
		sixel:    pl.sixel,
	}, true
}

// --- Viewer synchronization & targeted image-specific cleanup ---

func (v *viewer) ensureGraphics() *viewerGraphics {
	if v.graphics == nil {
		v.graphics = &viewerGraphics{}
	}
	return v.graphics
}

func clearTrackedKittyPlacements(b *bytes.Buffer, list []viewerKittyPlacement) {
	if len(list) == 0 {
		return
	}
	type pair struct{ key, pid uint32 }
	collect := func(byNum bool) (whole []uint32, pairs []pair) {
		wholeSet := make(map[uint32]bool)
		pairSet := make(map[pair]bool)
		for _, p := range list {
			if p.rawAnon {
				continue // Never issue a terminal-wide delete for raw anonymous foreground images.
			}
			var k uint32
			if byNum {
				if p.imageID != 0 || p.imageNum == 0 {
					continue
				}
				k = p.imageNum
			} else {
				if p.imageID == 0 {
					continue
				}
				k = p.imageID
			}
			if p.placeID == 0 {
				if !wholeSet[k] {
					wholeSet[k] = true
					whole = append(whole, k)
				}
			} else if pr := (pair{k, p.placeID}); !pairSet[pr] {
				pairSet[pr] = true
				pairs = append(pairs, pr)
			}
		}
		slices.Sort(whole)
		slices.SortFunc(pairs, func(a, b pair) int {
			return cmp.Or(cmp.Compare(a.key, b.key), cmp.Compare(a.pid, b.pid))
		})
		pairs = slices.DeleteFunc(pairs, func(pr pair) bool { return wholeSet[pr.key] })
		return whole, pairs
	}
	idWhole, idPairs := collect(false)
	for _, id := range idWhole {
		writeKittyDeleteByID(b, 'i', id, 0)
	}
	for _, pr := range idPairs {
		writeKittyDeleteByID(b, 'i', pr.key, pr.pid)
	}
	numWhole, numPairs := collect(true)
	for _, num := range numWhole {
		writeKittyDeleteByNum(b, 'n', num, 0)
	}
	for _, pr := range numPairs {
		writeKittyDeleteByNum(b, 'n', pr.key, pr.pid)
	}
}

func freeAllTrackedKitty(b *bytes.Buffer, vg *viewerGraphics) {
	idSet := make(map[uint32]bool)
	numSet := make(map[uint32]bool)
	var ids, nums []uint32
	add := func(id, num uint32) {
		if id > 0 && !idSet[id] {
			idSet[id] = true
			ids = append(ids, id)
		} else if id == 0 && num > 0 && !numSet[num] {
			numSet[num] = true
			nums = append(nums, num)
		}
	}
	for _, up := range vg.uploaded {
		add(up.id, up.num)
	}
	for _, p := range vg.kittyVisible {
		if !p.rawAnon {
			add(p.imageID, p.imageNum)
		}
	}
	for _, p := range vg.savedMainKitty {
		if !p.rawAnon {
			add(p.imageID, p.imageNum)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		writeKittyDeleteByID(b, 'I', id, 0)
	}
	slices.Sort(nums)
	for _, num := range nums {
		writeKittyDeleteByNum(b, 'N', num, 0)
	}
	vg.uploaded = nil
	vg.kittyVisible = nil
	vg.savedMainKitty = nil
}

func (d *display) paintHistoryWithGraphics(v *viewer) {
	if v.graphics == nil {
		v.paintHistory()
		return
	}
	v.graphics.sixelVisible = nil
	v.graphics.sawRawSixel = false

	var del bytes.Buffer
	clearTrackedKittyPlacements(&del, v.graphics.kittyVisible)
	v.graphics.kittyVisible = nil
	if del.Len() == 0 {
		v.paintHistory()
		return
	}
	origOut := v.out
	tmp := newViewerQueue()
	v.out = tmp
	v.paintHistory()
	v.out = origOut
	frame, ok := tmp.take()
	if !ok {
		return
	}
	v.enqueue(insertAfterSyncStart(frame, del.String()))
}

func insertAfterSyncStart(frame []byte, seq string) []byte {
	syncStart := []byte(ansi.SetModeSynchronizedOutput)
	idx := bytes.Index(frame, syncStart)
	if idx < 0 {
		out := make([]byte, 0, len(seq)+len(frame))
		out = append(out, seq...)
		out = append(out, frame...)
		return out
	}
	pos := idx + len(syncStart)
	out := make([]byte, 0, len(frame)+len(seq))
	out = append(out, frame[:pos]...)
	out = append(out, seq...)
	out = append(out, frame[pos:]...)
	return out
}

func (d *display) syncLivePrimaryGraphics(v *viewer) {
	if d.graphics == nil && v.graphics == nil {
		return
	}
	vg := v.ensureGraphics()
	if d.graphics == nil {
		return
	}
	alt := d.vt.IsAltScreen()
	if vg.initialized && vg.alt != alt {
		if alt {
			vg.savedMainKitty = vg.kittyVisible
		} else {
			vg.savedMainKitty = nil
		}
	}
	vg.initialized = true
	vg.alt = alt
	vg.kittyReset = d.graphics.kittyReset
	vg.desynced = false
	// Preserve any private projIDs previously uploaded to this viewer while passive
	// that are still live anonymous placements on d.graphics.
	var prevProj map[uint64]uploadedKitty
	if len(vg.uploaded) > 0 {
		for s := range d.graphics.screens {
			for i := range d.graphics.screens[s].placements {
				if pl := &d.graphics.screens[s].placements[i]; pl.anonImg != nil {
					if up, ok := vg.uploaded[pl.anonImg.seq]; ok {
						if prevProj == nil {
							prevProj = make(map[uint64]uploadedKitty)
						}
						prevProj[pl.anonImg.seq] = up
					}
				}
			}
		}
	}
	if len(d.graphics.images) > 0 || len(prevProj) > 0 {
		if vg.uploaded == nil {
			vg.uploaded = make(map[uint64]uploadedKitty, len(d.graphics.images)+len(prevProj))
		}
		clear(vg.uploaded)
		for _, img := range d.graphics.images {
			vg.uploaded[img.seq] = uploadedKitty{id: img.id, num: img.number}
		}
		for seq, up := range prevProj {
			vg.uploaded[seq] = up
		}
	} else {
		vg.uploaded = nil
	}
	cellW, cellH := d.cellPixels()
	kitties, sixels := d.graphics.projectPlacements(alt, uv.Position{}, int(v.cols), int(v.rows), d.vt.Width(), d.vt.Height(), cellW, cellH, true)
	for i := range kitties {
		if kitties[i].rawAnon && kitties[i].anonImg != nil {
			if up, ok := prevProj[kitties[i].anonImg.seq]; ok {
				kitties[i].imageID = up.id
				kitties[i].placeID = 1
				kitties[i].rawAnon = false
			}
		}
	}
	if len(sixels) > 0 || d.graphics.hasActiveSixel(alt) {
		vg.sawRawSixel = true
	}
	vg.kittyVisible = kitties
	vg.sixelVisible = sixels
}

func (d *display) prepareGraphicsPaint(v *viewer, origin uv.Position, full, reconcile, altChanged, panned bool) bool {
	if d.graphics == nil && v.graphics == nil {
		return false
	}
	vg := v.ensureGraphics()
	rows := int(v.rows)
	if cap(vg.paintedRows) < rows {
		vg.paintedRows = make([]bool, rows)
	} else {
		vg.paintedRows = vg.paintedRows[:rows]
		clear(vg.paintedRows)
	}
	if full || len(vg.sixelVisible) == 0 || len(v.lines) == 0 {
		return false
	}
	var desiredSixel []viewerSixelPlacement
	if d.graphics != nil {
		cellW, cellH := d.cellPixels()
		_, desiredSixel = d.graphics.projectPlacements(d.vt.IsAltScreen(), origin, int(v.cols), int(v.rows), d.vt.Width(), d.vt.Height(), cellW, cellH, false)
	}
	forceScan := false
	for _, old := range vg.sixelVisible {
		if hasExactSixelPlacement(desiredSixel, old) {
			continue
		}
		y0, y1 := max(0, old.vy), min(len(v.lines), old.vy+max(1, old.spanRows))
		for ry := y0; ry < y1; ry++ {
			v.lines[ry] = []byte{0}
			forceScan = true
		}
	}
	return forceScan
}

func (d *display) noteGraphicsPaintedRows(v *viewer, firstRow, lastRow int) {
	if v.graphics == nil {
		return
	}
	pr := v.graphics.paintedRows
	y0, y1 := max(0, firstRow), min(len(pr)-1, lastRow)
	for ry := y0; ry <= y1; ry++ {
		pr[ry] = true
	}
}

func (d *display) graphicsMarkDesynced(v *viewer) {
	if v.graphics != nil {
		v.graphics.desynced = true
	}
}

func kittyPlacementGeomEqual(a, b viewerKittyPlacement) bool {
	return a.seq == b.seq && a.imageSeq == b.imageSeq &&
		a.vx == b.vx && a.vy == b.vy &&
		a.cols == b.cols && a.rows == b.rows &&
		a.srcX == b.srcX && a.srcY == b.srcY && a.srcW == b.srcW && a.srcH == b.srcH &&
		a.cellOffX == b.cellOffX && a.cellOffY == b.cellOffY &&
		a.zIndex == b.zIndex && a.virtual == b.virtual
}

func kittyPlacementEqual(a, b viewerKittyPlacement) bool {
	if !kittyPlacementGeomEqual(a, b) {
		return false
	}
	// A former live primary already showing this exact raw anonymous placement at the
	// same coordinates needs no duplicate projected re-upload.
	if (a.rawAnon || b.rawAnon) && a.anonImg != nil && b.anonImg != nil {
		return true
	}
	return a.rawAnon == b.rawAnon && a.imageID == b.imageID && a.imageNum == b.imageNum && a.placeID == b.placeID
}

func kittyTransmitWireSize(img *kittyImage) int {
	b64Len := base64.StdEncoding.EncodedLen(len(img.data))
	chunks := max(1, (b64Len+graphicsMaxKittyReplyChunk-1)/graphicsMaxKittyReplyChunk)
	return b64Len + chunks*24 + 96
}

// emitGraphics writes bounded, canonically re-serialized Kitty and Sixel updates
// into b using only image-specific Kitty deletes (never synthetic d=a or d=A).
func (d *display) emitGraphics(b *bytes.Buffer, v *viewer, origin uv.Position, full, reconcile, altChanged, panned bool) bool {
	if d.graphics == nil && v.graphics == nil {
		return false
	}
	vg := v.ensureGraphics()
	before := b.Len()
	alt := d.vt.IsAltScreen()
	primary := len(d.viewers) > 0 && d.viewers[0] == v

	frameBudget := min(graphicsMaxFrameBytes, max(0, maxFrame-graphicsMaxFrameHeadroom-before))
	canFit := func(need int) bool {
		return (b.Len()-before)+need <= frameBudget
	}

	var desiredKitty []viewerKittyPlacement
	var desiredSixel []viewerSixelPlacement
	if d.graphics != nil {
		cellW, cellH := d.cellPixels()
		desiredKitty, desiredSixel = d.graphics.projectPlacements(alt, origin, int(v.cols), int(v.rows), d.vt.Width(), d.vt.Height(), cellW, cellH, false)
	}

	// --- 1. Kitty synchronization (strictly image-specific cleanup, never d=a / d=A) ---
	if !vg.initialized && d.graphics != nil {
		vg.kittyReset = d.graphics.kittyReset
	}

	needTargetedReset := reconcile || vg.desynced || (d.graphics != nil && vg.kittyReset != d.graphics.kittyReset)
	if needTargetedReset {
		freeAllTrackedKitty(b, vg)
		vg.desynced = false
		if d.graphics != nil {
			vg.kittyReset = d.graphics.kittyReset
		}
	} else if altChanged {
		if alt {
			vg.savedMainKitty = vg.kittyVisible
			vg.kittyVisible = nil
		} else {
			// Returning to main screen: clean only removed/unnamed tracked placements,
			// then allow idempotent a=p re-placement without re-uploading pixels.
			var toClear []viewerKittyPlacement
			for _, old := range vg.savedMainKitty {
				if old.rawAnon {
					continue
				}
				if old.placeID == 0 || !hasKittyIDAndPlace(desiredKitty, old.imageID, old.placeID) {
					toClear = append(toClear, old)
				}
			}
			clearTrackedKittyPlacements(b, toClear)
			vg.savedMainKitty = nil
			vg.kittyVisible = nil
		}
	}

	// Free images no longer live on display (including deleted/evicted anonymous projIDs).
	if len(vg.uploaded) > 0 {
		liveSeqs := make(map[uint64]struct{})
		liveIDs := make(map[uint32]struct{})
		liveNums := make(map[uint32]struct{})
		if d.graphics != nil {
			for _, img := range d.graphics.images {
				liveSeqs[img.seq] = struct{}{}
				if img.id > 0 {
					liveIDs[img.id] = struct{}{}
				} else if img.number > 0 {
					liveNums[img.number] = struct{}{}
				}
			}
			for s := range d.graphics.screens {
				for i := range d.graphics.screens[s].placements {
					if pl := &d.graphics.screens[s].placements[i]; pl.anonImg != nil {
						liveSeqs[pl.anonImg.seq] = struct{}{}
						liveIDs[pl.anonImg.id] = struct{}{}
					}
				}
			}
		}
		var freedIDs, freedNums []uint32
		freedIDSet := make(map[uint32]bool)
		freedNumSet := make(map[uint32]bool)
		for seq, up := range vg.uploaded {
			if _, ok := liveSeqs[seq]; ok {
				continue
			}
			delete(vg.uploaded, seq)
			if up.id > 0 {
				if _, stillID := liveIDs[up.id]; !stillID && !freedIDSet[up.id] {
					freedIDSet[up.id] = true
					freedIDs = append(freedIDs, up.id)
				}
			} else if up.num > 0 {
				if _, stillNum := liveNums[up.num]; !stillNum && !freedNumSet[up.num] {
					freedNumSet[up.num] = true
					freedNums = append(freedNums, up.num)
				}
			}
		}
		slices.Sort(freedIDs)
		for _, id := range freedIDs {
			writeKittyDeleteByID(b, 'I', id, 0)
		}
		slices.Sort(freedNums)
		for _, num := range freedNums {
			writeKittyDeleteByNum(b, 'N', num, 0)
		}
		if len(freedIDSet) > 0 || len(freedNumSet) > 0 {
			prune := func(p viewerKittyPlacement) bool {
				return (p.imageID > 0 && freedIDSet[p.imageID]) || (p.imageID == 0 && p.imageNum > 0 && freedNumSet[p.imageNum])
			}
			vg.kittyVisible = slices.DeleteFunc(vg.kittyVisible, prune)
			vg.savedMainKitty = slices.DeleteFunc(vg.savedMainKitty, prune)
		}
	}

	// Diff remaining visible placements against desiredKitty using targeted deletes only.
	if len(vg.kittyVisible) > 0 {
		var remaining []viewerKittyPlacement
		clearedIDs := make(map[uint32]bool)
		clearedNums := make(map[uint32]bool)
		for _, old := range vg.kittyVisible {
			if hasExactKittyPlacement(desiredKitty, old) {
				remaining = append(remaining, old)
				continue
			}
			if old.rawAnon {
				// Never issue a blanket delete for raw anonymous foreground images.
				continue
			}
			if old.imageID > 0 && old.placeID > 0 {
				if !hasKittyIDAndPlace(desiredKitty, old.imageID, old.placeID) {
					writeKittyDeleteByID(b, 'i', old.imageID, old.placeID)
				}
				continue
			}
			if old.imageID > 0 {
				if !clearedIDs[old.imageID] {
					writeKittyDeleteByID(b, 'i', old.imageID, 0)
					clearedIDs[old.imageID] = true
				}
				continue
			}
			if old.imageNum > 0 && !clearedNums[old.imageNum] {
				writeKittyDeleteByNum(b, 'n', old.imageNum, 0)
				clearedNums[old.imageNum] = true
			}
		}
		if len(clearedIDs) > 0 || len(clearedNums) > 0 {
			remaining = slices.DeleteFunc(remaining, func(p viewerKittyPlacement) bool {
				return (p.imageID > 0 && clearedIDs[p.imageID]) || (p.imageID == 0 && p.imageNum > 0 && clearedNums[p.imageNum])
			})
		}
		vg.kittyVisible = remaining
	}

	// Detect shadowed I= placements: only reset a multi-image I=<num> group if a
	// missing placement needs an image strictly OLDER than one already uploaded on vg.
	if d.graphics != nil && len(vg.uploaded) > 0 {
		maxUploadedSeqByNum := make(map[uint32]uint64)
		for seq, up := range vg.uploaded {
			if up.id == 0 && up.num > 0 && seq > maxUploadedSeqByNum[up.num] {
				maxUploadedSeqByNum[up.num] = seq
			}
		}
		var shadowedNums []uint32
		shadowedSet := make(map[uint32]bool)
		for _, kp := range desiredKitty {
			if kp.imageID == 0 && kp.imageNum > 0 && !hasExactKittyPlacement(vg.kittyVisible, kp) {
				if maxSeq := maxUploadedSeqByNum[kp.imageNum]; maxSeq > kp.imageSeq && !shadowedSet[kp.imageNum] {
					shadowedSet[kp.imageNum] = true
					shadowedNums = append(shadowedNums, kp.imageNum)
				}
			}
		}
		slices.Sort(shadowedNums)
		for _, num := range shadowedNums {
			writeKittyDeleteByNum(b, 'N', num, 0)
			vg.kittyVisible = slices.DeleteFunc(vg.kittyVisible, func(p viewerKittyPlacement) bool {
				return p.imageID == 0 && p.imageNum == num
			})
			for seq, up := range vg.uploaded {
				if up.id == 0 && up.num == num {
					delete(vg.uploaded, seq)
				}
			}
		}
	}

	// Upload required stored Kitty images in creation order, interleaving placements
	// for multi-image I= groups right after their own upload.
	numCounts := make(map[uint32]int)
	if d.graphics != nil {
		for _, img := range d.graphics.images {
			if img.id == 0 && img.number > 0 {
				numCounts[img.number]++
			}
		}
	}
	emittedSeq := make(map[uint64]bool)
	if d.graphics != nil && len(d.graphics.images) > 0 {
		var needed map[uint64]struct{}
		if !primary {
			needed = make(map[uint64]struct{}, len(desiredKitty))
			for _, kp := range desiredKitty {
				if kp.anonImg == nil && kp.imageSeq != 0 {
					needed[kp.imageSeq] = struct{}{}
				}
			}
		}
		for _, img := range d.graphics.images {
			if !primary {
				if _, ok := needed[img.seq]; !ok {
					continue
				}
			}
			if vg.uploaded != nil {
				if _, already := vg.uploaded[img.seq]; already {
					continue
				}
			}
			if !canFit(kittyTransmitWireSize(img)) {
				continue
			}
			writeKittyTransmit(b, img)
			if vg.uploaded == nil {
				vg.uploaded = make(map[uint64]uploadedKitty)
			}
			vg.uploaded[img.seq] = uploadedKitty{id: img.id, num: img.number}
			if img.id == 0 && img.number > 0 && numCounts[img.number] > 1 {
				for _, kp := range desiredKitty {
					if kp.imageSeq == img.seq && kp.anonImg == nil && !hasExactKittyPlacement(vg.kittyVisible, kp) && canFit(128) {
						writeKittyPlace(b, kp)
						emittedSeq[kp.seq] = true
					}
				}
			}
		}
	}

	// Emit remaining Kitty placements (including projected anonymous placements under private projID).
	var nextVisible []viewerKittyPlacement
	for _, kp := range desiredKitty {
		if existing, ok := findExactKittyPlacement(vg.kittyVisible, kp); ok {
			nextVisible = append(nextVisible, existing)
			continue
		}
		if emittedSeq[kp.seq] {
			nextVisible = append(nextVisible, kp)
			continue
		}
		if kp.anonImg != nil {
			if _, uploaded := vg.uploaded[kp.anonImg.seq]; !uploaded {
				if !canFit(kittyTransmitWireSize(kp.anonImg) + 128) {
					continue
				}
				writeKittyTransmit(b, kp.anonImg)
				if vg.uploaded == nil {
					vg.uploaded = make(map[uint64]uploadedKitty)
				}
				vg.uploaded[kp.anonImg.seq] = uploadedKitty{id: kp.anonImg.id}
			}
		} else if _, uploaded := vg.uploaded[kp.imageSeq]; !uploaded {
			// Image upload was skipped due to frame budget; skip its placement cleanly.
			continue
		}
		if !canFit(128) {
			continue
		}
		writeKittyPlace(b, kp)
		nextVisible = append(nextVisible, kp)
	}
	vg.kittyVisible = nextVisible

	// --- 2. Sixel synchronization ---
	reemitAllSixel := full || reconcile || altChanged || panned || vg.desynced || vg.sawRawSixel
	vg.sawRawSixel = false
	sixelModeCleared := false
	var nextSixel []viewerSixelPlacement
	for _, sp := range desiredSixel {
		need := reemitAllSixel || !hasExactSixelPlacement(vg.sixelVisible, sp)
		if !need {
			y0, y1 := max(0, sp.vy), min(len(vg.paintedRows), sp.vy+max(1, sp.spanRows))
			for ry := y0; ry < y1; ry++ {
				if vg.paintedRows[ry] {
					need = true
					break
				}
			}
		}
		if !need {
			nextSixel = append(nextSixel, sp)
			continue
		}
		if !canFit(len(sp.sixel.data) + 48) {
			continue
		}
		if !sixelModeCleared && d.graphics != nil && d.graphics.modes.sixelDisplayModeEver {
			b.WriteString("\x1b[?80l")
			sixelModeCleared = true
		}
		writeSixelReplay(b, sp)
		nextSixel = append(nextSixel, sp)
	}
	if sixelModeCleared && primary && d.graphics != nil && d.graphics.modes.sixelDisplayMode {
		b.WriteString("\x1b[?80h")
	}
	vg.sixelVisible = nextSixel
	vg.initialized = true
	vg.alt = alt
	vg.desynced = false

	return b.Len() > before
}

func findExactKittyPlacement(list []viewerKittyPlacement, target viewerKittyPlacement) (viewerKittyPlacement, bool) {
	for _, item := range list {
		if kittyPlacementEqual(item, target) {
			return item, true
		}
	}
	return viewerKittyPlacement{}, false
}

func hasExactKittyPlacement(list []viewerKittyPlacement, target viewerKittyPlacement) bool {
	_, ok := findExactKittyPlacement(list, target)
	return ok
}

func hasKittyIDAndPlace(list []viewerKittyPlacement, id, placeID uint32) bool {
	if id == 0 {
		return false
	}
	for _, item := range list {
		if item.imageID == id && item.placeID == placeID {
			return true
		}
	}
	return false
}

func hasExactSixelPlacement(list []viewerSixelPlacement, target viewerSixelPlacement) bool {
	for _, item := range list {
		if item.seq == target.seq && item.vx == target.vx && item.vy == target.vy {
			return true
		}
	}
	return false
}

func writeKittyDeleteByID(b *bytes.Buffer, sel byte, id, placeID uint32) {
	b.WriteString("\x1b_Ga=d,d=")
	b.WriteByte(sel)
	b.WriteString(",i=")
	b.WriteString(strconv.FormatUint(uint64(id), 10))
	if placeID > 0 {
		b.WriteString(",p=")
		b.WriteString(strconv.FormatUint(uint64(placeID), 10))
	}
	b.WriteString(",q=2\x1b\\")
}

func writeKittyDeleteByNum(b *bytes.Buffer, sel byte, num, placeID uint32) {
	b.WriteString("\x1b_Ga=d,d=")
	b.WriteByte(sel)
	b.WriteString(",I=")
	b.WriteString(strconv.FormatUint(uint64(num), 10))
	if placeID > 0 {
		b.WriteString(",p=")
		b.WriteString(strconv.FormatUint(uint64(placeID), 10))
	}
	b.WriteString(",q=2\x1b\\")
}

func writeKittyPlacementParams(b *bytes.Buffer, kp viewerKittyPlacement) {
	if kp.placeID > 0 {
		b.WriteString(",p=")
		b.WriteString(strconv.FormatUint(uint64(kp.placeID), 10))
	}
	if kp.srcX > 0 {
		b.WriteString(",x=")
		b.WriteString(strconv.FormatUint(uint64(kp.srcX), 10))
	}
	if kp.srcY > 0 {
		b.WriteString(",y=")
		b.WriteString(strconv.FormatUint(uint64(kp.srcY), 10))
	}
	if kp.srcW > 0 {
		b.WriteString(",w=")
		b.WriteString(strconv.FormatUint(uint64(kp.srcW), 10))
	}
	if kp.srcH > 0 {
		b.WriteString(",h=")
		b.WriteString(strconv.FormatUint(uint64(kp.srcH), 10))
	}
	if kp.cellOffX > 0 {
		b.WriteString(",X=")
		b.WriteString(strconv.FormatUint(uint64(kp.cellOffX), 10))
	}
	if kp.cellOffY > 0 {
		b.WriteString(",Y=")
		b.WriteString(strconv.FormatUint(uint64(kp.cellOffY), 10))
	}
	if kp.cols > 0 {
		b.WriteString(",c=")
		b.WriteString(strconv.FormatUint(uint64(kp.cols), 10))
	}
	if kp.rows > 0 {
		b.WriteString(",r=")
		b.WriteString(strconv.FormatUint(uint64(kp.rows), 10))
	}
	if kp.zIndex != 0 {
		b.WriteString(",z=")
		b.WriteString(strconv.FormatInt(int64(kp.zIndex), 10))
	}
	if kp.virtual {
		b.WriteString(",U=1")
	} else {
		b.WriteString(",C=1")
	}
}

func writeKittyTransmit(b *bytes.Buffer, img *kittyImage) {
	encoded := base64.StdEncoding.EncodeToString(img.data)
	chunked := len(encoded) > graphicsMaxKittyReplyChunk

	b.WriteString("\x1b_Ga=t,t=d,f=")
	b.WriteString(strconv.Itoa(int(img.format)))
	if img.format != 100 {
		b.WriteString(",s=")
		b.WriteString(strconv.FormatUint(uint64(img.width), 10))
		b.WriteString(",v=")
		b.WriteString(strconv.FormatUint(uint64(img.height), 10))
	}
	if img.compression == 'z' {
		b.WriteString(",o=z")
	}
	if img.id > 0 {
		b.WriteString(",i=")
		b.WriteString(strconv.FormatUint(uint64(img.id), 10))
	} else if img.number > 0 {
		b.WriteString(",I=")
		b.WriteString(strconv.FormatUint(uint64(img.number), 10))
	}
	if chunked {
		b.WriteString(",m=1,q=2;")
		b.WriteString(encoded[:graphicsMaxKittyReplyChunk])
		b.WriteString("\x1b\\")
		for off := graphicsMaxKittyReplyChunk; off < len(encoded); off += graphicsMaxKittyReplyChunk {
			end := min(len(encoded), off+graphicsMaxKittyReplyChunk)
			b.WriteString("\x1b_Gm=")
			if end < len(encoded) {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
			b.WriteString(",q=2;")
			b.WriteString(encoded[off:end])
			b.WriteString("\x1b\\")
		}
		return
	}
	b.WriteString(",q=2;")
	b.WriteString(encoded)
	b.WriteString("\x1b\\")
}

func writeKittyPlace(b *bytes.Buffer, kp viewerKittyPlacement) {
	if !kp.virtual {
		b.WriteString(ansi.CursorPosition(kp.vx+1, kp.vy+1))
	}
	b.WriteString("\x1b_Ga=p")
	if kp.imageID > 0 {
		b.WriteString(",i=")
		b.WriteString(strconv.FormatUint(uint64(kp.imageID), 10))
	} else if kp.imageNum > 0 {
		b.WriteString(",I=")
		b.WriteString(strconv.FormatUint(uint64(kp.imageNum), 10))
	}
	writeKittyPlacementParams(b, kp)
	b.WriteString(",q=2\x1b\\")
}

func writeSixelReplay(b *bytes.Buffer, sp viewerSixelPlacement) {
	b.WriteString(ansi.CursorPosition(sp.vx+1, sp.vy+1))
	b.WriteString("\x1bP")
	for i := range sp.sixel.nParam {
		if i > 0 {
			b.WriteByte(';')
		}
		if sp.sixel.params[i] >= 0 {
			b.WriteString(strconv.Itoa(sp.sixel.params[i]))
		}
	}
	b.WriteByte('q')
	b.Write(sp.sixel.data)
	b.WriteString("\x1b\\")
}
