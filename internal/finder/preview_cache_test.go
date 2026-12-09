package finder

import (
	"fmt"
	"strings"
	"testing"
)

func TestPreviewCacheBoundsHistoryAndBytes(t *testing.T) {
	p := &picker{}
	for i := 0; i < 100; i++ {
		key := previewID{key: fmt.Sprint(i)}
		p.cachePreview(previewResult{previewID: key, lines: []string{"preview"}, rev: previewRevision{file: key.key}})
		if len(p.previewCache) > maxCachedPreviews {
			t.Fatal("browsing grew the preview cache past its bound")
		}
		if p.previewCache[key].lines == nil || p.previewCache[key].rev.file != key.key {
			t.Fatal("newest preview was evicted")
		}
	}
	p.cachePreview(previewResult{previewID: previewID{key: "large"}, lines: []string{strings.Repeat("x", maxPreviewCacheBytes+1)}})
	if len(p.previewCache) != 1 || p.previewCache[previewID{key: "large"}].lines == nil {
		t.Fatal("oversized preview did not evict the other bodies and revisions")
	}
	p.cachePreview(previewResult{previewID: previewID{key: "small"}, lines: []string{"next"}})
	if len(p.previewCache) != 1 || p.previewCache[previewID{key: "small"}].lines == nil {
		t.Fatal("oversized previous preview was retained")
	}
}
