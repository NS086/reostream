package fmp4

import (
	"bytes"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
)

// Parameter sets of a 1920x1080 H.265 stream, from mediacommon's tests.
var (
	hevcVPS = []byte{0x40, 0x01, 0x0c, 0x01, 0xff, 0xff, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0xb0, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x7b, 0x18, 0xb0, 0x24}
	hevcSPS = []byte{0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0xb0, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03,
		0x00, 0x7b, 0xa0, 0x07, 0x82, 0x00, 0x88, 0x7d, 0xb6, 0x71, 0x8b, 0x92, 0x44, 0x80, 0x53, 0x88,
		0x88, 0x92, 0xcf, 0x24, 0xa6, 0x92, 0x72, 0xc9, 0x12, 0x49, 0x22, 0xdc, 0x91, 0xaa, 0x48, 0xfc,
		0xa2, 0x23, 0xff, 0x00, 0x01, 0x00, 0x01, 0x6a, 0x02, 0x02, 0x02, 0x01}
	hevcPPS = []byte{0x44, 0x01, 0xc0, 0x25, 0x2f, 0x05, 0x32, 0x40}
)

// An H.265 init segment reads back, through mp4read, as
// an H.265 track with the same parameter sets.
func TestInitHEVC(t *testing.T) {
	var sps h265.SPS
	if err := sps.Unmarshal(hevcSPS); err != nil {
		t.Fatal(err)
	}
	b, err := Init(Video{VPS: hevcVPS, SPS: hevcSPS, PPS: hevcPPS, Width: sps.Width(), Height: sps.Height()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	idr := []byte{0, 0, 0, 3, 0x26, 0x01, 0xaf} // one IDR_W_RADL NAL unit
	frag, err := Fragment(1, Run{Samples: []Sample{{Data: idr, Dur: 3000, Key: true}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := writeFile(t, b, PRFT(1, 0), frag)
	if tr.Codec != "H265" || len(tr.Params) != 3 {
		t.Fatalf("codec %s with %d parameter sets", tr.Codec, len(tr.Params))
	}
	if !bytes.Equal(tr.Params[0], hevcVPS) || !bytes.Equal(tr.Params[1], hevcSPS) || !bytes.Equal(tr.Params[2], hevcPPS) {
		t.Fatal("parameter sets differ")
	}
	if len(tr.Samples) != 1 {
		t.Fatalf("%d samples", len(tr.Samples))
	}
	if !bytes.Contains(b, []byte("hvcC")) {
		t.Fatal("no hvcC, or the wrong timescale")
	}
	// hvcC's profile (Main 10), level (4.1), 10 bit depths and 4 byte
	// lengths come from the SPS, past its emulation prevention bytes.
	i := bytes.Index(b, []byte("hvcC")) + 4
	if b[i] != 1 || b[i+1] != 0x02 || b[i+12] != 0x7b || b[i+17] != 0xfa || b[i+21]&3 != 3 {
		t.Fatalf("hvcC header % x", b[i:i+23])
	}
}

func TestPRFT(t *testing.T) {
	b := PRFT(0x0102030405060708, 90000)
	if string(b[4:8]) != "prft" || len(b) != 32 || b[8] != 1 || b[9]|b[10]|b[11] != 0 {
		t.Fatalf("% x", b)
	}
}
