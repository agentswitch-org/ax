package app

import (
	"bytes"
	_ "embed"
)

// Keep installed extensions standalone, including on an atomic refresh.
// Source imports also let Node exercise the same modules directly.
//
//go:embed agentfeed.ts
var feedSource []byte

//go:embed media_stage.ts
var mediaStageSource []byte

var (
	feedImportMarker       = []byte("import { nativeFeed } from '../agentfeed.ts'")
	mediaStageImportMarker = []byte("import { mediaStage } from '../media_stage.ts'")
)

func splitTSImports(src []byte) (imports, body []byte) {
	if i := bytes.Index(src, []byte("\n\n")); i >= 0 {
		return src[:i], src[i+2:]
	}
	return nil, src
}

func withFeed(extension []byte) []byte {
	return bytes.Replace(extension, feedImportMarker, feedSource, 1)
}

func withRouteHelpers(extension []byte) []byte {
	feedImports, feedBody := splitTSImports(feedSource)
	mediaImports, mediaBody := splitTSImports(mediaStageSource)
	out := bytes.Replace(extension, feedImportMarker, bytes.Join([][]byte{feedImports, mediaImports}, []byte("\n")), 1)
	return bytes.Replace(out, mediaStageImportMarker, bytes.Join([][]byte{feedBody, mediaBody}, []byte("\n\n")), 1)
}
