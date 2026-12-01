package session

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math"
)

// Image is a raw 32 bit BGRA image as produced by the Windows screen capture
// (a top-down device independent bitmap). Every pixel is stored as B, G, R, A.
type Image struct {
	Width  int
	Height int
	Stride int
	BGRA   []byte
}

// Bitmap is a decoded frame handed to the viewer UI.
type Bitmap struct {
	Width  int
	Height int
	BGRA   []byte
}

// encoder converts BGRA frames to JPEG. Buffers are reused between frames of
// the same size, which matters a lot on the kind of hardware this tool targets.
type encoder struct {
	w, h  int
	ycbcr *image.YCbCr
	buf   bytes.Buffer
}

// encode converts img to a JPEG of the requested quality. The returned slice
// is only valid until the next call.
func (e *encoder) encode(img *Image, quality int) ([]byte, error) {
	if img.Width <= 0 || img.Height <= 0 || len(img.BGRA) < img.Width*img.Height*4 {
		return nil, ErrProtocol
	}
	if quality < 1 {
		quality = 1
	} else if quality > 95 {
		quality = 95
	}

	if e.ycbcr == nil || e.w != img.Width || e.h != img.Height {
		e.w, e.h = img.Width, img.Height
		e.ycbcr = image.NewYCbCr(image.Rect(0, 0, e.w, e.h), image.YCbCrSubsampleRatio420)
	}
	ycbcr := e.ycbcr
	w, h := img.Width, img.Height
	stride := img.Stride
	if stride <= 0 {
		stride = w * 4
	}

	// Luma plane, full resolution.
	for y := 0; y < h; y++ {
		row := img.BGRA[y*stride:]
		yi := y * ycbcr.YStride
		for x := 0; x < w; x++ {
			p := row[x*4:]
			r, g, b := int(p[2]), int(p[1]), int(p[0])
			yy := (19595*r + 38470*g + 7471*b + 1<<15) >> 16
			if yy < 0 {
				yy = 0
			} else if yy > 255 {
				yy = 255
			}
			ycbcr.Y[yi+x] = uint8(yy)
		}
	}

	// Chroma planes, half resolution, averaged over each 2x2 block.
	for y := 0; y < h; y += 2 {
		ci := (y / 2) * ycbcr.CStride
		for x := 0; x < w; x += 2 {
			var r, g, b, n int
			for dy := 0; dy < 2 && y+dy < h; dy++ {
				row := img.BGRA[(y+dy)*stride:]
				for dx := 0; dx < 2 && x+dx < w; dx++ {
					p := row[(x+dx)*4:]
					b += int(p[0])
					g += int(p[1])
					r += int(p[2])
					n++
				}
			}
			_, cb, cr := color.RGBToYCbCr(uint8(r/n), uint8(g/n), uint8(b/n))
			ycbcr.Cb[ci+x/2] = cb
			ycbcr.Cr[ci+x/2] = cr
		}
	}

	e.buf.Reset()
	if err := jpeg.Encode(&e.buf, ycbcr, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return e.buf.Bytes(), nil
}

// decoder turns JPEG frames back into BGRA bitmaps for painting. The
// destination buffer is reused, so the caller has to copy it if it wants to
// keep the pixels around.
type decoder struct {
	buf *Bitmap
}

func (d *decoder) decode(data []byte) (*Bitmap, error) {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, ErrProtocol
	}
	if d.buf == nil || d.buf.Width != w || d.buf.Height != h {
		d.buf = &Bitmap{Width: w, Height: h, BGRA: make([]byte, w*h*4)}
	}
	dst := d.buf.BGRA

	switch m := img.(type) {
	case *image.YCbCr:
		if b.Min.X == 0 && b.Min.Y == 0 {
			ycbcrToBGRA(m, dst)
		} else {
			genericToBGRA(img, dst)
		}
	case *image.Gray:
		for y := 0; y < h; y++ {
			row := m.Pix[y*m.Stride:]
			out := dst[y*w*4:]
			for x := 0; x < w; x++ {
				v := row[x]
				out[x*4+0] = v
				out[x*4+1] = v
				out[x*4+2] = v
				out[x*4+3] = 255
			}
		}
	default:
		genericToBGRA(img, dst)
	}

	return d.buf, nil
}

func clamp8(v int) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

// ycbcrToBGRA converts a JPEG decoder output to the BGRA layout GDI expects.
// The integer coefficients are the standard BT.601 full range ones.
func ycbcrToBGRA(m *image.YCbCr, dst []byte) {
	w, h := m.Rect.Dx(), m.Rect.Dy()
	switch m.SubsampleRatio {
	case image.YCbCrSubsampleRatio420:
		for y := 0; y < h; y++ {
			yrow := m.Y[y*m.YStride:]
			out := dst[y*w*4:]
			crow := (y / 2) * m.CStride
			for x := 0; x < w; x++ {
				ci := crow + x/2
				yccToPixel(int(yrow[x]), int(m.Cb[ci])-128, int(m.Cr[ci])-128, out[x*4:])
			}
		}
	case image.YCbCrSubsampleRatio444:
		for y := 0; y < h; y++ {
			yrow := m.Y[y*m.YStride:]
			out := dst[y*w*4:]
			crow := y * m.CStride
			for x := 0; x < w; x++ {
				ci := crow + x
				yccToPixel(int(yrow[x]), int(m.Cb[ci])-128, int(m.Cr[ci])-128, out[x*4:])
			}
		}
	default:
		for y := 0; y < h; y++ {
			out := dst[y*w*4:]
			for x := 0; x < w; x++ {
				c := m.At(x+m.Rect.Min.X, y+m.Rect.Min.Y).(color.YCbCr)
				yccToPixel(int(c.Y), int(c.Cb)-128, int(c.Cr)-128, out[x*4:])
			}
		}
	}
}

func yccToPixel(y, cb, cr int, p []byte) {
	r := y + ((91881 * cr) >> 16)
	g := y - ((22554 * cb) >> 16) - ((46802 * cr) >> 16)
	b := y + ((116130 * cb) >> 16)
	p[0] = clamp8(b)
	p[1] = clamp8(g)
	p[2] = clamp8(r)
	p[3] = 255
}

func genericToBGRA(img image.Image, dst []byte) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	for y := 0; y < h; y++ {
		out := dst[y*w*4:]
		for x := 0; x < w; x++ {
			r, g, bb, a := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			out[x*4+0] = uint8(bb >> 8)
			out[x*4+1] = uint8(g >> 8)
			out[x*4+2] = uint8(r >> 8)
			out[x*4+3] = uint8(a >> 8)
		}
	}
}

// scaledSize shrinks a source size so its width does not exceed maxWidth.
// A maxWidth of zero (or less) means "keep the native size".
func scaledSize(w, h, maxWidth int) (int, int) {
	if maxWidth <= 0 || w <= maxWidth {
		return w, h
	}
	nw := maxWidth
	nh := int(math.Round(float64(h) * float64(maxWidth) / float64(w)))
	if nh < 1 {
		nh = 1
	}
	return nw, nh
}

// tileEdge is the size of one diff tile. 64x64 keeps the per-tile JPEG
// overhead low while still limiting the amount of re-encoded pixels when only
// a small part of the desktop changes (typing, cursor movement, a clock).
const tileEdge = 64

// maxTileSide is the largest rectangle one tile packet may cover. It mirrors
// the limit enforced by decodeFrame so a viewer never receives a tile it
// would reject.
const maxTileSide = 512

type tileRect struct {
	X, Y, W, H int
}

// differ compares consecutive frames and reports which tiles changed. This is
// the same idea used by RustDesk and other remote desktop tools: send only
// dirty regions, which makes native resolution and high JPEG quality cheap for
// typical office work.
type differ struct {
	w, h int
	prev []byte // compact BGRA, stride = w*4
}

func (d *differ) sizeChanged(img *Image) bool {
	return d.prev == nil || d.w != img.Width || d.h != img.Height
}

func (d *differ) reset() {
	d.prev = nil
	d.w, d.h = 0, 0
}

func (d *differ) commitAll(img *Image) {
	need := img.Width * img.Height * 4
	if cap(d.prev) < need {
		d.prev = make([]byte, need)
	}
	d.prev = d.prev[:need]
	d.w, d.h = img.Width, img.Height

	stride := img.Stride
	if stride <= 0 {
		stride = img.Width * 4
	}
	for y := 0; y < img.Height; y++ {
		copy(d.prev[y*img.Width*4:(y+1)*img.Width*4], img.BGRA[y*stride:y*stride+img.Width*4])
	}
}

// changedTiles returns the dirty tiles of img. The caller must have checked
// sizeChanged before; with a matching size the previous frame buffer exists.
func (d *differ) changedTiles(img *Image) []tileRect {
	stride := img.Stride
	if stride <= 0 {
		stride = img.Width * 4
	}
	prevStride := img.Width * 4

	var out []tileRect
	for y := 0; y < img.Height; y += tileEdge {
		th := tileEdge
		if y+th > img.Height {
			th = img.Height - y
		}
		for x := 0; x < img.Width; x += tileEdge {
			tw := tileEdge
			if x+tw > img.Width {
				tw = img.Width - x
			}
			if !tileEqual(img.BGRA, stride, d.prev, prevStride, x, y, tw, th) {
				out = append(out, tileRect{X: x, Y: y, W: tw, H: th})
			}
		}
	}
	return out
}

// aggregateRects merges adjacent dirty tiles (in the 64x64 grid) into larger
// rectangles. This collapses dozens of tiny per-tile JPEG packets (each with
// its own 12-byte header plus JPEG overhead) into a few bigger ones, which is a
// large win for interaction-heavy workloads.
func aggregateRects(tiles []tileRect, imgW, imgH int) []tileRect {
	if len(tiles) <= 1 {
		return tiles
	}
	cols := (imgW + tileEdge - 1) / tileEdge
	rows := (imgH + tileEdge - 1) / tileEdge
	if cols <= 0 || rows <= 0 {
		return tiles
	}
	grid := make([]bool, cols*rows)
	for _, t := range tiles {
		c0 := t.X / tileEdge
		r0 := t.Y / tileEdge
		if c0 < 0 {
			c0 = 0
		}
		if r0 < 0 {
			r0 = 0
		}
		if c0 >= cols {
			c0 = cols - 1
		}
		if r0 >= rows {
			r0 = rows - 1
		}
		grid[r0*cols+c0] = true
	}
	return mergeGrid(grid, cols, rows, imgW, imgH)
}

// dirtyToTiles turns arbitrary dirty rectangles reported by a capture backend
// (DXGI Desktop Duplication) into merged, tile-aligned rectangles. Whole tiles
// are marked so the encoder never has to cut a rectangle in the middle.
func dirtyToTiles(dirty []DirtyRect, imgW, imgH int) []tileRect {
	if len(dirty) == 0 || imgW <= 0 || imgH <= 0 {
		return nil
	}
	cols := (imgW + tileEdge - 1) / tileEdge
	rows := (imgH + tileEdge - 1) / tileEdge
	if cols <= 0 || rows <= 0 {
		return nil
	}
	grid := make([]bool, cols*rows)
	for _, d := range dirty {
		x0, y0 := d.X, d.Y
		x1, y1 := d.X+d.W, d.Y+d.H
		if x0 < 0 {
			x0 = 0
		}
		if y0 < 0 {
			y0 = 0
		}
		if x1 > imgW {
			x1 = imgW
		}
		if y1 > imgH {
			y1 = imgH
		}
		if x1 <= x0 || y1 <= y0 {
			continue
		}
		c0 := x0 / tileEdge
		c1 := (x1 - 1) / tileEdge
		r0 := y0 / tileEdge
		r1 := (y1 - 1) / tileEdge
		if c1 >= cols {
			c1 = cols - 1
		}
		if r1 >= rows {
			r1 = rows - 1
		}
		for r := r0; r <= r1; r++ {
			for c := c0; c <= c1; c++ {
				grid[r*cols+c] = true
			}
		}
	}
	return mergeGrid(grid, cols, rows, imgW, imgH)
}

// mergeGrid greedily merges the marked cells of a tile grid into rectangles and
// splits any rectangle that would exceed the protocol tile limit.
func mergeGrid(grid []bool, cols, rows, imgW, imgH int) []tileRect {
	var out []tileRect
	r := 0
	for r < rows {
		c := 0
		for c < cols {
			if !grid[r*cols+c] {
				c++
				continue
			}
			width := 1
			for c+width < cols && grid[r*cols+c+width] {
				width++
			}
			height := 1
			for r+height < rows {
				full := true
				for cc := c; cc < c+width; cc++ {
					if !grid[(r+height)*cols+cc] {
						full = false
						break
					}
				}
				if !full {
					break
				}
				height++
			}
			x := c * tileEdge
			y := r * tileEdge
			w := width * tileEdge
			h := height * tileEdge
			if x+w > imgW {
				w = imgW - x
			}
			if y+h > imgH {
				h = imgH - y
			}
			for oy := 0; oy < h; oy += maxTileSide {
				bh := h - oy
				if bh > maxTileSide {
					bh = maxTileSide
				}
				for ox := 0; ox < w; ox += maxTileSide {
					bw := w - ox
					if bw > maxTileSide {
						bw = maxTileSide
					}
					out = append(out, tileRect{X: x + ox, Y: y + oy, W: bw, H: bh})
				}
			}
			for rr := r; rr < r+height; rr++ {
				for cc := c; cc < c+width; cc++ {
					grid[rr*cols+cc] = false
				}
			}
			c += width
		}
		r++
	}
	return out
}

func (d *differ) commit(img *Image, rects []tileRect) {
	stride := img.Stride
	if stride <= 0 {
		stride = img.Width * 4
	}
	prevStride := img.Width * 4
	for _, r := range rects {
		for row := 0; row < r.H; row++ {
			src := (r.Y+row)*stride + r.X*4
			dst := (r.Y+row)*prevStride + r.X*4
			copy(d.prev[dst:dst+r.W*4], img.BGRA[src:src+r.W*4])
		}
	}
}

func tileEqual(cur []byte, curStride int, prev []byte, prevStride, x, y, w, h int) bool {
	for row := 0; row < h; row++ {
		co := (y+row)*curStride + x*4
		po := (y+row)*prevStride + x*4
		if !bytes.Equal(cur[co:co+w*4], prev[po:po+w*4]) {
			return false
		}
	}
	return true
}

// tileEncoder crops tiles out of a frame and encodes them as JPEG. Tiles are
// always encoded at the full tile size (edge tiles are zero padded) so the
// YCbCr scratch buffers can be reused indefinitely.
type tileEncoder struct {
	enc encoder
	buf []byte
	img Image
}

func (t *tileEncoder) encode(src *Image, r tileRect, quality int) ([]byte, error) {
	if r.W <= 0 || r.H <= 0 || r.W > maxTileSide || r.H > maxTileSide {
		return nil, ErrProtocol
	}
	w, h := r.W, r.H
	size := w * h * 4
	if cap(t.buf) < size {
		t.buf = make([]byte, size)
	}
	t.buf = t.buf[:size]

	stride := src.Stride
	if stride <= 0 {
		stride = src.Width * 4
	}
	for row := 0; row < h; row++ {
		srcOff := (r.Y+row)*stride + r.X*4
		dstOff := row * w * 4
		copy(t.buf[dstOff:dstOff+w*4], src.BGRA[srcOff:srcOff+w*4])
	}

	t.img = Image{
		Width:  w,
		Height: h,
		Stride: w * 4,
		BGRA:   t.buf,
	}
	return t.enc.encode(&t.img, quality)
}
