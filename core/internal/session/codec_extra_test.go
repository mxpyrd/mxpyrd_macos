package session

import "testing"

// patternImage builds a BGRA frame where the rectangle [rx0,rx1)x[ry0,ry1) is
// red and everything else is a dark grey.
func patternImage(w, h, rx0, ry0, rx1, ry1 int) *Image {
	b := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := (y*w + x) * 4
			if x >= rx0 && x < rx1 && y >= ry0 && y < ry1 {
				b[i+0], b[i+1], b[i+2] = 0, 0, 255
			} else {
				b[i+0], b[i+1], b[i+2] = 30, 20, 10
			}
			b[i+3] = 255
		}
	}
	return &Image{Width: w, Height: h, Stride: w * 4, BGRA: b}
}

// A merged dirty rectangle larger than one 64x64 tile must be encoded as a
// single packet with the right dimensions. Regression test: the encoder used a
// fixed 64x64 scratch buffer, so every aggregated rectangle produced garbage.
func TestTileEncoderEncodesMergedRect(t *testing.T) {
	img := patternImage(300, 200, 100, 64, 228, 128)

	var enc tileEncoder
	data, err := enc.encode(img, tileRect{X: 100, Y: 64, W: 128, H: 64}, 95)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	var dec decoder
	bmp, err := dec.decode(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if bmp.Width != 128 || bmp.Height != 64 {
		t.Fatalf("decoded size = %dx%d, want 128x64", bmp.Width, bmp.Height)
	}

	centre := bmp.BGRA[(32*bmp.Width+64)*4:]
	if centre[2] < 200 || centre[1] > 60 || centre[0] > 60 {
		t.Fatalf("centre pixel = %v, want red", []byte{centre[0], centre[1], centre[2]})
	}
}

func TestTileEncoderRejectsOversizedRect(t *testing.T) {
	img := patternImage(1024, 1024, 0, 0, 1, 1)

	var enc tileEncoder
	if _, err := enc.encode(img, tileRect{X: 0, Y: 0, W: maxTileSide + 1, H: 8}, 80); err == nil {
		t.Fatal("expected an error for an oversized tile")
	}
}

// Merging must never emit a rectangle the viewer would reject, and it must not
// lose any pixel.
func TestMergeGridSplitsOversizedRects(t *testing.T) {
	const cols, rows = 40, 20 // 2560x1280 of fully dirty tiles
	grid := make([]bool, cols*rows)
	for i := range grid {
		grid[i] = true
	}

	rects := mergeGrid(grid, cols, rows, cols*tileEdge, rows*tileEdge)
	if len(rects) == 0 {
		t.Fatal("no rects produced")
	}

	covered := 0
	for _, r := range rects {
		if r.W > maxTileSide || r.H > maxTileSide {
			t.Fatalf("rect %+v exceeds the %d px tile limit", r, maxTileSide)
		}
		covered += r.W * r.H
	}
	if want := cols * tileEdge * rows * tileEdge; covered != want {
		t.Fatalf("covered %d pixels, want %d", covered, want)
	}
}

// Native dirty rectangles (DXGI) must be expanded to whole tiles so the encoder
// can crop them without cutting pixels.
func TestDirtyToTilesCoversDirtyArea(t *testing.T) {
	rects := dirtyToTiles([]DirtyRect{{X: 70, Y: 130, W: 10, H: 10}}, 640, 480)
	if len(rects) != 1 {
		t.Fatalf("got %d rects, want 1", len(rects))
	}
	r := rects[0]
	if r.X > 70 || r.Y > 130 || r.X+r.W < 80 || r.Y+r.H < 140 {
		t.Fatalf("rect %+v does not cover the dirty area", r)
	}
}

func TestDirtyToTilesClampsToFrame(t *testing.T) {
	rects := dirtyToTiles([]DirtyRect{{X: -10, Y: -10, W: 100, H: 100}}, 64, 64)
	if len(rects) != 1 {
		t.Fatalf("got %d rects, want 1", len(rects))
	}
	r := rects[0]
	if r.X != 0 || r.Y != 0 || r.W != 64 || r.H != 64 {
		t.Fatalf("rect %+v, want the whole 64x64 frame", r)
	}
}
