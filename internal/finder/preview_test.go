package finder

import (
	"strconv"
	"testing"

	"github.com/agentswitch-org/ax/internal/keys"
)

func newPreviewPicker(n int) *picker {
	p := &picker{km: keys.Build[[]string](nil)}
	lines := make([]string, n)
	for i := range lines {
		lines[i] = "line " + strconv.Itoa(i)
	}
	p.preview = lines
	return p
}

func TestPlacePreviewSticksToBottom(t *testing.T) {
	p := newPreviewPicker(100)
	p.previewStick = true
	p.placePreview()
	if want := p.previewMaxTop(); p.previewTop != want {
		t.Fatalf("stuck previewTop = %d, want bottom %d", p.previewTop, want)
	}
	if p.previewTop == 0 {
		t.Fatal("preview opened at the top; it should open at the newest turn")
	}
}

func TestScrollPreviewDetachAndReattach(t *testing.T) {
	p := newPreviewPicker(100)
	p.previewStick = true
	p.placePreview()
	bottom := p.previewMaxTop()

	p.scrollPreview(-1)
	if p.previewStick {
		t.Fatal("scrolling up should detach the auto-stick")
	}
	if p.previewTop != bottom-1 {
		t.Fatalf("after one line up previewTop = %d, want %d", p.previewTop, bottom-1)
	}

	p.scrollPreview(1)
	if !p.previewStick {
		t.Fatal("scrolling back to the last screen should re-attach the auto-stick")
	}
	if p.previewTop != bottom {
		t.Fatalf("re-attached previewTop = %d, want %d", p.previewTop, bottom)
	}
}

func TestPlacePreviewStreamingRespectsDetach(t *testing.T) {
	p := newPreviewPicker(100)
	p.previewStick = false
	p.previewTop = 0
	p.preview = append(p.preview, make([]string, 20)...)
	p.placePreview()
	if p.previewTop != 0 {
		t.Fatalf("detached view moved on stream: previewTop = %d, want 0", p.previewTop)
	}

	p.previewStick = true
	p.placePreview()
	if want := p.previewMaxTop(); p.previewTop != want {
		t.Fatalf("attached view did not follow stream: previewTop = %d, want %d", p.previewTop, want)
	}
}

func TestPreviewTopBottomActions(t *testing.T) {
	p := newPreviewPicker(100)
	p.previewStick = true
	p.placePreview()

	p.dispatch(keys.PreviewTop)
	if p.previewTop != 0 || p.previewStick {
		t.Fatalf("PreviewTop: previewTop=%d stick=%v, want 0/false", p.previewTop, p.previewStick)
	}

	p.dispatch(keys.PreviewBottom)
	if want := p.previewMaxTop(); p.previewTop != want || !p.previewStick {
		t.Fatalf("PreviewBottom: previewTop=%d stick=%v, want %d/true", p.previewTop, p.previewStick, want)
	}
}
