package service

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"io"
)

// Decode one bounded raster at a time on the owning host. Use a SectionReader
// so any fallback leaves the original file at offset zero. Animated images,
// SVGs and photos with orientation metadata are left to the browser.
var thumbnailSlot = make(chan struct{}, 1)

func mediaThumbnail(ctx context.Context, file io.ReaderAt, size int64, mime string) []byte {
	const edge = 640
	if size < 192<<10 || size > 16<<20 || (mime != "image/png" && mime != "image/jpeg") {
		return nil
	}
	select {
	case thumbnailSlot <- struct{}{}:
		defer func() { <-thumbnailSlot }()
	case <-ctx.Done():
		return nil
	}
	data, err := io.ReadAll(io.NewSectionReader(file, 0, size))
	if err != nil || bytes.Contains(data, []byte("Exif\x00\x00")) || bytes.Contains(data, []byte("acTL")) || bytes.Contains(data, []byte("eXIf")) {
		return nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	w, h := cfg.Width, cfg.Height
	if err != nil || w <= 0 || h <= 0 || max(w, h) <= edge || max(w, h) > 32768 || w > (12<<20)/h || ctx.Err() != nil {
		return nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil || ctx.Err() != nil {
		return nil
	}
	tw, th := max(1, w*edge/max(w, h)), max(1, h*edge/max(w, h))
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	for y := range th {
		for x := range tw {
			dst.Set(x, y, src.At((2*x+1)*w/(2*tw), (2*y+1)*h/(2*th)))
		}
	}
	var out bytes.Buffer
	// Generated photographs are often PNGs. Keep transparency when needed,
	// but don't transfer hundreds of KiB of lossless pixels for a preview.
	if mime == "image/jpeg" || dst.Opaque() {
		err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 84})
	} else {
		encoder := png.Encoder{CompressionLevel: png.BestSpeed}
		err = encoder.Encode(&out, dst)
	}
	if err != nil || int64(out.Len()) >= size {
		return nil
	}
	return out.Bytes()
}
