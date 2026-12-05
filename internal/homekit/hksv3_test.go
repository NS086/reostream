package homekit

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/brutella/hap/accessory"
	"github.com/brutella/hap/service"
	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"

	"github.com/VoltTech21/reostream/internal/frames"
)

// hksv3Camera builds an HKSV3 camera the way the bridge does.
func hksv3Camera(t *testing.T, dir string, feed Feed) (*accessory.Camera, *hksvCamera, *hksv3, *service.MotionSensor) {
	t.Helper()
	cam := accessory.NewCamera(accessory.Info{Name: "Front"})
	if err := describeStreams(cam); err != nil {
		t.Fatal(err)
	}
	lc := attachLive(cam, "front", feed, nil, nil, nil)
	ms := service.NewMotionSensor()
	cam.AddS(ms.S)
	h := attachHKSV(cam, ms, "front", dir, feed, false, true, nil)
	v := attachHKSV3(cam, h, ms, lc)
	return cam, h, v, ms
}

func findS(cam *accessory.Camera, typ string) *service.S {
	for _, s := range cam.A.Ss {
		if s.Type == typ {
			return s
		}
	}
	return nil
}

// An HKSV3 camera has the new services in place of the legacy stream
// management, linked as Apple's are, and an 8 second prebuffer offer.
func TestHKSV3Services(t *testing.T) {
	cam, h, _, ms := hksv3Camera(t, t.TempDir(), nil)
	if findS(cam, "110") != nil || findS(cam, "111") != nil {
		t.Fatal("the legacy stream management or camera control is still there")
	}
	for _, typ := range []string{typeCameraCapabilities, typeCameraGlobalOperatingMode, typeCameraMotionZones, typeMultiTierRTPStreamManagement, typeWebRTCStreamManagement, "204", typeCameraOperatingMode, typeDataStreamTransportManagement} {
		if findS(cam, typ) == nil {
			t.Fatalf("no service %s", typ)
		}
	}
	mt := findS(cam, typeMultiTierRTPStreamManagement)
	linked := map[*service.S]bool{}
	for _, l := range mt.Linked {
		linked[l] = true
	}
	if !linked[findS(cam, typeWebRTCStreamManagement)] || !linked[h.dsm] {
		t.Fatal("multi-tier RTP is not linked to WebRTC and the data stream")
	}
	if ms.S.C(typeContributingSensors) == nil || ms.S.C(typeMotionEnabled) == nil {
		t.Fatal("the motion sensor lacks ContributingSensors or MotionEnabled")
	}
	if c := ms.S.C(typeMotionEnabled); !c.RequiresTimedWrite() {
		t.Fatal("MotionEnabled is not a timed write")
	}
	sc, _, _ := h.supportedConfig()
	if pre := parseTLV(sc).get(1); len(pre) != 4 || pre[0] != 0x40 || pre[1] != 0x1f {
		t.Fatalf("prebuffer % x, want 8000 ms", pre)
	}
	// The accessory still marshals, which the Home app reads first.
	if _, err := json.Marshal(cam.A); err != nil {
		t.Fatal(err)
	}
}

// The capabilities and tiers decode the way HKSV3 encodes them.
func TestHKSV3CapabilitiesTLV(t *testing.T) {
	_, _, v, _ := hksv3Camera(t, t.TempDir(), nil)
	caps := parseTLV(v.capabilities())
	if caps.byte(1) != 1 {
		t.Fatal("version")
	}
	sensor := parseTLV(parseTLV(caps.get(2)).get(1))
	if !bytes.Equal(sensor.get(2), v.sensor[:]) || sensor.byte(3) != 1 || sensor.byte(4) != 1 {
		t.Fatalf("sensor % x", caps.get(2))
	}
	dims := parseTLV(sensor.get(1))
	if dims.u16(1) != 3840 || dims.u16(2) != 2160 {
		t.Fatalf("sensor %dx%d", dims.u16(1), dims.u16(2))
	}
	streams := 0
	for _, it := range sensor {
		if it.typ == 5 {
			streams++
		}
	}
	if streams != len(videoTiers) {
		t.Fatalf("%d streams", streams)
	}
	vt := parseTLV(v.videoTiersTLV())
	if vt.byte(1) != codecTierH265 || vt.byte(2) != tierVideoPT {
		t.Fatal("video tiers codec or payload type")
	}
	at := parseTLV(audioTiersTLV())
	if at.byte(1) != codecTierOpus || parseTLV(at.get(3)).byte(3) != 4 {
		t.Fatal("audio tiers")
	}
	if stableUUID("x") != stableUUID("x") || stableUUID("x") == stableUUID("y") {
		t.Fatal("stableUUID")
	}
}

// Live view over multi-tier RTP: setup endpoints, start with an audio
// tier, H.265 arriving over SRTP (an H.264 first choice skipped), a status
// of success, and end.
func TestHKSV3LiveViewSendsH265(t *testing.T) {
	h264 := make(chan []byte, 4)
	h265 := make(chan []byte, 4)
	cancelled := make(chan struct{}, 2)
	feed := func(camera string, choice int) (<-chan []byte, func(), bool) {
		switch choice {
		case 0:
			return h264, func() { cancelled <- struct{}{} }, true
		case 1:
			return h265, func() { cancelled <- struct{}{} }, true
		}
		return nil, nil, false
	}
	_, _, v, _ := hksv3Camera(t, t.TempDir(), feed)
	ctrl, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	key := bytes.Repeat([]byte{7}, 16)
	salt := bytes.Repeat([]byte{9}, 14)
	id := bytes.Repeat([]byte{2}, 16)
	var crypto, addr, req tlvWriter
	crypto.add(1, []byte{0})
	crypto.add(2, key)
	crypto.add(3, salt)
	addr.add(1, []byte{0})
	addr.add(2, []byte("127.0.0.1"))
	addr.add(3, le16(ctrl.LocalAddr().(*net.UDPAddr).Port))
	addr.add(4, le16(ctrl.LocalAddr().(*net.UDPAddr).Port+1))
	req.add(1, id)
	req.add(3, addr.bytes())
	req.add(4, crypto.bytes())
	req.add(5, crypto.bytes())
	if err := v.live.setupEndpoints(req.bytes(), nil); err != nil {
		t.Fatal(err)
	}

	control := func(cmd byte, audio bool) byte {
		var w tlvWriter
		w.add(1, id)
		w.add(2, []byte{cmd})
		w.add(3, le32(1))
		if audio {
			w.add(5, le32(1))
		}
		out, status := v.rtpControlWrite(base64.StdEncoding.EncodeToString(w.bytes()), nil)
		if status != 0 {
			t.Fatalf("write status %d", status)
		}
		b, _ := base64.StdEncoding.DecodeString(out.(string))
		r := parseTLV(b)
		if !bytes.Equal(r.get(1), id) {
			t.Fatalf("answer % x", b)
		}
		return r.byte(2)
	}
	if st := control(2, true); st != 0 {
		t.Fatalf("start: status %d", st)
	}
	h264 <- frames.Record{Kind: frames.KindKey, Codec: frames.CodecH264, Micros: 0, Payload: annexB(bufSPS, bufPPS, []byte{0x65, 1})}.Marshal()
	idr := append([]byte{0x26, 0x01}, bytes.Repeat([]byte{0xab}, 1500)...)
	h265 <- frames.Record{Kind: frames.KindKey, Codec: frames.CodecH265, Micros: 0, Payload: annexB(bufVPS265, bufSPS265, bufPPS265, idr)}.Marshal()

	dec, _ := srtp.CreateContext(key, salt, srtp.ProtectionProfileAes128CmHmacSha1_80)
	buf := make([]byte, 2000)
	ctrl.SetReadDeadline(time.Now().Add(3 * time.Second))
	fu := 0
	for {
		n, _, err := ctrl.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if n > tierMTU {
			t.Fatalf("a %d byte packet", n)
		}
		plain, err := dec.DecryptRTP(nil, buf[:n], nil)
		if err != nil {
			continue
		}
		var p rtp.Packet
		if err := p.Unmarshal(plain); err != nil || p.PayloadType != tierVideoPT {
			t.Fatalf("packet %v %v", p.Header, err)
		}
		if p.Payload[0]>>1&0x3f == 49 { // H.265 fragmentation unit
			fu++
		}
		if p.Marker {
			break
		}
	}
	if fu < 2 {
		t.Fatalf("%d H.265 fragments", fu)
	}
	if st := control(1, false); st != 0 {
		t.Fatalf("end: status %d", st)
	}
	if st := control(2, false); st != 1 {
		t.Fatalf("start after end: status %d, want unknown session", st)
	}
}

// Streaming off in the Home app refuses a start, clears StatusActive and
// stops recording; the switches come back after a restart.
func TestHKSV3SwitchesAreKept(t *testing.T) {
	dir := t.TempDir()
	_, h, v, _ := hksv3Camera(t, dir, nil)
	if !v.statusActive.Value() {
		t.Fatal("StatusActive starts off")
	}
	h.mu.Lock()
	h.cfg = &hksvConfig{prebuffer: hksv3Prebuffer, fragment: hksvFragment}
	h.mu.Unlock()
	h.active.SetValue(1)
	if !h.recording() {
		t.Fatal("not recording with everything on")
	}
	v.globalActive.SetValue(0)
	v.changed()
	if v.statusActive.Value() || h.recording() {
		t.Fatal("the camera switched off still streams or records")
	}
	v.globalActive.SetValue(1)
	v.rtpStream.SetValue(false)
	v.zones.SetValue([]byte{1, 1, 1})
	v.changed()
	if v.statusActive.Value() {
		t.Fatal("StatusActive with RTP streaming off")
	}
	_, _, v2, _ := hksv3Camera(t, dir, nil)
	if v2.rtpStream.Value() || v2.globalActive.Value() != 1 || !bytes.Equal(v2.zones.Value(), []byte{1, 1, 1}) {
		t.Fatalf("after a restart: rtp %v, camera %d, zones % x", v2.rtpStream.Value(), v2.globalActive.Value(), v2.zones.Value())
	}
}

// WebRTC is refused cleanly rather than with a HAP error.
func TestHKSV3RefusesWebRTC(t *testing.T) {
	r := parseTLV(webRTCRefusal(typeWebRTCSolicitOffer, nil))
	if r.byte(4) != 2 {
		t.Fatal("solicit offer not refused with an error")
	}
	id := bytes.Repeat([]byte{5}, 16)
	var w tlvWriter
	w.add(1, id)
	r = parseTLV(webRTCRefusal(typeWebRTCProvideAnswer, w.bytes()))
	if !bytes.Equal(r.get(1), id) || r.byte(2) != 1 {
		t.Fatal("answer for an unknown session")
	}
}

// A write-response request written twice in a row is answered both times.
func TestWriteResponseRepeats(t *testing.T) {
	cam, _, _, _ := hksv3Camera(t, t.TempDir(), nil)
	c := findS(cam, typeWebRTCStreamManagement).C(typeWebRTCSolicitOffer)
	req := httptest.NewRequest(http.MethodPut, "/characteristics", nil)
	for i := 0; i < 2; i++ {
		v, status := c.SetValueRequest(base64.StdEncoding.EncodeToString([]byte{1, 0}), req)
		if status != 0 || v == nil {
			t.Fatalf("write %d: %v, status %d", i, v, status)
		}
	}
}
