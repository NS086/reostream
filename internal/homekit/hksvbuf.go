package homekit

import (
	"encoding/binary"
	"errors"
	"sync"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"

	"github.com/VoltTech21/reostream/internal/fmp4"
	"github.com/VoltTech21/reostream/internal/frames"
)

// The HKSV prebuffer: the last few seconds of one camera's H.264 or H.265
// stream and its AAC sound, kept as whole GOPs, so a recording the hub starts after a
// motion trigger begins a few seconds before the motion did.

// gop is one keyframe and what follows it, up to the next keyframe.
type gop struct {
	start, end int64     // camera time in µs; end is the next GOP's start
	wall       time.Time // when its keyframe arrived, for H.265's prft
	video      []vframe
	audio      []aframe
}

type vframe struct {
	t    int64  // µs
	data []byte // AVCC: 4 byte length-prefixed NAL units
	key  bool
}

type aframe struct {
	t    int64
	data []byte // raw AAC, ADTS header removed
}

// trackInfo is what the init segment needs.
type trackInfo struct {
	vps           []byte // H.265 only
	sps, pps      []byte
	width, height int
	asc           []byte // AAC AudioSpecificConfig, nil without sound
	rate, chans   int
}

func (ti trackInfo) init(withAudio bool) ([]byte, error) {
	v := fmp4.Video{VPS: ti.vps, SPS: ti.sps, PPS: ti.pps, Width: ti.width, Height: ti.height}
	var a *fmp4.Audio
	if withAudio && ti.asc != nil {
		a = &fmp4.Audio{Config: ti.asc, SampleRate: ti.rate, Channels: ti.chans}
	}
	return fmp4.Init(v, a)
}

// prebuffer keeps the GOPs of the last keep, plus the one being filled, and
// hands each completed GOP to its subscribers.
type prebuffer struct {
	keep time.Duration

	mu    sync.Mutex
	info  trackInfo
	gops  []*gop
	cur   *gop
	clock camClock
	subs  map[chan *gop]bool
	// vlast is the latest video frame's time, and anext where the next
	// sound frame goes: these cameras put no time on sound (Micros is 0),
	// so it is counted in samples from the picture, as ts.AudioClock does.
	vlast, anext int64
	aset         bool
}

// audioResync is how far counted sound may drift from the picture before
// it is put back beside it: frames lost on the way, not normal running.
const audioResync = int64(time.Second / time.Microsecond)

func newPrebuffer(keep time.Duration) *prebuffer {
	return &prebuffer{keep: keep, subs: map[chan *gop]bool{}}
}

// camClock turns the records' 32 bit microsecond times, which wrap every
// 71.6 minutes, into one that does not.
type camClock struct {
	last uint32
	t    int64
	set  bool
}

func (c *camClock) at(us uint32) int64 {
	if !c.set {
		c.set, c.last = true, us
		return 0
	}
	d := int32(us - c.last) // wrap-safe, and a small step back stays small
	c.last = us
	c.t += int64(d)
	return c.t
}

// add takes one frames record: H.264 or H.265 video, and AAC sound. A
// record in the other video codec than the buffer holds starts it over.
func (p *prebuffer) add(rec frames.Record) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case rec.Kind == frames.KindAAC:
		if p.cur == nil {
			return
		}
		t := p.anext
		if rec.Micros != 0 {
			t = p.clock.at(rec.Micros)
		} else if !p.aset || t-p.vlast > audioResync || p.vlast-t > audioResync {
			t = p.vlast
		}
		p.aset = true
		for _, f := range splitADTS(rec.Payload) {
			if p.info.asc == nil {
				p.info.asc, p.info.rate, p.info.chans = f.asc, f.rate, f.chans
			}
			p.cur.audio = append(p.cur.audio, aframe{t: t, data: f.data})
			t += int64(1024) * 1_000_000 / int64(max(f.rate, 1))
		}
		p.anext = t
	case (rec.Codec == frames.CodecH264 || rec.Codec == frames.CodecH265) && (rec.Kind == frames.KindKey || rec.Kind == frames.KindInter):
		hevc := rec.Codec == frames.CodecH265
		if p.info.sps != nil && hevc != (p.info.vps != nil) {
			p.resetLocked()
		}
		t := p.clock.at(rec.Micros)
		p.vlast = t
		var data, vps, sps, pps []byte
		if hevc {
			data, vps, sps, pps = toHVCC(rec.Payload)
		} else {
			data, sps, pps = toAVCC(rec.Payload)
		}
		key := rec.Kind == frames.KindKey
		if sps != nil && pps != nil && (!hevc || vps != nil) {
			p.info.vps, p.info.sps, p.info.pps = vps, sps, pps
			if hevc {
				var s h265.SPS
				if s.Unmarshal(sps) == nil {
					p.info.width, p.info.height = s.Width(), s.Height()
				}
			} else {
				var s h264.SPS
				if s.Unmarshal(sps) == nil {
					p.info.width, p.info.height = s.Width(), s.Height()
				}
			}
		}
		if p.info.width == 0 && rec.Width != 0 {
			p.info.width, p.info.height = int(rec.Width), int(rec.Height)
		}
		if key && p.info.sps != nil {
			if p.cur != nil && len(p.cur.video) > 0 {
				p.cur.end = t
				p.finish(p.cur)
			}
			p.cur = &gop{start: t, wall: time.Now()}
		}
		if p.cur == nil || len(data) == 0 {
			return // waiting for a keyframe with parameter sets
		}
		p.cur.video = append(p.cur.video, vframe{t: t, data: data, key: key && len(p.cur.video) == 0})
	}
}

// finish files a completed GOP, drops what is older than keep, and passes
// it on. Called with p.mu held.
func (p *prebuffer) finish(g *gop) {
	p.gops = append(p.gops, g)
	for len(p.gops) > 1 && g.end-p.gops[1].start >= p.keep.Microseconds() {
		p.gops = p.gops[1:]
	}
	for ch := range p.subs {
		select {
		case ch <- g:
		default:
			// A recording that cannot keep up loses the rest: a fragment
			// with a hole in it is worse than one that ends.
			delete(p.subs, ch)
			close(ch)
		}
	}
}

// subscribe returns the track info, the buffered GOPs covering at least the
// last want, and a channel of the GOPs to come. ok is false while nothing
// has been buffered yet.
func (p *prebuffer) subscribe(want time.Duration) (info trackInfo, past []*gop, next <-chan *gop, cancel func(), ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.info.sps == nil || len(p.gops) == 0 {
		return trackInfo{}, nil, nil, func() {}, false
	}
	end := p.gops[len(p.gops)-1].end
	i := len(p.gops) - 1
	for i > 0 && end-p.gops[i].start < want.Microseconds() {
		i--
	}
	past = append(past, p.gops[i:]...)
	ch := make(chan *gop, 32)
	p.subs[ch] = true
	cancel = func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.subs[ch] {
			delete(p.subs, ch)
			close(ch)
		}
	}
	return p.info, past, ch, cancel, true
}

// reset forgets everything, when the feed starts over (a new stream may
// have other parameter sets and another clock).
func (p *prebuffer) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resetLocked()
}

func (p *prebuffer) resetLocked() {
	p.gops, p.cur, p.clock = nil, nil, camClock{}
	p.vlast, p.anext, p.aset = 0, 0, false
	p.info = trackInfo{}
	// A recording under way cannot carry on across the change.
	for ch := range p.subs {
		delete(p.subs, ch)
		close(ch)
	}
}

// fragmenter cuts GOPs into fMP4 fragments of at least length each, with
// decode times running on from origin, the first GOP's start.
type fragmenter struct {
	length    time.Duration
	withAudio bool
	hevc      bool // H.265: each fragment gets a prft
	rate      int
	origin    int64
	started   bool
	seq       uint32
	pending   []*gop
}

// push adds a GOP and returns a fragment once the GOPs held reach length.
func (f *fragmenter) push(g *gop) ([]byte, error) {
	if !f.started {
		f.started, f.origin = true, g.start
	}
	f.pending = append(f.pending, g)
	if f.pending[len(f.pending)-1].end-f.pending[0].start < f.length.Microseconds() {
		return nil, nil
	}
	return f.flush()
}

// flush returns a fragment of whatever is held, nil if nothing.
func (f *fragmenter) flush() ([]byte, error) {
	if len(f.pending) == 0 {
		return nil, nil
	}
	gs := f.pending
	f.pending = nil
	f.seq++
	b, err := muxGOPs(f.seq, gs, f.origin, f.withAudio, f.rate)
	if err != nil || !f.hevc {
		return b, err
	}
	return append(fmp4.PRFT(ntpTime(gs[0].wall), to90k(gs[0].start-f.origin)), b...), nil
}

// to90k converts µs since origin to the 90 kHz video clock.
func to90k(us int64) uint64 {
	if us < 0 {
		return 0
	}
	return uint64(us * 9 / 100)
}

// muxGOPs writes consecutive GOPs as one fragment. Each video sample lasts
// until the next one; the last until the GOP's end. Sound frames are 1024
// samples each, the run starting where its first frame's time puts it.
func muxGOPs(seq uint32, gs []*gop, origin int64, withAudio bool, rate int) ([]byte, error) {
	var vs []fmp4.Sample
	var as []fmp4.Sample
	var vbase uint64
	var abase uint64
	for gi, g := range gs {
		for i, fr := range g.video {
			next := g.end
			if i+1 < len(g.video) {
				next = g.video[i+1].t
			}
			start, stop := to90k(fr.t-origin), to90k(next-origin)
			if gi == 0 && i == 0 {
				vbase = start
			}
			dur := uint32(1)
			if stop > start {
				dur = uint32(stop - start)
			}
			vs = append(vs, fmp4.Sample{Data: fr.data, Dur: dur, Key: fr.key})
		}
		if withAudio && rate > 0 {
			for _, a := range g.audio {
				if a.t < origin {
					continue
				}
				if len(as) == 0 {
					abase = uint64((a.t - origin) * int64(rate) / 1_000_000)
				}
				as = append(as, fmp4.Sample{Data: a.data, Dur: 1024, Key: true})
			}
		}
	}
	if len(vs) == 0 {
		return nil, errors.New("hksv: no video to send")
	}
	var audio *fmp4.Run
	if len(as) > 0 {
		audio = &fmp4.Run{BaseTime: abase, Samples: as}
	}
	return fmp4.Fragment(seq, fmp4.Run{BaseTime: vbase, Samples: vs}, audio)
}

// toAVCC turns an Annex B access unit into length-prefixed NAL units, and
// takes its SPS and PPS out, which the init segment carries. Access unit
// delimiters are dropped too.
func toAVCC(au []byte) (out, sps, pps []byte) {
	var nalus h264.AnnexB
	if err := nalus.Unmarshal(au); err != nil {
		return nil, nil, nil
	}
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		switch h264.NALUType(n[0] & 0x1f) {
		case h264.NALUTypeSPS:
			sps = n
			continue
		case h264.NALUTypePPS, h264.NALUTypeAccessUnitDelimiter:
			if h264.NALUType(n[0]&0x1f) == h264.NALUTypePPS {
				pps = n
			}
			continue
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(n)))
		out = append(out, n...)
	}
	return out, sps, pps
}

// toHVCC is toAVCC for H.265: it takes the VPS, SPS and PPS out, and
// drops access unit delimiters.
func toHVCC(au []byte) (out, vps, sps, pps []byte) {
	var nalus h264.AnnexB
	if err := nalus.Unmarshal(au); err != nil {
		return nil, nil, nil, nil
	}
	for _, n := range nalus {
		if len(n) < 2 {
			continue
		}
		switch h265.NALUType(n[0] >> 1 & 0x3f) {
		case h265.NALUType_VPS_NUT:
			vps = n
			continue
		case h265.NALUType_SPS_NUT:
			sps = n
			continue
		case h265.NALUType_PPS_NUT:
			pps = n
			continue
		case h265.NALUType_AUD_NUT:
			continue
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(n)))
		out = append(out, n...)
	}
	return out, vps, sps, pps
}

var adtsRates = []int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

type adtsFrame struct {
	data        []byte
	asc         []byte
	rate, chans int
}

// splitADTS takes the raw AAC frames out of a run of ADTS frames, with the
// AudioSpecificConfig each one implies.
func splitADTS(b []byte) []adtsFrame {
	var out []adtsFrame
	for len(b) >= 7 && b[0] == 0xff && b[1]&0xf0 == 0xf0 {
		hl := 7
		if b[1]&1 == 0 {
			hl = 9 // with CRC
		}
		n := int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5])>>5
		if n < hl || n > len(b) {
			break
		}
		obj := int(b[2]>>6) + 1
		ri := int(b[2] >> 2 & 0xf)
		ch := int(b[2]&1)<<2 | int(b[3]>>6)
		if ri >= len(adtsRates) {
			break
		}
		asc := []byte{byte(obj<<3 | ri>>1), byte(ri&1<<7 | ch<<3)}
		out = append(out, adtsFrame{data: b[hl:n], asc: asc, rate: adtsRates[ri], chans: ch})
		b = b[n:]
	}
	return out
}
