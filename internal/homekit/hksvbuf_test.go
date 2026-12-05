package homekit

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/VoltTech21/reostream/internal/frames"
	"github.com/VoltTech21/reostream/internal/mp4read"
)

// A 1280x720 baseline SPS and a PPS.
var (
	bufSPS = []byte{0x67, 0x42, 0xc0, 0x1f, 0xda, 0x01, 0x40, 0x16, 0xe8, 0x06, 0xd0, 0xa1, 0x35}
	bufPPS = []byte{0x68, 0xce, 0x06, 0xe2}
)

func annexB(nalus ...[]byte) []byte {
	var b []byte
	for _, n := range nalus {
		b = append(b, 0, 0, 0, 1)
		b = append(b, n...)
	}
	return b
}

// adts wraps a raw AAC payload in a 16 kHz mono AAC-LC ADTS header.
func adts(raw []byte) []byte {
	n := len(raw) + 7
	return append([]byte{0xff, 0xf1, 1<<6 | 8<<2, 1<<6 | byte(n>>11), byte(n >> 3), byte(n&7)<<5 | 0x1f, 0xfc}, raw...)
}

// feedClip plays secs seconds of 25 fps video with a keyframe every gopLen
// frames, and a 16 kHz AAC frame every 64 ms, starting the camera clock at
// start (so it can be made to wrap). Sound is stamped on the camera clock;
// feedCameraClip leaves it unstamped, as a real camera does.
func feedClip(p *prebuffer, secs float64, gopLen int, start uint32) {
	feedClipSound(p, secs, gopLen, start, true)
}

func feedCameraClip(p *prebuffer, secs float64, gopLen int, start uint32) {
	feedClipSound(p, secs, gopLen, start, false)
}

func feedClipSound(p *prebuffer, secs float64, gopLen int, start uint32, stamped bool) {
	const frame = 40000 // µs
	var at uint32 = start
	nextAudio := int64(0)
	for i := 0; float64(i)*frame/1e6 < secs; i++ {
		t := int64(i) * frame
		for nextAudio <= t {
			var micros uint32
			if stamped {
				micros = start + uint32(nextAudio)
			}
			p.add(frames.Record{Kind: frames.KindAAC, Codec: frames.CodecAAC, Micros: micros, Payload: adts([]byte{0x21, byte(i)})})
			nextAudio += 64000
		}
		at = start + uint32(t)
		if i%gopLen == 0 {
			p.add(frames.Record{Kind: frames.KindKey, Codec: frames.CodecH264, Micros: at, Payload: annexB([]byte{0x09, 0xf0}, bufSPS, bufPPS, []byte{0x65, byte(i)})})
		} else {
			p.add(frames.Record{Kind: frames.KindInter, Codec: frames.CodecH264, Micros: at, Payload: annexB([]byte{0x41, byte(i)})})
		}
	}
}

func TestPrebufferKeepsWholeGOPsCoveringTheWindow(t *testing.T) {
	p := newPrebuffer(4 * time.Second)
	feedClip(p, 20, 50, 0) // 2 s GOPs
	info, past, _, cancel, ok := p.subscribe(4 * time.Second)
	defer cancel()
	if !ok {
		t.Fatal("nothing buffered")
	}
	if info.width != 1280 || info.height != 720 || !bytes.Equal(info.sps, bufSPS) || !bytes.Equal(info.pps, bufPPS) {
		t.Errorf("track info %+v", info)
	}
	if info.rate != 16000 || info.chans != 1 || !bytes.Equal(info.asc, []byte{0x14, 0x08}) {
		t.Errorf("audio %d Hz %d ch asc %x", info.rate, info.chans, info.asc)
	}
	span := past[len(past)-1].end - past[0].start
	if span < 4_000_000 || span > 6_000_000 {
		t.Errorf("prebuffer spans %d µs, want 4 to 6 s", span)
	}
	for _, g := range past {
		if !g.video[0].key {
			t.Error("a GOP does not start on a keyframe")
		}
		for _, f := range g.video[1:] {
			if f.key {
				t.Error("a keyframe inside a GOP")
			}
		}
		if len(g.video) != 50 {
			t.Errorf("GOP of %d frames", len(g.video))
		}
	}
	// What was kept is bounded: at most keep plus one GOP.
	if n := len(p.gops); n > 3 {
		t.Errorf("%d GOPs kept for a 4 s window of 2 s GOPs", n)
	}
	// Parameter sets and delimiters are out of the samples.
	if bytes.Contains(past[0].video[0].data, bufSPS) {
		t.Error("the SPS stayed in the keyframe")
	}
}

// Reolink cameras put no time on sound (Micros 0). Counted from the
// picture, it stays beside it, across the camera clock's wrap too, and so
// reaches the recording: stamped from Micros it sat 20 minutes before the
// clip and every recording went out silent.
func TestPrebufferTimesUnstampedSoundFromThePicture(t *testing.T) {
	for _, start := range []uint32{1_295_786_444, 0xffff0000} {
		p := newPrebuffer(4 * time.Second)
		feedCameraClip(p, 20, 50, start)
		_, past, _, cancel, ok := p.subscribe(4 * time.Second)
		cancel()
		if !ok {
			t.Fatal("nothing buffered")
		}
		for _, g := range past {
			if len(g.audio) == 0 {
				t.Fatalf("start %d: a GOP without sound", start)
			}
			for _, a := range g.audio {
				if a.t < g.start-100_000 || a.t > g.end+100_000 {
					t.Fatalf("start %d: sound at %d µs in a GOP of %d to %d", start, a.t, g.start, g.end)
				}
			}
		}
		// The fragmenter drops sound timed before the clip's first frame.
		kept, all := 0, 0
		for _, g := range past {
			for _, a := range g.audio {
				all++
				if a.t >= past[0].start {
					kept++
				}
			}
		}
		if kept < all-1 {
			t.Fatalf("start %d: %d of %d sound frames fall before the clip", start, all-kept, all)
		}
	}
}

func TestPrebufferWaitsForAKeyframe(t *testing.T) {
	p := newPrebuffer(4 * time.Second)
	p.add(frames.Record{Kind: frames.KindInter, Codec: frames.CodecH264, Payload: annexB([]byte{0x41, 1})})
	p.add(frames.Record{Kind: frames.KindAAC, Codec: frames.CodecAAC, Payload: adts([]byte{1})})
	if _, _, _, _, ok := p.subscribe(time.Second); ok {
		t.Fatal("ready without a keyframe")
	}
	// H.265 is not for HKSV and is ignored.
	p.add(frames.Record{Kind: frames.KindKey, Codec: frames.CodecH265, Payload: annexB([]byte{0x40, 1})})
	if p.cur != nil {
		t.Fatal("an H.265 keyframe started a GOP")
	}
}

func TestCamClockWraps(t *testing.T) {
	var c camClock
	c.at(0xffff0000)
	if got := c.at(0x00010000); got != 0x20000 {
		t.Errorf("across the wrap: %d", got)
	}
}

func TestPrebufferAcrossClockWrap(t *testing.T) {
	p := newPrebuffer(4 * time.Second)
	feedClip(p, 12, 50, 0xffffffff-5_000_000)
	_, past, _, cancel, ok := p.subscribe(4 * time.Second)
	defer cancel()
	if !ok {
		t.Fatal("nothing buffered")
	}
	for _, g := range past {
		if d := g.end - g.start; d != 2_000_000 {
			t.Errorf("GOP lasts %d µs across the wrap", d)
		}
	}
}

func TestSubscriberGetsLiveGOPs(t *testing.T) {
	p := newPrebuffer(4 * time.Second)
	feedClip(p, 5, 50, 0)
	_, _, next, cancel, ok := p.subscribe(0)
	if !ok {
		t.Fatal("nothing buffered")
	}
	defer cancel()
	go feedClip(p, 5, 50, 10_000_000) // a later stretch: a jump forward on the clock
	select {
	case g := <-next:
		if g == nil || !g.video[0].key {
			t.Fatalf("live GOP %v", g)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no live GOP")
	}
}

func TestResetEndsSubscribers(t *testing.T) {
	p := newPrebuffer(4 * time.Second)
	feedClip(p, 5, 50, 0)
	_, _, next, cancel, _ := p.subscribe(0)
	defer cancel()
	p.reset()
	if _, open := <-next; open {
		t.Fatal("subscriber not ended by reset")
	}
}

// The fragments a recording sends parse as one fragmented MP4 whose
// samples run on without gaps from the prebuffer into live GOPs.
func TestFragmenterOutputPlays(t *testing.T) {
	p := newPrebuffer(4 * time.Second)
	feedClip(p, 20, 25, 0) // 1 s GOPs
	info, past, _, cancel, _ := p.subscribe(4 * time.Second)
	cancel()
	init, err := info.init(true)
	if err != nil {
		t.Fatal(err)
	}
	f := &fragmenter{length: 4 * time.Second, withAudio: true, rate: info.rate}
	parts := [][]byte{init}
	var frags int
	for _, g := range past {
		b, err := f.push(g)
		if err != nil {
			t.Fatal(err)
		}
		if b != nil {
			parts = append(parts, b)
			frags++
		}
	}
	if b, _ := f.flush(); b != nil {
		parts = append(parts, b)
		frags++
	}
	if frags != 1 && frags != 2 {
		t.Errorf("%d fragments for %d one-second GOPs at 4 s each", frags, len(past))
	}
	path := filepath.Join(t.TempDir(), "rec.mp4")
	os.WriteFile(path, bytes.Join(parts, nil), 0o644)
	tr, err := mp4read.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	frames := 0
	for _, g := range past {
		frames += len(g.video)
	}
	if len(tr.Samples) != frames {
		t.Fatalf("%d samples, want %d", len(tr.Samples), frames)
	}
	if tr.Start != 0 {
		t.Errorf("first sample at %d, want 0", tr.Start)
	}
	for i, s := range tr.Samples {
		if s.Dur != 3600 { // 40 ms at 90 kHz
			t.Fatalf("sample %d lasts %d", i, s.Dur)
		}
		if s.Key != (i%25 == 0) {
			t.Fatalf("sample %d key %v", i, s.Key)
		}
	}
	if tr.Audio == nil || len(tr.Audio.Samples) == 0 {
		t.Fatal("no sound in the recording")
	}
}

func TestSplitADTS(t *testing.T) {
	b := append(adts([]byte{1, 2, 3}), adts([]byte{4})...)
	fs := splitADTS(b)
	if len(fs) != 2 || !bytes.Equal(fs[0].data, []byte{1, 2, 3}) || !bytes.Equal(fs[1].data, []byte{4}) {
		t.Fatalf("frames %+v", fs)
	}
	if fs[0].rate != 16000 || fs[0].chans != 1 {
		t.Errorf("%d Hz %d ch", fs[0].rate, fs[0].chans)
	}
	if len(splitADTS([]byte{0xff, 0xf1, 0, 0, 0xff, 0xff, 0})) != 0 {
		t.Error("a frame longer than its bytes was taken")
	}
}

// A 960x540 H.265 stream's parameter sets (mediacommon's test values).
var (
	bufVPS265 = []byte{0x40, 0x01, 0x0c, 0x01, 0xff, 0xff, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0xb0, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x7b, 0x18, 0xb0, 0x24}
	bufSPS265 = []byte{0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0xb0, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03,
		0x00, 0x7b, 0xa0, 0x07, 0x82, 0x00, 0x88, 0x7d, 0xb6, 0x71, 0x8b, 0x92, 0x44, 0x80, 0x53, 0x88,
		0x88, 0x92, 0xcf, 0x24, 0xa6, 0x92, 0x72, 0xc9, 0x12, 0x49, 0x22, 0xdc, 0x91, 0xaa, 0x48, 0xfc,
		0xa2, 0x23, 0xff, 0x00, 0x01, 0x00, 0x01, 0x6a, 0x02, 0x02, 0x02, 0x01}
	bufPPS265 = []byte{0x44, 0x01, 0xc0, 0x25, 0x2f, 0x05, 0x32, 0x40}
)

// H.265 is buffered and recorded too: an hvc1 track whose fragments each
// carry a prft, and a switch from H.264 starts the buffer over.
func TestPrebufferRecordsH265(t *testing.T) {
	p := newPrebuffer(4 * time.Second)
	feedClip(p, 3, 25, 0)
	for i := 0; i < 100; i++ {
		at := uint32(5_000_000 + i*40000)
		if i%25 == 0 {
			p.add(frames.Record{Kind: frames.KindKey, Codec: frames.CodecH265, Micros: at, Payload: annexB([]byte{0x46, 0x01, 0x10}, bufVPS265, bufSPS265, bufPPS265, []byte{0x26, 0x01, byte(i)})})
		} else {
			p.add(frames.Record{Kind: frames.KindInter, Codec: frames.CodecH265, Micros: at, Payload: annexB([]byte{0x02, 0x01, byte(i)})})
		}
	}
	info, past, _, cancel, ok := p.subscribe(4 * time.Second)
	cancel()
	if !ok || info.vps == nil || info.width != 960 || info.height != 540 {
		t.Fatalf("ok %v, vps %v, %dx%d", ok, info.vps != nil, info.width, info.height)
	}
	init, err := info.init(false)
	if err != nil {
		t.Fatal(err)
	}
	f := &fragmenter{length: 4 * time.Second, hevc: true}
	parts := [][]byte{init}
	for _, g := range past {
		if b, _ := f.push(g); b != nil {
			parts = append(parts, b)
		}
	}
	if b, _ := f.flush(); b != nil {
		parts = append(parts, b)
	}
	for _, frag := range parts[1:] {
		if string(frag[4:8]) != "prft" {
			t.Fatalf("a fragment starts with %q", frag[4:8])
		}
	}
	path := filepath.Join(t.TempDir(), "rec.mp4")
	os.WriteFile(path, bytes.Join(parts, nil), 0o644)
	tr, err := mp4read.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	n := 0
	for _, g := range past {
		n += len(g.video)
	}
	if tr.Codec != "H265" || len(tr.Samples) != n || !tr.Samples[0].Key {
		t.Fatalf("%s with %d samples, want H265 with %d", tr.Codec, len(tr.Samples), n)
	}
}
