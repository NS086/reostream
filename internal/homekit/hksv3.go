package homekit

import (
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/brutella/hap/accessory"
	"github.com/brutella/hap/characteristic"
	"github.com/brutella/hap/service"
)

// HomeKit Secure Video 3: the newer service set Apple's own cameras use,
// which iOS and tvOS 26 and later want before they record some third party
// cameras, and which plays H.265. A camera with it has, beside the legacy
// recording services (hksv.go, unchanged: recordings still go over a
// HomeKit Data Stream as fragmented MP4):
//
//   - Camera Capabilities: the sensor and the video streams it offers;
//   - Camera Global Operating Mode: the Home app's camera and streaming
//     switches;
//   - Camera Motion Zones: zones the Home app draws, kept and handed back;
//   - Camera Multi-Tier RTP Stream Management: live view, in place of the
//     legacy RTP stream management, H.265 over SRTP with Opus sound;
//   - Camera WebRTC Stream Management: remote viewing over WebRTC, which
//     reostream does not do yet; it says so, and the Home app keeps to RTP
//     through the home hub.
//
// The service and characteristic types, the TLV layouts and the order of
// things are from an MIT-licensed fork of HAP-NodeJS, read as a
// reference: the code here is reostream's own.

const (
	typeCameraCapabilities           = "8010"
	typeCameraCapabilitiesConfig     = "8011"
	typeCameraMotionZones            = "8021"
	typeCameraZones                  = "8022"
	typeMultiTierRTPStreamManagement = "8031"
	typeCameraGlobalOperatingMode    = "8032"
	typeWebRTCStreamManagement       = "8033"
	typeStreamingEnabled             = "8041"
	typeSupportedVideoStreamTiers    = "8043"
	typeSupportedAudioStreamTiers    = "8044"
	typeRTPStreamingControl          = "8045"
	typeWebRTCSolicitOffer           = "8053"
	typeWebRTCProvideAnswer          = "8054"
	typeWebRTCStreamingControl       = "8056"
	typeWebRTCActiveSessions         = "8057"
	typeWebRTCReoffer                = "8058"
	typeWebRTCSupportedVideoTiers    = "8059"
	typeWebRTCSupportedAudioTiers    = "805A"
	typeSensorUUID                   = "805B"
	typeWebRTCUpdateSession          = "805C"
	typeContributingSensors          = "8086"
	typeMotionEnabled                = "8087"
	typeThirdPartyCameraActive       = "21C"
	typeCameraOperatingModeIndicator = "21D"
	typeSetupEndpoints               = "118"
	typeSupportedRTPConfiguration    = "116"

	// capabilitiesVersion is the Version of Camera Capabilities and Motion
	// Zones.
	capabilitiesVersion = "17.99"

	// The live view's RTP payload types and packet size: a 1200 byte UDP
	// payload with the SRTP tag in it.
	tierVideoPT  = 99
	tierAudioPT  = 110
	tierMTU      = 1200
	tierOpusRate = 48000

	codecTierH265 = 2
	codecTierOpus = 3
)

// videoTier is one stream the Home app may ask for. reostream sends the
// camera's H.265 stream as it is whatever tier is asked for, as legacy live
// view does with H.264.
type videoTier struct {
	id                uint32
	quality           byte // 1 highest, 2 high, 3 medium, 4 low
	width, height     int
	fps               byte
	avgKbps, peakKbps uint32
}

// videoTiers are the tiers offered for a 16:9 4K sensor: Reolink main streams run at 4K, 2K or 1080p, so the Home app's
// pick names a size, not what arrives.
var videoTiers = []videoTier{
	{1, 2, 3840, 2160, 30, 4500, 5000},
	{2, 3, 1920, 1080, 30, 1700, 1800},
	{3, 4, 640, 360, 30, 180, 190},
}

// hksv3 is the HKSV3 half of one camera.
type hksv3 struct {
	rec    *hksvCamera
	live   *liveCamera
	sensor [16]byte

	globalActive   *characteristic.Int
	globalStream   *characteristic.Bool
	indicator      *characteristic.Bool
	rtpStream      *characteristic.Bool
	webrtcStream   *characteristic.Bool
	statusActive   *characteristic.Bool
	zonesActive    *characteristic.Int
	zones          *characteristic.Bytes
	motionEnabled  *characteristic.Bool
	contributing   *characteristic.Bytes
	lastRTPControl []byte
}

// stableUUID is a name based UUID: the same camera gets the same sensor
// and tier identifiers at every start.
func stableUUID(name string) [16]byte {
	sum := sha1.Sum([]byte(name))
	var u [16]byte
	copy(u[:], sum[:16])
	u[6] = u[6]&0x0f | 0x50 // version 5
	u[8] = u[8]&0x3f | 0x80
	return u
}

// attachHKSV3 turns cam into an HKSV3 camera: it takes the legacy stream
// management and camera control services off, and adds the services above.
// rec is the camera's recording half, from attachHKSV; motion its motion
// sensor, nil without one.
func attachHKSV3(cam *accessory.Camera, rec *hksvCamera, motion *service.MotionSensor, lc *liveCamera) *hksv3 {
	keep := cam.A.Ss[:0]
	for _, s := range cam.A.Ss {
		if s != cam.StreamManagement1.S && s != cam.Control.S {
			keep = append(keep, s)
		}
	}
	cam.A.Ss = keep

	v := &hksv3{rec: rec, live: lc, sensor: stableUUID("reostream:" + rec.name + ":sensor")}
	st := rec.load()
	rec.v3 = v

	// Camera Capabilities.
	caps := service.New(typeCameraCapabilities)
	cc := characteristic.NewBytes(typeCameraCapabilitiesConfig)
	cc.Permissions = []string{characteristic.PermissionRead}
	cc.SetValue(v.capabilities())
	caps.AddC(cc.C)
	caps.AddC(readString(typeVersion, capabilitiesVersion).C)

	// Camera Global Operating Mode.
	gom := service.New(typeCameraGlobalOperatingMode)
	v.indicator = boolChar(typeCameraOperatingModeIndicator, st.V3.Indicator, true)
	v.globalActive = uint8Char(typeHomeKitCameraActive)
	v.globalActive.SetValue(st.V3.GlobalActive)
	v.globalStream = boolChar(typeStreamingEnabled, st.V3.GlobalStreaming, true)
	third := characteristic.NewInt(typeThirdPartyCameraActive)
	third.Format = characteristic.FormatUInt8
	third.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionEvents}
	third.MinVal, third.MaxVal, third.StepVal = 0, 1, 1
	third.SetValue(1)
	gom.AddC(v.indicator.C)
	gom.AddC(v.globalActive.C)
	gom.AddC(v.globalStream.C)
	gom.AddC(third.C)

	// Camera Motion Zones.
	mz := service.New(typeCameraMotionZones)
	v.zonesActive = characteristic.NewActive().Int
	v.zonesActive.SetValue(st.V3.ZonesActive)
	v.zones = characteristic.NewBytes(typeCameraZones)
	v.zones.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionWrite}
	if z, err := base64.StdEncoding.DecodeString(st.V3.Zones); err == nil {
		v.zones.SetValue(z)
	} else {
		v.zones.SetValue(nil)
	}
	mz.AddC(v.zonesActive.C)
	mz.AddC(v.zones.C)
	mz.AddC(readString(typeVersion, capabilitiesVersion).C)

	// Camera Multi-Tier RTP Stream Management.
	mt := service.New(typeMultiTierRTPStreamManagement)
	ctl := characteristic.NewBytes(typeRTPStreamingControl)
	ctl.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionWrite, characteristic.PermissionWriteResponse}
	ctl.SetValue(nil)
	ctl.SetValueRequestFunc = v.rtpControlWrite
	ctl.ValueRequestFunc = func(*http.Request) (interface{}, int) {
		v.rec.mu.Lock()
		defer v.rec.mu.Unlock()
		return base64.StdEncoding.EncodeToString(v.lastRTPControl), 0
	}
	setup := characteristic.NewBytes(typeSetupEndpoints)
	setup.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionWrite}
	setup.SetValue(nil)
	setup.SetValueRequestFunc = func(val interface{}, r *http.Request) (interface{}, int) {
		b, err := tlvValue(val)
		if err == nil {
			err = lc.setupEndpoints(b, requestIP(r))
		}
		if err != nil {
			log.Printf("homekit: %s: HKSV3 stream setup: %v", rec.name, err)
			return nil, -70402
		}
		return nil, 0
	}
	setup.ValueRequestFunc = func(*http.Request) (interface{}, int) {
		lc.mu.Lock()
		defer lc.mu.Unlock()
		return base64.StdEncoding.EncodeToString(lc.last), 0
	}
	v.statusActive = characteristic.NewStatusActive().Bool
	v.rtpStream = boolChar(typeStreamingEnabled, st.V3.RTPStreaming, true)
	rtpConf := characteristic.NewBytes(typeSupportedRTPConfiguration)
	rtpConf.Permissions = []string{characteristic.PermissionRead}
	rtpConf.SetValue([]byte{2, 1, 0}) // AES_CM_128_HMAC_SHA1_80
	videoTiersC := readBytes(typeSupportedVideoStreamTiers, v.videoTiersTLV())
	audioTiersC := readBytes(typeSupportedAudioStreamTiers, audioTiersTLV())
	for _, c := range []*characteristic.C{ctl.C, v.sensorC().C, setup.C, v.statusActive.C, v.rtpStream.C, audioTiersC.C, rtpConf.C, videoTiersC.C} {
		mt.AddC(c)
	}

	// Camera WebRTC Stream Management.
	wr := service.New(typeWebRTCStreamManagement)
	v.webrtcStream = boolChar(typeStreamingEnabled, st.V3.WebRTCStreaming, true)
	sessions := characteristic.NewInt(typeWebRTCActiveSessions)
	sessions.Format = characteristic.FormatUInt8
	sessions.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionEvents}
	sessions.MinVal, sessions.MaxVal, sessions.StepVal = 0, 255, 1
	sessions.SetValue(0)
	wr.AddC(v.sensorC().C)
	wr.AddC(v.webrtcStream.C)
	wr.AddC(sessions.C)
	for _, typ := range []string{typeWebRTCProvideAnswer, typeWebRTCReoffer, typeWebRTCSolicitOffer, typeWebRTCStreamingControl, typeWebRTCUpdateSession} {
		c := characteristic.NewBytes(typ)
		c.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionWrite, characteristic.PermissionWriteResponse}
		c.SetValue(nil)
		c.SetValueRequestFunc = func(val interface{}, r *http.Request) (interface{}, int) {
			b, err := tlvValue(val)
			if err != nil {
				return nil, -70410
			}
			return base64.StdEncoding.EncodeToString(webRTCRefusal(typ, b)), 0
		}
		wr.AddC(c.C)
	}
	wr.AddC(readBytes(typeWebRTCSupportedAudioTiers, audioTiersTLV()).C)
	wr.AddC(readBytes(typeWebRTCSupportedVideoTiers, v.videoTiersTLV()).C)

	mt.AddS(wr)
	wr.AddS(mt)
	mt.AddS(rec.dsm)
	wr.AddS(rec.dsm)

	// The motion sensor says which sensor saw motion, and can be turned
	// off from the Home app.
	if motion != nil {
		v.motionEnabled = boolChar(typeMotionEnabled, st.V3.MotionEnabled, true)
		v.contributing = characteristic.NewBytes(typeContributingSensors)
		v.contributing.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionEvents}
		v.contributing.SetValue(nil)
		motion.AddC(v.contributing.C)
		motion.AddC(v.motionEnabled.C)
		motion.MotionDetected.OnValueUpdate(func(on, was bool, r *http.Request) {
			if on == was {
				return
			}
			var list []byte
			if on {
				var item tlvWriter
				item.add(1, v.sensor[:])
				var w tlvWriter
				w.add(1, item.bytes())
				list = w.bytes()
			}
			v.contributing.SetValue(list)
		})
	}

	for _, c := range []*characteristic.Int{v.globalActive, v.zonesActive} {
		c.OnValueRemoteUpdate(func(int) { v.changed() })
	}
	for _, c := range []*characteristic.Bool{v.indicator, v.globalStream, v.rtpStream, v.webrtcStream, v.motionEnabled} {
		if c != nil {
			c.OnValueRemoteUpdate(func(bool) { v.changed() })
		}
	}
	v.zones.OnValueRemoteUpdate(func([]byte) { v.changed() })
	v.statusActive.SetValue(v.streamingAllowed())

	cam.AddS(caps)
	cam.AddS(gom)
	cam.AddS(mz)
	cam.AddS(mt)
	cam.AddS(wr)
	return v
}

// changed follows a write from the Home app: saves, updates StatusActive,
// ends live views no longer allowed and lets recording follow.
func (v *hksv3) changed() {
	allowed := v.streamingAllowed()
	v.statusActive.SetValue(allowed)
	if !allowed {
		v.live.stopAll()
	}
	v.rec.save()
	v.rec.follow()
}

// streamingAllowed is the camera on, streaming on, and multi-tier RTP on.
func (v *hksv3) streamingAllowed() bool {
	return v.globalActive.Value() == 1 && v.globalStream.Value() && v.rtpStream.Value()
}

// state is what save keeps of the HKSV3 switches.
func (v *hksv3) state() hksv3State {
	st := hksv3State{
		GlobalActive:    v.globalActive.Value(),
		Indicator:       ptr(v.indicator.Value()),
		GlobalStreaming: ptr(v.globalStream.Value()),
		RTPStreaming:    ptr(v.rtpStream.Value()),
		WebRTCStreaming: ptr(v.webrtcStream.Value()),
		ZonesActive:     v.zonesActive.Value(),
		Zones:           base64.StdEncoding.EncodeToString(v.zones.Value()),
	}
	if v.motionEnabled != nil {
		st.MotionEnabled = ptr(v.motionEnabled.Value())
	}
	return st
}

// hksv3State is kept in the camera's hksv-<camera>.json beside the legacy
// state. A missing switch is on.
type hksv3State struct {
	GlobalActive    int
	Indicator       *bool `json:",omitempty"`
	GlobalStreaming *bool `json:",omitempty"`
	RTPStreaming    *bool `json:",omitempty"`
	WebRTCStreaming *bool `json:",omitempty"`
	MotionEnabled   *bool `json:",omitempty"`
	ZonesActive     int
	Zones           string `json:",omitempty"`
}

func ptr[T any](v T) *T { return &v }

// rtpControlWrite answers RTPStreamingControl: start (2) or end (1) a live
// view set up through SetupEndpoints. The answer is the session's status:
// 0 success, 1 unknown session, 4 error.
func (v *hksv3) rtpControlWrite(val interface{}, r *http.Request) (interface{}, int) {
	b, err := tlvValue(val)
	if err != nil {
		return nil, -70410
	}
	t := parseTLV(b)
	id := t.get(1)
	status := v.rtpControl(t)
	var w tlvWriter
	if len(id) > 0 {
		w.add(1, id)
	}
	w.add(2, []byte{status})
	v.rec.mu.Lock()
	v.lastRTPControl = w.bytes()
	v.rec.mu.Unlock()
	return base64.StdEncoding.EncodeToString(w.bytes()), 0
}

func (v *hksv3) rtpControl(t tlv) byte {
	id := string(t.get(1))
	lc := v.live
	lc.mu.Lock()
	s := lc.setup[id]
	cmd := t.byte(2)
	if s != nil && cmd == 1 {
		delete(lc.setup, id)
	}
	lc.mu.Unlock()
	if s == nil {
		if cmd == 1 {
			return 0
		}
		return 1
	}
	switch cmd {
	case 1:
		s.stop("the Home app ended it")
	case 2:
		if !v.streamingAllowed() {
			log.Printf("homekit: %s: live view refused: streaming is off in the Home app", v.rec.name)
			return 4
		}
		if !s.started.IsZero() {
			return 0 // another tier: the same stream goes on
		}
		ap := audioParams{}
		if audioTier := t.get(5); len(audioTier) > 0 {
			ap = audioParams{on: true, pt: tierAudioPT, ptimeMS: 20, bitrate: audioBitrate, clock: tierOpusRate}
		}
		s.hevc = true
		s.started = time.Now()
		lc.mu.Lock()
		s.running = true
		lc.mu.Unlock()
		go lc.run(s, tierVideoPT, tierMTU, ap)
	default:
		return 4
	}
	return 0
}

// webRTCRefusal answers a WebRTC write: reostream has no WebRTC, so an
// offer is refused with an error and anything about a session names an
// unknown one.
func webRTCRefusal(typ string, req []byte) []byte {
	id := parseTLV(req).get(1)
	var w tlvWriter
	switch typ {
	case typeWebRTCSolicitOffer:
		w.add(4, []byte{2}) // error
	case typeWebRTCReoffer:
		w.add(1, id)
		w.add(3, []byte{1}) // unknown session
	default:
		if len(id) > 0 {
			w.add(1, id)
		}
		w.add(2, []byte{1})
	}
	return w.bytes()
}

func (v *hksv3) sensorC() *characteristic.Bytes {
	c := characteristic.NewBytes(typeSensorUUID)
	c.Format = characteristic.FormatData
	c.Permissions = []string{characteristic.PermissionRead}
	c.SetValue(v.sensor[:])
	return c
}

// capabilities is CameraCapabilitiesConfiguration: one main sensor and
// its streams.
func (v *hksv3) capabilities() []byte {
	var dims tlvWriter
	dims.add(1, le16(videoTiers[0].width))
	dims.add(2, le16(videoTiers[0].height))
	var streams [][]byte
	for _, t := range videoTiers {
		id := stableUUID(fmt.Sprintf("%x:tier:%d", v.sensor, t.id))
		var s tlvWriter
		s.add(1, id[:])
		s.add(2, []byte{t.quality})
		s.add(3, le16(t.width))
		s.add(4, le16(t.height))
		s.add(5, []byte{t.fps})
		s.add(6, le32(t.avgKbps))
		s.add(7, le32(t.peakKbps))
		streams = append(streams, s.bytes())
	}
	var sensor tlvWriter
	sensor.add(1, dims.bytes())
	sensor.add(2, v.sensor[:])
	sensor.add(3, []byte{1}) // primary
	sensor.add(4, []byte{1}) // main
	sensor.addList(5, streams)
	var list tlvWriter
	list.add(1, sensor.bytes())
	var w tlvWriter
	w.add(1, []byte{1})
	w.add(2, list.bytes())
	return w.bytes()
}

func (v *hksv3) videoTiersTLV() []byte {
	var tiers [][]byte
	for _, t := range videoTiers {
		var s tlvWriter
		s.add(1, le32(t.id))
		s.add(2, []byte{t.quality})
		s.add(3, le32(t.avgKbps))
		s.add(4, le16(t.width))
		s.add(5, le16(t.height))
		s.add(6, []byte{t.fps})
		tiers = append(tiers, s.bytes())
	}
	var w tlvWriter
	w.add(1, []byte{codecTierH265})
	w.add(2, []byte{tierVideoPT})
	w.addList(3, tiers)
	return w.bytes()
}

// audioTiersTLV offers one Opus tier: mono, 24 kb/s, 20 ms packets on the
// 48 kHz clock (the sound itself is the cameras' 16 kHz).
func audioTiersTLV() []byte {
	var s tlvWriter
	s.add(1, le32(1))
	s.add(2, le32(audioBitrate))
	s.add(3, []byte{4}) // 48 kHz
	s.add(4, []byte{2}) // 16 bit
	s.add(5, []byte{20})
	s.add(6, []byte{1})
	var w tlvWriter
	w.add(1, []byte{codecTierOpus})
	w.add(2, []byte{tierAudioPT})
	w.addList(3, [][]byte{s.bytes()})
	return w.bytes()
}

func readString(typ, val string) *characteristic.String {
	c := characteristic.NewString(typ)
	c.Permissions = []string{characteristic.PermissionRead}
	c.SetValue(val)
	return c
}

func readBytes(typ string, val []byte) *characteristic.Bytes {
	c := characteristic.NewBytes(typ)
	c.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionEvents}
	c.SetValue(val)
	return c
}

// boolChar is a switch the Home app sets with a timed write, its value
// from saved (nil is def).
func boolChar(typ string, saved *bool, def bool) *characteristic.Bool {
	c := characteristic.NewBool(typ)
	c.Permissions = []string{characteristic.PermissionRead, characteristic.PermissionWrite, characteristic.PermissionEvents, characteristic.PermissionTimedWrite}
	if saved != nil {
		def = *saved
	}
	c.SetValue(def)
	return c
}
