// Package fmp4 writes the fragmented MP4 that HomeKit Secure Video takes:
// one initialization segment (ftyp and an empty moov with an avc1 track and,
// when there is sound, an mp4a track), then moof+mdat fragments that each
// start on a keyframe.
//
// The layout follows ISO/IEC 14496-12 and the AVC and AAC sample entries of
// 14496-15 and 14496-14. What HomeKit wants of the fragments (every one
// starts on a sync sample, base media decode times that continue from one
// fragment to the next, default-base-is-moof) is from HAP-NodeJS's
// recording code (Apache-2.0), read as a reference, not copied.
package fmp4

import (
	"encoding/binary"
	"errors"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
)

// Timescales. Video runs on the 90 kHz clock RTP uses, so camera times
// convert without loss; audio runs at its own sample rate.
const VideoTimescale = 90000

// Track IDs.
const (
	VideoID = 1
	AudioID = 2
)

// Video describes the video track: H.264, or H.265 when VPS is set. The
// parameter sets are NAL units without start codes.
type Video struct {
	VPS, SPS, PPS []byte
	Width, Height int
}

// HEVC reports whether v is H.265.
func (v Video) HEVC() bool { return v.VPS != nil }

// Audio describes an AAC-LC track. Config is the two byte
// AudioSpecificConfig.
type Audio struct {
	Config     []byte
	SampleRate int
	Channels   int
}

// Sample is one access unit or one AAC frame. Data is length-prefixed
// (4 byte) NAL units for video, a raw AAC frame for audio.
type Sample struct {
	Data []byte
	Dur  uint32 // in the track's timescale
	Key  bool
}

// Run is a track's samples in one fragment, starting at BaseTime.
type Run struct {
	BaseTime uint64
	Samples  []Sample
}

// Init returns the initialization segment. audio may be nil.
func Init(v Video, a *Audio) ([]byte, error) {
	if len(v.SPS) < 4 || len(v.PPS) == 0 {
		return nil, errors.New("fmp4: video needs an SPS and a PPS")
	}
	var entry []byte
	if v.HEVC() {
		hvcC, err := hevcConfig(v)
		if err != nil {
			return nil, err
		}
		entry = visualEntry("hvc1", v, hvcC)
	} else {
		entry = visualEntry("avc1", v, box("avcC", []byte{1, v.SPS[1], v.SPS[2], v.SPS[3], 0xff, 0xe1},
			be16(uint16(len(v.SPS))), v.SPS, []byte{1}, be16(uint16(len(v.PPS))), v.PPS))
	}
	if a != nil && (len(a.Config) < 2 || a.SampleRate <= 0) {
		return nil, errors.New("fmp4: audio needs a config and a sample rate")
	}
	ftyp := box("ftyp", []byte("isom"), be32(512), []byte("isomiso5iso6avc1mp41"))
	parts := [][]byte{
		full("mvhd", 0, 0, be32(0), be32(0), be32(1000), be32(0), be32(0x00010000), be16(0x0100), make([]byte, 10), matrix(), make([]byte, 24), be32(3)),
		trak(VideoID, VideoTimescale, 'v', v.Width, v.Height, 0, full("vmhd", 0, 1, make([]byte, 8)), entry),
	}
	mvex := [][]byte{trex(VideoID)}
	if a != nil {
		parts = append(parts, audioTrak(*a))
		mvex = append(mvex, trex(AudioID))
	}
	moov := box("moov", append(parts, box("mvex", mvex...))...)
	return append(ftyp, moov...), nil
}

// Fragment returns a moof+mdat for the runs. seq counts fragments from 1.
// audio may be nil or empty.
func Fragment(seq uint32, video Run, audio *Run) ([]byte, error) {
	if len(video.Samples) == 0 || !video.Samples[0].Key {
		return nil, errors.New("fmp4: a fragment starts on a keyframe")
	}
	runs := []trackRun{{VideoID, video}}
	if audio != nil && len(audio.Samples) > 0 {
		runs = append(runs, trackRun{AudioID, *audio})
	}
	// The data offsets are from the start of the moof to each track's
	// bytes in the mdat, so the moof's size has to be known first: build it
	// once with zero offsets, then again with the real ones.
	build := func(offsets []uint32) []byte {
		trafs := [][]byte{full("mfhd", 0, 0, be32(seq))}
		for i, r := range runs {
			trafs = append(trafs, traf(r, offsets[i]))
		}
		return box("moof", trafs...)
	}
	moof := build(make([]uint32, len(runs)))
	offsets := make([]uint32, len(runs))
	pos := uint32(len(moof)) + 8
	for i, r := range runs {
		offsets[i] = pos
		for _, s := range r.run.Samples {
			pos += uint32(len(s.Data))
		}
	}
	moof = build(offsets)
	size := 8
	for _, r := range runs {
		for _, s := range r.run.Samples {
			size += len(s.Data)
		}
	}
	out := make([]byte, 0, len(moof)+size)
	out = append(out, moof...)
	out = binary.BigEndian.AppendUint32(out, uint32(size))
	out = append(out, "mdat"...)
	for _, r := range runs {
		for _, s := range r.run.Samples {
			out = append(out, s.Data...)
		}
	}
	return out, nil
}

type trackRun struct {
	id  uint32
	run Run
}

func traf(r trackRun, dataOffset uint32) []byte {
	// tfhd: default-base-is-moof (0x020000), nothing else defaulted.
	tfhd := full("tfhd", 0, 0x020000, be32(r.id))
	tfdt := full("tfdt", 1, 0, be64(r.run.BaseTime))
	// trun: data-offset, sample-duration, sample-size, sample-flags.
	body := [][]byte{be32(uint32(len(r.run.Samples))), be32(dataOffset)}
	for _, s := range r.run.Samples {
		flags := uint32(0x01010000) // depends on others, not a sync sample
		if s.Key {
			flags = 0x02000000 // depends on none
		}
		if r.id == AudioID {
			flags = 0x02000000 // every AAC frame is a sync sample
		}
		body = append(body, be32(s.Dur), be32(uint32(len(s.Data))), be32(flags))
	}
	return box("traf", tfhd, tfdt, full("trun", 0, 0x000701, body...))
}

// visualEntry is an avc1 or hvc1 sample entry holding its config box.
func visualEntry(typ string, v Video, config []byte) []byte {
	return box(typ, make([]byte, 6), be16(1), make([]byte, 16),
		be16(uint16(v.Width)), be16(uint16(v.Height)),
		be32(0x00480000), be32(0x00480000), be32(0), be16(1), make([]byte, 32), be16(0x0018), be16(0xffff), config)
}

// hevcConfig is the hvcC box, the HEVCDecoderConfigurationRecord of
// ISO/IEC 14496-15 8.3.3: the SPS's profile, tier and level, its chroma
// format and bit depths, 4 byte NAL lengths, and the VPS, SPS and PPS.
func hevcConfig(v Video) ([]byte, error) {
	var sps h265.SPS
	if err := sps.Unmarshal(v.SPS); err != nil {
		return nil, err
	}
	// profile_tier_level's general part, 12 bytes, follows the 2 byte NAL
	// header and the byte with the VPS id and sub-layer count.
	rbsp := h264.EmulationPreventionRemove(v.SPS)
	if len(rbsp) < 15 {
		return nil, errors.New("fmp4: short H.265 SPS")
	}
	b := []byte{1}
	b = append(b, rbsp[3:15]...)
	nesting := byte(0)
	if sps.TemporalIDNestingFlag {
		nesting = 1
	}
	b = append(b,
		0xf0, 0x00, // min_spatial_segmentation_idc 0
		0xfc, // parallelismType unknown
		0xfc|byte(sps.ChromaFormatIdc&3),
		0xf8|byte(sps.BitDepthLumaMinus8&7),
		0xf8|byte(sps.BitDepthChromaMinus8&7),
		0, 0, // avgFrameRate unknown
		((sps.MaxSubLayersMinus1+1)&7)<<3|nesting<<2|3, // 4 byte NAL lengths
	)
	b = append(b, 3)
	for _, n := range []struct {
		typ  byte
		nalu []byte
	}{{32, v.VPS}, {33, v.SPS}, {34, v.PPS}} {
		b = append(b, 0x80|n.typ)
		b = append(b, be16(1)...)
		b = append(b, be16(uint16(len(n.nalu)))...)
		b = append(b, n.nalu...)
	}
	return box("hvcC", b), nil
}

// PRFT is a producer reference time box, sent before a fragment's moof: the
// wall clock time (NTP format) at which the video track's sample at
// mediaTime was captured. HomeKit Secure Video 3 wants one on H.265
// fragments, with flags 0 (tvOS 27 rejects others).
func PRFT(ntp, mediaTime uint64) []byte {
	return full("prft", 1, 0, be32(VideoID), be64(ntp), be64(mediaTime))
}

func audioTrak(a Audio) []byte {
	ch := a.Channels
	if ch == 0 {
		ch = 1
	}
	// esds: ES descriptor 3 > DecoderConfig 4 (AAC, audio stream) >
	// DecoderSpecificInfo 5 (the AudioSpecificConfig), then SLConfig 6.
	dsi := desc(5, a.Config)
	dcd := desc(4, []byte{0x40, 0x15, 0, 0, 0}, be32(0), be32(0), dsi)
	es := desc(3, be16(AudioID), []byte{0}, dcd, desc(6, []byte{2}))
	mp4a := box("mp4a", make([]byte, 6), be16(1), make([]byte, 8), be16(uint16(ch)), be16(16), be16(0), be16(0),
		be32(uint32(a.SampleRate)<<16), full("esds", 0, 0, es))
	return trak(AudioID, uint32(a.SampleRate), 's', 0, 0, 0x0100,
		full("smhd", 0, 0, make([]byte, 4)), mp4a)
}

func trak(id, timescale uint32, handler byte, w, h int, volume uint16, mediaHeader, entry []byte) []byte {
	tkhd := full("tkhd", 0, 3, be32(0), be32(0), be32(id), be32(0), be32(0), make([]byte, 8),
		be16(0), be16(0), be16(volume), be16(0), matrix(), be32(uint32(w)<<16), be32(uint32(h)<<16))
	mdhd := full("mdhd", 0, 0, be32(0), be32(0), be32(timescale), be32(0), be16(0x55c4), be16(0))
	name := "SoundHandler"
	if handler == 'v' {
		name = "VideoHandler"
	}
	hdlr := full("hdlr", 0, 0, be32(0), handlerType(handler), make([]byte, 12), []byte(name), []byte{0})
	dinf := box("dinf", full("dref", 0, 0, be32(1), full("url ", 0, 1)))
	empty := func(t string, extra ...[]byte) []byte { return full(t, 0, 0, append([][]byte{be32(0)}, extra...)...) }
	stbl := box("stbl",
		full("stsd", 0, 0, be32(1), entry),
		empty("stts"), empty("stsc"), empty("stsz", be32(0)), empty("stco"))
	minf := box("minf", mediaHeader, dinf, stbl)
	return box("trak", tkhd, box("mdia", mdhd, hdlr, minf))
}

func handlerType(h byte) []byte {
	if h == 'v' {
		return []byte("vide")
	}
	return []byte("soun")
}

func trex(id uint32) []byte {
	return full("trex", 0, 0, be32(id), be32(1), be32(0), be32(0), be32(0))
}

// desc is an MPEG-4 descriptor: tag, a four byte length, the parts.
func desc(tag byte, parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	b := []byte{tag, 0x80 | byte(n>>21&0x7f), 0x80 | byte(n>>14&0x7f), 0x80 | byte(n>>7&0x7f), byte(n & 0x7f)}
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

func matrix() []byte {
	return concat(be32(0x00010000), be32(0), be32(0), be32(0), be32(0x00010000), be32(0), be32(0), be32(0), be32(0x40000000))
}

func box(typ string, parts ...[]byte) []byte {
	n := 8
	for _, p := range parts {
		n += len(p)
	}
	b := make([]byte, 0, n)
	b = binary.BigEndian.AppendUint32(b, uint32(n))
	b = append(b, typ...)
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

func full(typ string, version byte, flags uint32, parts ...[]byte) []byte {
	return box(typ, concat([]byte{version, byte(flags >> 16), byte(flags >> 8), byte(flags)}, concat(parts...)))
}

func concat(parts ...[]byte) []byte {
	var b []byte
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

func be16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }
