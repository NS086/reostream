package homekit

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	for i := range img.Y {
		img.Y[i] = byte(i)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A full sensor still is shrunk to the asked width, keeping its shape; one
// already near the asked size goes as it is.
func TestStillsAreFittedToTheAskedSize(t *testing.T) {
	big := testJPEG(t, 3840, 2160)
	out := fitJPEG(big, 640, 360)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Width != 640 || cfg.Height != 360 {
		t.Fatalf("fitted to %dx%d (%v)", cfg.Width, cfg.Height, err)
	}
	if len(out) >= len(big) {
		t.Errorf("fitted still %d bytes, the original %d", len(out), len(big))
	}
	small := testJPEG(t, 640, 360)
	if got := fitJPEG(small, 640, 360); !bytes.Equal(got, small) {
		t.Error("a still at the asked size was re-encoded")
	}
	if got := fitJPEG([]byte("not a jpeg"), 640, 360); string(got) != "not a jpeg" {
		t.Error("an undecodable still was changed")
	}
}

func TestShrinkAveragesTheArea(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 4, 2))
	for x := range 4 {
		for y := range 2 {
			c := uint8(0)
			if x%2 == 1 {
				c = 200
			}
			src.Set(x, y, color.RGBA{c, c, c, 255})
		}
	}
	if got := shrink(src, 2, 1).RGBAAt(0, 0).R; got < 90 || got > 110 {
		t.Errorf("averaged red %d, want about 100", got)
	}
}
