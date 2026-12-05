package homekit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/brutella/hap/accessory"
	"github.com/brutella/hap/characteristic"
	"github.com/brutella/hap/service"

	"github.com/VoltTech21/reostream/internal/frames"
)

// HomeKit Secure Video. A camera with it gets three more services: Camera
// Recording Management (what it can record, and the hub's choice), Camera
// Operating Mode (the Home app's camera on/off switches) and Data Stream
// Transport Management, through which the hub opens a HomeKit Data Stream
// (hds.go). When the camera's motion sensor or doorbell fires, the hub opens
// a dataSend stream and reostream sends the prebuffer and then the live
// stream as fragmented MP4 until the hub closes it.
//
// HAP-NodeJS's RecordingManagement (Apache-2.0) was the reference for the
// TLV layouts and the dataSend flow; the code here is reostream's own.

const (
	typeCameraOperatingMode           = "21A"
	typeDataStreamTransportManagement = "129"

	typeSupportedDataStreamTransport = "130"
	typeSetupDataStreamTransport     = "131"
	typeVersion                      = "37"
	typeEventSnapshotsActive         = "223"
	typeHomeKitCameraActive          = "21B"
	typePeriodicSnapshotsActive      = "225"
	typeRecordingAudioActive         = "226"
)

const (
	// hksvPrebuffer is the prebuffer offered to the hub, and what is kept.
	hksvPrebuffer = 4 * time.Second
	// hksv3Prebuffer is HKSV3's.
	hksv3Prebuffer = 8 * time.Second
	// hksvFragment is the fragment length offered.
	hksvFragment = 4 * time.Second
	// hksvChunk is the most data one dataSend event carries.
	hksvChunk = 0x40000
	// hksvMaxRecording ends a recording the hub never closes.
	hksvMaxRecording = 30 * time.Minute
	// hksvFeedRetry is the wait before the prebuffer subscribes again
	// after its stream ended.
	hksvFeedRetry = 5 * time.Second
)

// hksvState is what survives a restart, in <dir>/hksv-<camera>.json: the
// hub writes the recording configuration once, when the camera is set to
// record, and expects it kept.
type hksvState struct {
	// Supported is a hash of the configuration offered when Selected was
	// chosen: a different offer makes the old choice void.
	Supported      string
	Selected       string // base64 TLV
	Active         int
	AudioActive    int
	CameraActive   int
	EventSnapshots int
	Periodic       int
	// StreamActive is the Active the Home app sets on the camera's
	// stream management; a missing one (state from before it) is on.
	StreamActive *int `json:",omitempty"`
	// V3 is HKSV3's switches (hksv3.go).
	V3 hksv3State
}

// hksvConfig is the part of the hub's selected configuration used here.
type hksvConfig struct {
	prebuffer time.Duration
	fragment  time.Duration
	audioRate int // the sample rate the hub chose; 0 for none
}

type hksvCamera struct {
	name      string
	path      string
	feed      Feed
	sharedKey func(*http.Request) ([32]byte, bool)
	doorbell  bool
	v3        *hksv3 // HomeKit Secure Video 3's half; nil on legacy
	legacy    bool   // legacy HKSV: H.264 recorded before H.265
	dsm       *service.S

	rm           *service.CameraRecordingManagement
	active       *characteristic.Int
	audioActive  *characteristic.Int
	cameraActive *characteristic.Int
	events       *characteristic.Int
	periodic     *characteristic.Int
	streamActive *characteristic.Int
	sensor       *characteristic.Bool // the motion sensor's StatusActive; nil without one
	hds          *hdsServer
	buf          *prebuffer

	mu        sync.Mutex
	supported string
	selected  []byte
	cfg       *hksvConfig
	lastSetup []byte
	stream    *hksvStream
	feedStop  context.CancelFunc
	stopped   bool
}

// attachHKSV adds the recording services to cam. motion is the camera's
// motion sensor, nil without one.
//
// Two things HAP-NodeJS does for a recording camera that the Home app
// relies on: the stream management service gets an Active characteristic,
// which "Stream & Allow Recording" writes (without it the Home app says
// the setting could not be updated, 12-05), and the motion sensor gets
// StatusActive, mirroring HomeKitCameraActive, and is linked from the
// recording service so the hub knows which sensor triggers it.
//
// v3 offers HKSV3's usual configuration (an 8 second prebuffer; H.264
// Main at 720p and 1080p), which attachHKSV3 then builds on.
func attachHKSV(cam *accessory.Camera, motion *service.MotionSensor, name, dir string, feed Feed, doorbell, v3 bool, sharedKey func(*http.Request) ([32]byte, bool)) *hksvCamera {
	prebuf := hksvPrebuffer
	if v3 {
		prebuf = hksv3Prebuffer
	}
	h := &hksvCamera{
		name:      name,
		path:      filepath.Join(dir, "hksv-"+safeFileName(name)+".json"),
		feed:      feed,
		sharedKey: sharedKey,
		doorbell:  doorbell,
		hds:       newHDSServer(name),
		buf:       newPrebuffer(prebuf),
		legacy:    !v3,
	}

	// Data Stream Transport Management.
	dsm := service.New(typeDataStreamTransportManagement)
	h.dsm = dsm
	sup := characteristic.NewBytes(typeSupportedDataStreamTransport)
	sup.Permissions = []string{characteristic.PermissionRead}
	var t tlvWriter
	var inner tlvWriter
	inner.add(1, []byte{0}) // transport type: HomeKit Data Stream over TCP
	t.add(1, inner.bytes())
	sup.SetValue(t.bytes())
	setup := characteristic.NewBytes(typeSetupDataStreamTransport)
	setup.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionWrite, characteristic.PermissionWriteResponse}
	setup.SetValue(nil)
	setup.SetValueRequestFunc = h.setupDataStream
	setup.ValueRequestFunc = func(*http.Request) (interface{}, int) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return base64.StdEncoding.EncodeToString(h.lastSetup), 0
	}
	ver := characteristic.NewString(typeVersion)
	ver.Permissions = []string{characteristic.PermissionRead}
	ver.SetValue("1.0")
	dsm.AddC(sup.C)
	dsm.AddC(setup.C)
	dsm.AddC(ver.C)

	// Camera Recording Management.
	h.rm = service.NewCameraRecordingManagement()
	sc, sv, sa := h.supportedConfig()
	h.rm.SupportedCameraRecordingConfiguration.SetValue(sc)
	h.rm.SupportedVideoRecordingConfiguration.SetValue(sv)
	h.rm.SupportedAudioRecordingConfiguration.SetValue(sa)
	sum := sha256.Sum256(bytes.Join([][]byte{sc, sv, sa}, nil))
	h.supported = hex.EncodeToString(sum[:])
	h.rm.SelectedCameraRecordingConfiguration.ValueRequestFunc = func(*http.Request) (interface{}, int) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.selected == nil {
			return nil, -70402
		}
		return base64.StdEncoding.EncodeToString(h.selected), 0
	}
	h.rm.SelectedCameraRecordingConfiguration.SetValueRequestFunc = func(v interface{}, r *http.Request) (interface{}, int) {
		b, err := tlvValue(v)
		if err == nil {
			err = h.selectConfig(b)
		}
		if err != nil {
			log.Printf("homekit: %s: recording configuration: %v", name, err)
			return nil, -70410
		}
		return nil, 0
	}
	h.active = characteristic.NewActive().Int
	h.audioActive = uint8Char(typeRecordingAudioActive)
	h.audioActive.Permissions = append(h.audioActive.Permissions, characteristic.PermissionTimedWrite)
	h.rm.AddC(h.active.C)
	h.rm.AddC(h.audioActive.C)
	h.rm.AddS(dsm)

	// Camera Operating Mode.
	om := service.New(typeCameraOperatingMode)
	h.events = uint8Char(typeEventSnapshotsActive)
	h.cameraActive = uint8Char(typeHomeKitCameraActive)
	h.periodic = uint8Char(typePeriodicSnapshotsActive)
	om.AddC(h.events.C)
	om.AddC(h.cameraActive.C)
	om.AddC(h.periodic.C)

	// Restore what the hub chose before a restart.
	st := h.load()
	if st.Supported == h.supported && st.Selected != "" {
		if b, err := base64.StdEncoding.DecodeString(st.Selected); err == nil {
			if cfg, err := parseSelected(b); err == nil {
				h.selected, h.cfg = b, cfg
			}
		}
	}
	h.active.SetValue(st.Active)
	h.audioActive.SetValue(st.AudioActive)
	h.cameraActive.SetValue(st.CameraActive)
	h.events.SetValue(st.EventSnapshots)
	h.periodic.SetValue(st.Periodic)
	for _, c := range []*characteristic.Int{h.active, h.audioActive, h.cameraActive, h.events, h.periodic} {
		c.OnValueRemoteUpdate(func(int) {
			h.save()
			h.follow()
		})
	}

	h.hds.onRequest("dataSend", "open", h.open)
	h.hds.onEvent("dataSend", "close", h.closeEvent)
	h.hds.onEvent("dataSend", "ack", h.closeEvent)

	// HKSV3 has no legacy stream management to put Active on.
	if !v3 {
		h.streamActive = characteristic.NewActive().Int
		h.streamActive.SetValue(1)
		if st.StreamActive != nil {
			h.streamActive.SetValue(*st.StreamActive)
		}
		h.streamActive.OnValueRemoteUpdate(func(v int) {
			log.Printf("homekit: %s: the Home app turned streaming %s", name, map[bool]string{true: "on", false: "off"}[v == 1])
			h.save()
		})
		cam.StreamManagement1.AddC(h.streamActive.C)
	}
	if motion != nil {
		sa := characteristic.NewStatusActive()
		sa.SetValue(h.cameraActive.Value() == 1)
		motion.AddC(sa.C)
		h.sensor = sa.Bool
		h.rm.AddS(motion.S)
	}

	cam.AddS(dsm)
	cam.AddS(h.rm.S)
	cam.AddS(om)
	return h
}

func uint8Char(typ string) *characteristic.Int {
	c := characteristic.NewInt(typ)
	c.Format = characteristic.FormatUInt8
	c.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionWrite, characteristic.PermissionEvents}
	c.MinVal, c.MaxVal, c.StepVal = 0, 1, 1
	c.SetValue(1)
	return c
}

func safeFileName(s string) string {
	var b []byte
	for _, r := range []byte(s) {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b = append(b, r)
		} else {
			b = append(b, '_')
		}
	}
	return string(b)
}

func (h *hksvCamera) load() hksvState {
	st := hksvState{Active: 0, AudioActive: 0, CameraActive: 1, EventSnapshots: 1, Periodic: 1, V3: hksv3State{GlobalActive: 1}}
	if b, err := os.ReadFile(h.path); err == nil {
		json.Unmarshal(b, &st)
	}
	return st
}

// snapshotRefused says why a still is not to be given, "" when it is: the
// Home app's camera switch and its two snapshot switches, the way HAP-NodeJS
// applies them. A request with no reason is someone looking, unless a
// switch is off, when the hub has to say.
func (h *hksvCamera) snapshotRefused(reason *int) string {
	switch {
	case h.cameraActive.Value() != 1:
		return "the camera is off in the Home app"
	case reason == nil && (h.events.Value() != 1 || h.periodic.Value() != 1):
		return "a snapshot switch is off and the request has no reason"
	case reason != nil && *reason == 0 && h.periodic.Value() != 1:
		return "periodic snapshots are off in the Home app"
	case reason != nil && *reason == 1 && h.events.Value() != 1:
		return "event snapshots are off in the Home app"
	}
	return ""
}

func (h *hksvCamera) save() {
	h.mu.Lock()
	st := hksvState{
		Supported:      h.supported,
		Active:         h.active.Value(),
		AudioActive:    h.audioActive.Value(),
		CameraActive:   h.cameraActive.Value(),
		EventSnapshots: h.events.Value(),
		Periodic:       h.periodic.Value(),
	}
	if h.streamActive != nil {
		v := h.streamActive.Value()
		st.StreamActive = &v
	}
	if h.v3 != nil {
		st.V3 = h.v3.state()
	}
	if h.selected != nil {
		st.Selected = base64.StdEncoding.EncodeToString(h.selected)
	}
	h.mu.Unlock()
	b, _ := json.MarshalIndent(st, "", "  ")
	if err := os.WriteFile(h.path, b, 0o600); err != nil {
		log.Printf("homekit: %s: %v", h.name, err)
	}
}

// recording reports whether the hub wants this camera recorded.
func (h *hksvCamera) recording() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.recordingLocked()
}

func (h *hksvCamera) recordingLocked() bool {
	return !h.stopped && h.cfg != nil && h.active.Value() == 1 && h.cameraActive.Value() == 1 &&
		(h.v3 == nil || h.v3.globalActive.Value() == 1)
}

// follow starts or stops the prebuffer's feed as recording turns on and
// off, and ends a recording the Home app has switched off.
func (h *hksvCamera) follow() {
	h.mu.Lock()
	defer h.mu.Unlock()
	on := h.recordingLocked()
	if h.sensor != nil {
		h.sensor.SetValue(h.cameraActive.Value() == 1)
	}
	switch {
	case on && h.feedStop == nil && h.feed != nil:
		ctx, cancel := context.WithCancel(context.Background())
		h.feedStop = cancel
		go h.runFeed(ctx)
		mode := "HomeKit Secure Video"
		if !h.legacy {
			mode = "HKSV3"
		}
		log.Printf("homekit: %s: %s on: buffering %s", h.name, mode, h.buf.keep)
	case !on && h.feedStop != nil:
		h.feedStop()
		h.feedStop = nil
		h.buf.reset()
		log.Printf("homekit: %s: HomeKit Secure Video off", h.name)
	}
	if !on && h.stream != nil {
		go h.stream.end(hdsReasonNotAllow)
	}
}

// stop ends everything, when the bridge stops.
func (h *hksvCamera) stop() {
	h.mu.Lock()
	h.stopped = true
	s := h.stream
	h.mu.Unlock()
	if s != nil {
		s.end(hdsReasonCancel)
	}
	h.follow()
	h.hds.stop()
}

// runFeed keeps the prebuffer filled, subscribing again when the stream
// ends. Legacy HKSV records the first H.264 stream the camera offers, or
// H.265 when it runs nothing else; HKSV3 records the first stream (the main
// one) whatever its codec.
func (h *hksvCamera) runFeed(ctx context.Context) {
	for ctx.Err() == nil {
		h.feedOnce(ctx)
		h.buf.reset()
		select {
		case <-ctx.Done():
		case <-time.After(hksvFeedRetry):
		}
	}
}

func (h *hksvCamera) feedOnce(ctx context.Context) {
	choice, hevcChoice := 0, -1
	records, cancel, ok := h.feed(h.name, choice)
	if !ok {
		return
	}
	defer func() { cancel() }()
	logged := false
	for {
		select {
		case <-ctx.Done():
			return
		case b, open := <-records:
			if !open {
				return
			}
			rec, err := frames.ReadRecord(bytes.NewReader(b))
			if err != nil {
				continue
			}
			if rec.Codec == frames.CodecH265 && h.legacy && choice != hevcChoice {
				cancel()
				if hevcChoice < 0 {
					hevcChoice = choice
				}
				choice++
				if records, cancel, ok = h.feed(h.name, choice); !ok {
					// Nothing but H.265: record that.
					choice = hevcChoice
					if records, cancel, ok = h.feed(h.name, choice); !ok {
						cancel = func() {}
						return
					}
				}
				h.buf.reset()
				continue
			}
			if !logged && (rec.Kind == frames.KindKey || rec.Kind == frames.KindInter) {
				logged = true
				codec := "H.264"
				if rec.Codec == frames.CodecH265 {
					codec = "H.265"
				}
				log.Printf("homekit: %s: buffering %s for HomeKit Secure Video", h.name, codec)
			}
			h.buf.add(rec)
		}
	}
}

// supportedConfig is the offer: H.264 in fragmented MP4 with a 4 second
// prebuffer and 4 second fragments, triggered by motion and, on a
// doorbell, a press; AAC-LC sound at 16 kHz mono.
//
// The camera's own stream goes out as it is, whatever resolution the hub
// picks: the resolutions here are those Reolink streams commonly run at.
func (h *hksvCamera) supportedConfig() (cam, video, audio []byte) {
	triggers := uint64(1) // motion
	if h.doorbell {
		triggers |= 2
	}
	var params tlvWriter
	params.add(1, le32(uint32(hksvFragment.Milliseconds())))
	var container tlvWriter
	container.add(1, []byte{0}) // fragmented MP4
	container.add(2, params.bytes())
	var c tlvWriter
	c.add(1, le32(uint32(h.buf.keep.Milliseconds())))
	c.add(2, binary.LittleEndian.AppendUint64(nil, triggers))
	c.add(3, container.bytes())

	var vp tlvWriter
	profiles := [][]byte{{0}, {1}, {2}} // baseline, main, high
	sizes := [][3]int{{1920, 1080, 30}, {1280, 720, 30}, {640, 480, 30}, {640, 360, 30}, {2560, 1440, 30}, {1920, 1080, 15}, {1280, 720, 15}}
	if !h.legacy {
		// HKSV3's usual offer. The hub reads it as a menu only:
		// the camera's own stream goes, H.265 included.
		profiles = [][]byte{{1}}
		sizes = [][3]int{{1280, 720, 30}, {1920, 1080, 30}}
	}
	vp.addList(1, profiles)
	vp.addList(2, [][]byte{{0}, {1}, {2}}) // levels 3.1, 3.2, 4
	var res [][]byte
	for _, r := range sizes {
		var a tlvWriter
		a.add(1, le16(r[0]))
		a.add(2, le16(r[1]))
		a.add(3, []byte{byte(r[2])})
		res = append(res, a.bytes())
	}
	var vc tlvWriter
	vc.add(1, []byte{0}) // H.264
	vc.add(2, vp.bytes())
	vc.addList(3, res)
	var v tlvWriter
	v.add(1, vc.bytes())

	var ap tlvWriter
	ap.add(1, []byte{1}) // mono
	ap.add(2, []byte{0}) // variable bitrate
	ap.add(3, []byte{1}) // 16 kHz
	var ac tlvWriter
	ac.add(1, []byte{0}) // AAC-LC
	ac.add(2, ap.bytes())
	var a tlvWriter
	a.add(1, ac.bytes())
	return c.bytes(), v.bytes(), a.bytes()
}

var hksvRates = map[byte]int{0: 8000, 1: 16000, 2: 24000, 3: 32000, 4: 44100, 5: 48000}

// parseSelected reads the hub's SelectedCameraRecordingConfiguration.
func parseSelected(b []byte) (*hksvConfig, error) {
	t := parseTLV(b)
	rec := parseTLV(t.get(1))
	if rec == nil {
		return nil, errors.New("no recording configuration")
	}
	cfg := &hksvConfig{prebuffer: hksvPrebuffer, fragment: hksvFragment}
	if v := rec.get(1); len(v) >= 4 {
		cfg.prebuffer = time.Duration(binary.LittleEndian.Uint32(v)) * time.Millisecond
	}
	cont := parseTLV(rec.get(3))
	if ct := cont.get(1); len(ct) > 0 && ct[0] != 0 {
		return nil, fmt.Errorf("container type %d, not fragmented MP4", ct[0])
	}
	if v := parseTLV(cont.get(2)).get(1); len(v) >= 4 {
		cfg.fragment = time.Duration(binary.LittleEndian.Uint32(v)) * time.Millisecond
	}
	video := parseTLV(t.get(2))
	if c := video.get(1); len(c) > 0 && c[0] != 0 {
		return nil, fmt.Errorf("video codec %d, not H.264", c[0])
	}
	audio := parseTLV(t.get(3))
	if c := audio.get(1); len(c) > 0 && c[0] == 0 {
		cfg.audioRate = hksvRates[parseTLV(audio.get(2)).byte(3)]
	}
	if cfg.fragment < time.Second || cfg.fragment > 30*time.Second {
		cfg.fragment = hksvFragment
	}
	if cfg.prebuffer < 0 || cfg.prebuffer > 30*time.Second {
		cfg.prebuffer = hksvPrebuffer
	}
	return cfg, nil
}

func (h *hksvCamera) selectConfig(b []byte) error {
	cfg, err := parseSelected(b)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.selected, h.cfg = append([]byte(nil), b...), cfg
	h.mu.Unlock()
	log.Printf("homekit: %s: the hub chose %s fragments, a %s prebuffer, sound at %d Hz", h.name, cfg.fragment, cfg.prebuffer, cfg.audioRate)
	h.save()
	h.follow()
	return nil
}

// setupDataStream answers the hub's SetupDataStreamTransport write.
func (h *hksvCamera) setupDataStream(v interface{}, r *http.Request) (interface{}, int) {
	b, err := tlvValue(v)
	if err != nil {
		return nil, -70410
	}
	t := parseTLV(b)
	if t.byte(1) != 0 || t.byte(2) != 0 {
		log.Printf("homekit: %s: data stream setup with command %d, transport %d", h.name, t.byte(1), t.byte(2))
		return nil, -70410
	}
	shared, ok := h.sharedKey(r)
	if !ok {
		return nil, -70401
	}
	port, salt, err := h.hds.prepare(shared, t.get(3))
	if err != nil {
		log.Printf("homekit: %s: data stream setup: %v", h.name, err)
		return nil, -70402
	}
	var tp tlvWriter
	tp.add(1, le16(port))
	var w tlvWriter
	w.add(1, []byte{0})
	w.add(2, tp.bytes())
	h.mu.Lock()
	h.lastSetup = append([]byte(nil), w.bytes()...)
	h.mu.Unlock()
	w.add(3, salt)
	return base64.StdEncoding.EncodeToString(w.bytes()), 0
}

// open answers the hub's dataSend open: a recording starts.
func (h *hksvCamera) open(c *hdsConn, id int64, body map[string]any) {
	streamID, _ := body["streamId"].(int64)
	reason, _ := body["reason"].(string)
	refuse := func(why int, msg string) {
		log.Printf("homekit: %s: recording refused: %s", h.name, msg)
		c.sendResponse("dataSend", "open", id, hdsProtocolError, map[string]any{"status": int64(why)})
	}
	if body["target"] != "controller" || body["type"] != "ipcamera.recording" {
		refuse(hdsReasonFailure, fmt.Sprintf("unexpected %v to %v", body["type"], body["target"]))
		return
	}
	h.mu.Lock()
	switch {
	case !h.recordingLocked():
		h.mu.Unlock()
		refuse(hdsReasonNotAllow, "recording is off")
		return
	case h.stream != nil:
		h.mu.Unlock()
		refuse(hdsReasonBusy, "another recording is under way")
		return
	}
	cfg := *h.cfg
	withAudio := h.audioActive.Value() == 1 && cfg.audioRate != 0
	s := &hksvStream{cam: h, conn: c, id: streamID, cfg: cfg, audio: withAudio, done: make(chan struct{})}
	h.stream = s
	h.mu.Unlock()
	if err := c.sendResponse("dataSend", "open", id, hdsOK, map[string]any{"status": int64(hdsOK)}); err != nil {
		s.finish()
		return
	}
	log.Printf("homekit: %s: recording to the hub (%s)", h.name, reason)
	go s.run()
}

func (h *hksvCamera) recordingStream() *hksvStream {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stream
}

// closeEvent is the hub's dataSend close or ack: it has what it wants.
func (h *hksvCamera) closeEvent(c *hdsConn, body map[string]any) {
	id, _ := body["streamId"].(int64)
	h.mu.Lock()
	s := h.stream
	h.mu.Unlock()
	if s != nil && s.conn == c && s.id == id {
		s.stop()
	}
}

// hksvStream is one recording going to the hub.
type hksvStream struct {
	cam   *hksvCamera
	conn  *hdsConn
	id    int64
	cfg   hksvConfig
	audio bool

	once  sync.Once
	done  chan struct{}
	ended sync.Once
}

// stop ends the stream quietly: the hub closed it.
func (s *hksvStream) stop() { s.once.Do(func() { close(s.done) }) }

// end ends the stream and tells the hub why.
func (s *hksvStream) end(reason int) {
	s.ended.Do(func() {
		s.conn.sendEvent("dataSend", "close", map[string]any{"streamId": s.id, "reason": int64(reason)})
	})
	s.stop()
}

func (s *hksvStream) finish() {
	s.cam.mu.Lock()
	if s.cam.stream == s {
		s.cam.stream = nil
	}
	s.cam.mu.Unlock()
}

func (s *hksvStream) run() {
	defer s.finish()
	started := time.Now()
	sent, err := s.send()
	why := "the hub closed it"
	switch {
	case err != nil:
		why = err.Error()
		s.end(hdsReasonFailure)
	case time.Since(started) >= hksvMaxRecording:
		why = "it ran too long"
	}
	log.Printf("homekit: %s: recording ended after %s, %d fragments: %s", s.cam.name, time.Since(started).Round(time.Second), sent, why)
}

// send streams the init segment, the prebuffer and live fragments until
// the stream ends; it returns the fragments sent.
func (s *hksvStream) send() (int, error) {
	var (
		info   trackInfo
		past   []*gop
		next   <-chan *gop
		cancel func()
		ok     bool
	)
	// A recording asked for just as buffering began waits for the first
	// GOP rather than failing.
	for wait := time.Now(); ; {
		if info, past, next, cancel, ok = s.cam.buf.subscribe(s.cfg.prebuffer); ok {
			break
		}
		if time.Since(wait) > 10*time.Second {
			return 0, errors.New("nothing buffered from the camera")
		}
		select {
		case <-s.done:
			return 0, nil
		case <-s.conn.done():
			return 0, nil
		case <-time.After(200 * time.Millisecond):
		}
	}
	defer cancel()
	withAudio := s.audio && info.asc != nil && info.rate == s.cfg.audioRate
	init, err := info.init(withAudio)
	if err != nil {
		return 0, err
	}
	seq := int64(1)
	if err := s.packet(init, "mediaInitialization", seq); err != nil {
		return 0, err
	}
	f := &fragmenter{length: s.cfg.fragment, withAudio: withAudio, rate: info.rate, hevc: info.vps != nil}
	sent := 0
	push := func(g *gop) error {
		b, err := f.push(g)
		if err != nil || b == nil {
			return err
		}
		seq++
		sent++
		return s.packet(b, "mediaFragment", seq)
	}
	for _, g := range past {
		if err := push(g); err != nil {
			return sent, err
		}
	}
	// What the prebuffer held goes out at once, even if short of a full
	// fragment, so the hub has the moments before the trigger promptly.
	if b, err := f.flush(); err != nil {
		return sent, err
	} else if b != nil {
		seq++
		sent++
		if err := s.packet(b, "mediaFragment", seq); err != nil {
			return sent, err
		}
	}
	limit := time.NewTimer(hksvMaxRecording)
	defer limit.Stop()
	for {
		select {
		case <-s.done:
			return sent, nil
		case <-s.conn.done():
			return sent, nil
		case <-limit.C:
			s.end(hdsReasonNormal)
			return sent, nil
		case g, open := <-next:
			if !open {
				return sent, errors.New("the camera stream ended")
			}
			if err := push(g); err != nil {
				return sent, err
			}
		}
	}
}

// packet sends one init segment or fragment, in chunks.
func (s *hksvStream) packet(data []byte, kind string, seq int64) error {
	for chunk, off := int64(1), 0; off < len(data); chunk++ {
		n := min(len(data)-off, hksvChunk)
		meta := map[string]any{
			"dataType":                kind,
			"dataSequenceNumber":      seq,
			"dataChunkSequenceNumber": chunk,
			"isLastDataChunk":         off+n >= len(data),
		}
		if chunk == 1 {
			meta["dataTotalSize"] = int64(len(data))
		}
		ev := map[string]any{
			"streamId": s.id,
			"packets":  []any{map[string]any{"data": data[off : off+n], "metadata": meta}},
		}
		select {
		case <-s.done:
			return nil
		default:
		}
		if err := s.conn.sendEvent("dataSend", "data", ev); err != nil {
			return err
		}
		off += n
	}
	return nil
}
