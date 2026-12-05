package fmp4

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/VoltTech21/reostream/internal/mp4read"
)

var (
	testSPS = []byte{0x67, 0x42, 0xc0, 0x1f, 0xda, 0x01, 0x40, 0x16, 0xe8}
	testPPS = []byte{0x68, 0xce, 0x3c, 0x80}
)

func nal(payload ...byte) []byte {
	return append([]byte{0, 0, 0, byte(len(payload))}, payload...)
}

// writeFile joins init and fragments and opens the result with mp4read, the
// reader reostream already trusts for the cameras' own fragmented files.
func writeFile(t *testing.T, parts ...[]byte) *mp4read.Track {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.mp4")
	if err := os.WriteFile(path, bytes.Join(parts, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	tr, err := mp4read.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	return tr
}

func TestInitAndFragmentsRoundTrip(t *testing.T) {
	aud := &Audio{Config: []byte{0x14, 0x08}, SampleRate: 16000, Channels: 1} // AAC-LC, 16 kHz, mono
	init, err := Init(Video{SPS: testSPS, PPS: testPPS, Width: 1280, Height: 720}, aud)
	if err != nil {
		t.Fatal(err)
	}
	v1 := Run{BaseTime: 0, Samples: []Sample{
		{Data: nal(0x65, 1, 2, 3), Dur: 3000, Key: true},
		{Data: nal(0x41, 4, 5), Dur: 3000},
	}}
	a1 := &Run{BaseTime: 0, Samples: []Sample{{Data: []byte{9, 9, 9}, Dur: 1024}, {Data: []byte{8, 8}, Dur: 1024}}}
	f1, err := Fragment(1, v1, a1)
	if err != nil {
		t.Fatal(err)
	}
	v2 := Run{BaseTime: 6000, Samples: []Sample{{Data: nal(0x65, 7), Dur: 3000, Key: true}}}
	a2 := &Run{BaseTime: 2048, Samples: []Sample{{Data: []byte{7}, Dur: 1024}}}
	f2, err := Fragment(2, v2, a2)
	if err != nil {
		t.Fatal(err)
	}

	tr := writeFile(t, init, f1, f2)
	if tr.Codec != "H264" || tr.Timescale != VideoTimescale {
		t.Fatalf("track is %s at %d", tr.Codec, tr.Timescale)
	}
	if len(tr.Samples) != 3 {
		t.Fatalf("%d video samples, want 3", len(tr.Samples))
	}
	for i, key := range []bool{true, false, true} {
		if tr.Samples[i].Key != key {
			t.Errorf("sample %d key = %v", i, tr.Samples[i].Key)
		}
	}
	if tr.Samples[0].Dur != 3000 {
		t.Errorf("duration %d", tr.Samples[0].Dur)
	}
	got, err := tr.AnnexB(1)
	if err != nil {
		t.Fatal(err)
	}
	if want := []byte{0, 0, 0, 1, 0x41, 4, 5}; !bytes.Equal(got, want) {
		t.Errorf("sample 1 = %x, want %x", got, want)
	}
	key, _ := tr.AnnexB(2)
	if !bytes.Contains(key, append([]byte{0, 0, 0, 1}, testSPS...)) || !bytes.Contains(key, append([]byte{0, 0, 0, 1}, testPPS...)) {
		t.Errorf("a keyframe lacks its parameter sets: %x", key)
	}
	if tr.Audio == nil || len(tr.Audio.Samples) != 3 {
		t.Fatalf("audio: %+v", tr.Audio)
	}
	if tr.Audio.Rate != 16000 || tr.Audio.Object != 2 || tr.Audio.Channels != 1 {
		t.Errorf("audio is object %d, %d Hz, %d channels", tr.Audio.Object, tr.Audio.Rate, tr.Audio.Channels)
	}
	adts, _ := tr.Audio.ADTS(2)
	if !bytes.HasSuffix(adts, []byte{7}) {
		t.Errorf("audio sample 2 = %x", adts)
	}
}

func TestInitWithoutSound(t *testing.T) {
	init, err := Init(Video{SPS: testSPS, PPS: testPPS, Width: 640, Height: 360}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Fragment(1, Run{Samples: []Sample{{Data: nal(0x65, 1), Dur: 6000, Key: true}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := writeFile(t, init, f)
	if len(tr.Samples) != 1 || tr.Audio != nil {
		t.Fatalf("%d samples, audio %v", len(tr.Samples), tr.Audio)
	}
}

func TestFragmentMustStartOnAKeyframe(t *testing.T) {
	if _, err := Fragment(1, Run{Samples: []Sample{{Data: nal(0x41), Dur: 1}}}, nil); err == nil {
		t.Error("a fragment starting on an inter frame was accepted")
	}
	if _, err := Fragment(1, Run{}, nil); err == nil {
		t.Error("an empty fragment was accepted")
	}
}

func TestInitNeedsParameterSets(t *testing.T) {
	if _, err := Init(Video{Width: 1, Height: 1}, nil); err == nil {
		t.Error("no SPS was accepted")
	}
}

// The data offsets point from the moof to the track's bytes, which is the
// part a hub reads strictly.
func TestFragmentDataOffsets(t *testing.T) {
	f, err := Fragment(1, Run{Samples: []Sample{{Data: nal(0x65, 1), Dur: 1, Key: true}}},
		&Run{Samples: []Sample{{Data: []byte{0xaa, 0xbb}, Dur: 1024}}})
	if err != nil {
		t.Fatal(err)
	}
	moofLen := int(f[0])<<24 | int(f[1])<<16 | int(f[2])<<8 | int(f[3])
	if string(f[4:8]) != "moof" || string(f[moofLen+4:moofLen+8]) != "mdat" {
		t.Fatalf("not moof then mdat: %q %q", f[4:8], f[moofLen+4:moofLen+8])
	}
	if !bytes.HasSuffix(f, []byte{0xaa, 0xbb}) {
		t.Errorf("audio bytes are not last in the mdat")
	}
	// The first trun's data offset is the first byte after the mdat header.
	i := bytes.Index(f, []byte("trun"))
	off := int(f[i+12])<<24 | int(f[i+13])<<16 | int(f[i+14])<<8 | int(f[i+15])
	if off != moofLen+8 {
		t.Errorf("video data offset %d, want %d", off, moofLen+8)
	}
}
