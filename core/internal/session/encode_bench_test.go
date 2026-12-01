package session

import (
	"math/rand"
	"testing"
)

func benchImage(w, h int) *Image {
	buf := make([]byte, w*h*4)
	r := rand.New(rand.NewSource(1))
	for i := range buf {
		buf[i] = byte(r.Intn(256))
	}
	return &Image{Width: w, Height: h, Stride: w * 4, BGRA: buf}
}

// benchRects builds n non-overlapping 128x128 rectangles, similar to what a
// large dialog or menu opening produces.
func benchRects(n int) []tileRect {
	const edge = 128
	cols := 1920 / edge
	rects := make([]tileRect, 0, n)
	for i := 0; i < n; i++ {
		c := i % cols
		r := i / cols
		rects = append(rects, tileRect{X: c * edge, Y: r * edge, W: edge, H: edge})
	}
	return rects
}

func BenchmarkEncodeTilesSerial(b *testing.B) {
	img := benchImage(1920, 1080)
	rects := benchRects(60)
	enc := &tileEncoder{}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, r := range rects {
			if _, err := enc.encode(img, r, 95); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkEncodeTilesParallel(b *testing.B) {
	img := benchImage(1920, 1080)
	rects := benchRects(60)
	hs := &hostSession{}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tiles, sent := hs.encodeTiles(img, rects, 95)
		if len(tiles) != len(sent) {
			b.Fatal("mismatch")
		}
	}
}
func BenchmarkDecodeTiles(b *testing.B) {
	img := benchImage(1920, 1080)
	rects := benchRects(60)
	enc := &tileEncoder{}
	tiles := make([]Tile, 0, len(rects))
	for _, r := range rects {
		data, err := enc.encode(img, r, 95)
		if err != nil {
			b.Fatal(err)
		}
		tiles = append(tiles, Tile{X: r.X, Y: r.Y, W: r.W, H: r.H, JPEG: append([]byte(nil), data...)})
	}
	c := &Client{frame: &Bitmap{Width: 1920, Height: 1080, BGRA: make([]byte, 1920*1080*4)}}
	f := Frame{Width: 1920, Height: 1080, Tiles: tiles}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := c.applyFrame(f); err != nil {
			b.Fatal(err)
		}
	}
}
