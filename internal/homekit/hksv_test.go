package homekit

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/brutella/hap/accessory"
	"github.com/brutella/hap/characteristic"
	"github.com/brutella/hap/service"

	"github.com/VoltTech21/reostream/internal/frames"
	"github.com/VoltTech21/reostream/internal/mp4read"
)

// selectedTLV is a configuration as a hub writes it: 4 s prebuffer, motion,
// fMP4 with fragmentMs fragments, H.264 high 4.0 1920x1080@30, AAC-LC
// 16 kHz mono.
func selectedTLV(fragmentMs uint32) []byte {
	var params tlvWriter
	params.add(1, le32(fragmentMs))
	var cont tlvWriter
	cont.add(1, []byte{0})
	cont.add(2, params.bytes())
	var rec tlvWriter
	rec.add(1, le32(4000))
	rec.add(2, le32(1))
	rec.add(3, cont.bytes())
	var vp tlvWriter
	vp.add(1, []byte{2})
	vp.add(2, []byte{2})
	vp.add(3, le32(2000))
	vp.add(4, le32(4000))
	var va tlvWriter
	va.add(1, le16(1920))
	va.add(2, le16(1080))
	va.add(3, []byte{30})
	var v tlvWriter
	v.add(1, []byte{0})
	v.add(2, vp.bytes())
	v.add(3, va.bytes())
	var ap tlvWriter
	ap.add(1, []byte{1})
	ap.add(2, []byte{0})
	ap.add(3, []byte{1})
	ap.add(4, le32(24))
	var a tlvWriter
	a.add(1, []byte{0})
	a.add(2, ap.bytes())
	var w tlvWriter
	w.add(1, rec.bytes())
	w.add(2, v.bytes())
	w.add(3, a.bytes())
	return w.bytes()
}

func TestParseSelected(t *testing.T) {
	cfg, err := parseSelected(selectedTLV(2000))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.fragment != 2*time.Second || cfg.prebuffer != 4*time.Second || cfg.audioRate != 16000 {
		t.Errorf("%+v", cfg)
	}
	if _, err := parseSelected([]byte{9, 0}); err == nil {
		t.Error("a configuration without a recording part was taken")
	}
}

func TestSupportedConfigLists(t *testing.T) {
	h := &hksvCamera{doorbell: true, legacy: true, buf: newPrebuffer(hksvPrebuffer)}
	c, v, a := h.supportedConfig()
	ct := parseTLV(c)
	if trig := ct.get(2); len(trig) != 8 || trig[0] != 3 {
		t.Errorf("triggers %x, want motion and doorbell", trig)
	}
	vc := parseTLV(parseTLV(v).get(1))
	// Three profiles, separated: 01 01 00 00 00 01 01 00 00 01 01 02.
	n := 0
	for _, it := range parseTLV(vc.get(2)) {
		if it.typ == 1 {
			n++
		}
	}
	if n != 3 {
		t.Errorf("%d profiles listed, want 3", n)
	}
	if len(a) == 0 {
		t.Error("no audio offer")
	}
}

// fakeFeed plays a clip forever, as a camera stream does.
func fakeFeed(stop <-chan struct{}) Feed {
	return func(camera string, choice int) (<-chan []byte, func(), bool) {
		if choice > 0 {
			return nil, nil, false
		}
		ch := make(chan []byte, 256)
		done := make(chan struct{})
		go func() {
			defer close(ch)
			for i := 0; ; i++ {
				us := uint32(i * 40000)
				var rec frames.Record
				if i%25 == 0 {
					rec = frames.Record{Kind: frames.KindKey, Codec: frames.CodecH264, Micros: us, Payload: annexB(bufSPS, bufPPS, []byte{0x65, byte(i)})}
				} else {
					rec = frames.Record{Kind: frames.KindInter, Codec: frames.CodecH264, Micros: us, Payload: annexB([]byte{0x41, byte(i)})}
				}
				select {
				case ch <- rec.Marshal():
				case <-done:
					return
				case <-stop:
					return
				}
				if i%16 == 0 {
					ch <- frames.Record{Kind: frames.KindAAC, Codec: frames.CodecAAC, Micros: us, Payload: adts([]byte{0x21, 0})}.Marshal()
				}
				time.Sleep(2 * time.Millisecond) // 20x real time
			}
		}()
		return ch, func() { close(done) }, true
	}
}

func TestHKSVRecordingEndToEnd(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	var shared [32]byte
	rand.Read(shared[:])
	dir := t.TempDir()
	cam := accessory.NewCamera(accessory.Info{Name: "Front"})
	h := attachHKSV(cam, nil, "front", dir, fakeFeed(stop), false, false, func(*http.Request) ([32]byte, bool) { return shared, true })
	defer h.stop()

	// The hub chooses a configuration and turns recording and sound on.
	if err := h.selectConfig(selectedTLV(1000)); err != nil {
		t.Fatal(err)
	}
	h.active.SetValue(1)
	h.audioActive.SetValue(1)
	h.save() // as a write from the hub does
	h.follow()

	// Data stream setup, as the hub writes it.
	salt := make([]byte, 32)
	rand.Read(salt)
	var req tlvWriter
	req.add(1, []byte{0})
	req.add(2, []byte{0})
	req.add(3, salt)
	resp, code := h.setupDataStream(base64.StdEncoding.EncodeToString(req.bytes()), &http.Request{})
	if code != 0 {
		t.Fatalf("setup refused: %d", code)
	}
	rb, _ := base64.StdEncoding.DecodeString(resp.(string))
	rt := parseTLV(rb)
	port := int(parseTLV(rt.get(2)).u16(1))
	toAcc, toCtl, _ := hdsKeys(shared, salt, rt.get(3))
	nc, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	hub, _ := newHDSConn(nc, toCtl, toAcc)
	defer hub.close()
	nc.SetDeadline(time.Now().Add(20 * time.Second))
	hub.send(hdsMessage{kind: hdsRequest, protocol: "control", topic: "hello", id: 1})
	if m, err := hub.next(); err != nil || m.topic != "hello" {
		t.Fatalf("hello: %+v %v", m, err)
	}

	// Let the prebuffer fill: 4 s of camera time is 200 ms here.
	time.Sleep(500 * time.Millisecond)
	hub.send(hdsMessage{kind: hdsRequest, protocol: "dataSend", topic: "open", id: 2,
		body: map[string]any{"target": "controller", "type": "ipcamera.recording", "streamId": int64(1), "reason": "motion"}})
	m, err := hub.next()
	if err != nil || m.topic != "open" || m.status != hdsOK {
		t.Fatalf("open: %+v %v", m, err)
	}
	// A second recording at once is refused as busy.
	hub.send(hdsMessage{kind: hdsRequest, protocol: "dataSend", topic: "open", id: 3,
		body: map[string]any{"target": "controller", "type": "ipcamera.recording", "streamId": int64(2)}})

	var file []byte
	var types []string
	busy := false
	for len(types) < 6 {
		m, err := hub.next()
		if err != nil {
			t.Fatal(err)
		}
		if m.kind == hdsResponse && m.id == 3 {
			busy = m.status == hdsProtocolError && m.body["status"] == int64(hdsReasonBusy)
			continue
		}
		if m.topic != "data" || m.body["streamId"] != int64(1) {
			t.Fatalf("unexpected %s/%s %v", m.protocol, m.topic, m.body)
		}
		pk := m.body["packets"].([]any)[0].(map[string]any)
		meta := pk["metadata"].(map[string]any)
		types = append(types, meta["dataType"].(string))
		if meta["dataSequenceNumber"] != int64(len(types)) {
			t.Errorf("packet %d has sequence number %v", len(types), meta["dataSequenceNumber"])
		}
		if meta["isLastDataChunk"] != true || meta["dataTotalSize"] != int64(len(pk["data"].([]byte))) {
			t.Errorf("chunk metadata %v", meta)
		}
		file = append(file, pk["data"].([]byte)...)
	}
	if !busy {
		t.Error("a second recording was not refused as busy")
	}
	if types[0] != "mediaInitialization" || types[1] != "mediaFragment" {
		t.Errorf("packets %v", types)
	}
	hub.sendEvent("dataSend", "close", map[string]any{"streamId": int64(1), "reason": int64(0)})

	path := filepath.Join(t.TempDir(), "rec.mp4")
	os.WriteFile(path, file, 0o644)
	tr, err := mp4read.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	if len(tr.Samples) < 100 || !tr.Samples[0].Key {
		t.Fatalf("%d samples, first key %v", len(tr.Samples), len(tr.Samples) > 0 && tr.Samples[0].Key)
	}
	if tr.Audio == nil {
		t.Error("recording has no sound")
	}

	// The stream is freed once the hub closes it.
	deadline := time.Now().Add(2 * time.Second)
	for h.recordingStream() != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.recordingStream() != nil {
		t.Error("the stream was not released after close")
	}

	// The choice survives a restart.
	h2 := attachHKSV(accessory.NewCamera(accessory.Info{Name: "Front"}), nil, "front", dir, nil, false, false, nil)
	if h2.cfg == nil || h2.active.Value() != 1 || h2.audioActive.Value() != 1 {
		t.Errorf("state not restored: cfg %v active %d", h2.cfg, h2.active.Value())
	}
	if !bytes.Equal(h2.selected, selectedTLV(1000)) {
		t.Error("selected configuration not restored")
	}
}

func TestHKSVRefusesWhenOff(t *testing.T) {
	cam := accessory.NewCamera(accessory.Info{Name: "Front"})
	h := attachHKSV(cam, nil, "front", t.TempDir(), nil, false, false, nil)
	defer h.stop()
	// No configuration chosen: open is refused as not allowed.
	srvSide, hubSide := net.Pipe()
	defer srvSide.Close()
	defer hubSide.Close()
	key := make([]byte, 32)
	a, _ := newHDSConn(srvSide, key, key)
	b, _ := newHDSConn(hubSide, key, key)
	go h.open(a, 5, map[string]any{"target": "controller", "type": "ipcamera.recording", "streamId": int64(1)})
	got, err := b.next()
	if err != nil {
		t.Fatal(err)
	}
	if got.status != hdsProtocolError || got.body["status"] != int64(hdsReasonNotAllow) {
		t.Errorf("open answered %+v", got)
	}
}

// A standalone camera gets its own server on a fixed port and leaves the
// bridge; its HKSV takes its keys from its own server.
func TestStandaloneCamera(t *testing.T) {
	dir := t.TempDir()
	b, err := New(Options{Dir: dir, Port: 50000, Cameras: []Camera{
		{Name: "office"},
		{Name: "frontdoor", Motion: true, Doorbell: true, HKSV: true, Standalone: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, h := range b.hksv {
			h.stop()
		}
	}()
	if len(b.alone) != 1 || b.alone[0].name != "frontdoor" {
		t.Fatalf("standalone %v", b.alone)
	}
	ids, _ := accessoryIDs(dir, []string{"frontdoor", "office"})
	if want := 50000 + int(ids["frontdoor"]) - 1; b.alone[0].port != want {
		t.Errorf("port %d, want %d", b.alone[0].port, want)
	}
	if len(b.hksv) != 1 {
		t.Fatalf("%d HKSV cameras", len(b.hksv))
	}
	if _, err := os.Stat(filepath.Join(dir, "standalone", "frontdoor")); err != nil {
		t.Error(err)
	}
}

// A recording camera's stream management has Active, which the Home app
// writes for "Stream & Allow Recording", and its motion sensor has
// StatusActive and is linked from the recording service.
func TestHKSVAddsStreamActiveAndLinksTheSensor(t *testing.T) {
	cam := accessory.NewCamera(accessory.Info{Name: "Front"})
	ms := service.NewMotionSensor()
	cam.AddS(ms.S)
	h := attachHKSV(cam, ms, "front", t.TempDir(), nil, false, false, nil)
	if c := cam.StreamManagement1.C(characteristic.TypeActive); c == nil || c.Value() != 1 {
		t.Fatalf("stream management Active: %v", c)
	}
	if ms.S.C(characteristic.TypeStatusActive) == nil {
		t.Fatal("the motion sensor has no StatusActive")
	}
	linked := false
	for _, l := range h.rm.S.Linked {
		linked = linked || l == ms.S
	}
	if !linked {
		t.Fatal("the recording service does not link the motion sensor")
	}
	h.cameraActive.SetValue(0)
	h.follow()
	if ms.S.C(characteristic.TypeStatusActive).Value() != false {
		t.Fatal("StatusActive does not follow HomeKitCameraActive")
	}
}

// Stills follow the Home app's camera switch and its snapshot switches.
func TestSnapshotsFollowTheHomeAppSwitches(t *testing.T) {
	h := attachHKSV(accessory.NewCamera(accessory.Info{Name: "Front"}), nil, "front", t.TempDir(), nil, false, false, nil)
	periodic, event := 0, 1
	for _, c := range []struct {
		camera, events, periodicOn int
		reason                     *int
		refused                    bool
	}{
		{1, 1, 1, nil, false},
		{1, 1, 1, &periodic, false},
		{0, 1, 1, nil, true},
		{1, 1, 0, &periodic, true},
		{1, 1, 0, &event, false},
		{1, 0, 1, &event, true},
		{1, 0, 1, &periodic, false},
		{1, 0, 1, nil, true},
	} {
		h.cameraActive.SetValue(c.camera)
		h.events.SetValue(c.events)
		h.periodic.SetValue(c.periodicOn)
		if why := h.snapshotRefused(c.reason); (why != "") != c.refused {
			t.Errorf("%+v: refused %q", c, why)
		}
	}
}
