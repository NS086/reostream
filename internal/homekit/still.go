package homekit

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
)

// fitJPEG shrinks a camera still to the size the Home app asked for. Some
// cameras send their full sensor still whatever stream is asked for (a
// 5.6 MB JPEG from a 4K Duo), and every byte of it crosses HomeKit's
// encrypted connection to a phone that shows a tile. A still already near
// the asked size, or one that will not decode, goes as it is.
func fitJPEG(img []byte, width, height int) []byte {
	if width <= 0 {
		return img
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(img))
	if err != nil || cfg.Width <= width*5/4 {
		return img
	}
	src, err := jpeg.Decode(bytes.NewReader(img))
	if err != nil {
		return img
	}
	w := width
	h := cfg.Height * w / cfg.Width
	if height > 0 && h > height*5/4 {
		h = height
		w = cfg.Width * h / cfg.Height
	}
	dst := shrink(src, max(w, 1), max(h, 1))
	var out bytes.Buffer
	if jpeg.Encode(&out, dst, &jpeg.Options{Quality: 85}) != nil {
		return img
	}
	return out.Bytes()
}

// shrink scales src down to w×h, each output pixel the average of a grid
// of up to 4×4 samples across the source area it covers: smooth enough for
// a tile, and quick on a 16 megapixel still.
func shrink(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	ycc, isYCC := src.(*image.YCbCr)
	for y := range h {
		y0 := b.Min.Y + y*b.Dy()/h
		y1 := max(b.Min.Y+(y+1)*b.Dy()/h, y0+1)
		for x := range w {
			x0 := b.Min.X + x*b.Dx()/w
			x1 := max(b.Min.X+(x+1)*b.Dx()/w, x0+1)
			var r, g, bl, n uint32
			for sy := range 4 {
				py := y0 + (y1-y0)*sy/4
				for sx := range 4 {
					px := x0 + (x1-x0)*sx/4
					var c color.RGBA
					if isYCC {
						yi, ci := ycc.YOffset(px, py), ycc.COffset(px, py)
						c.R, c.G, c.B = color.YCbCrToRGB(ycc.Y[yi], ycc.Cb[ci], ycc.Cr[ci])
					} else {
						cr, cg, cb, _ := src.At(px, py).RGBA()
						c.R, c.G, c.B = uint8(cr>>8), uint8(cg>>8), uint8(cb>>8)
					}
					r, g, bl, n = r+uint32(c.R), g+uint32(c.G), bl+uint32(c.B), n+1
				}
			}
			i := dst.PixOffset(x, y)
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = uint8(r/n), uint8(g/n), uint8(bl/n), 0xff
		}
	}
	return dst
}
