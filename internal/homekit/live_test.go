package homekit

import (
	"bytes"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"

	"github.com/VoltTech21/reostream/internal/frames"
)

// A controller sets up, starts, gets the camera's frames over SRTP that
// decrypt with the keys it gave, and ends the session.
func TestLiveViewSendsTheCameraStreamOverSRTP(t *testing.T) {
	records := make(chan []byte, 8)
	cancelled := make(chan struct{})
	lc := &liveCamera{name: "front_door", setup: map[string]*liveSession{},
		feed: func(camera string, choice int) (<-chan []byte, func(), bool) {
			if camera != "front_door" || choice > 0 {
				return nil, nil, false
			}
			return records, func() { close(cancelled) }, true
		}}

	ctrl, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	key := bytes.Repeat([]byte{7}, 16)
	salt := bytes.Repeat([]byte{9}, 14)
	id := bytes.Repeat([]byte{1}, 16)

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
	if err := lc.setupEndpoints(req.bytes(), nil); err != nil {
		t.Fatal(err)
	}
	resp := parseTLV(lc.last)
	if !bytes.Equal(resp.get(1), id) || resp.byte(2) != 0 {
		t.Fatalf("answer: %x", lc.last)
	}
	acc := parseTLV(resp.get(3))
	if string(acc.get(2)) != "127.0.0.1" || acc.u16(3) == 0 {
		t.Fatalf("accessory address %q port %d", acc.get(2), acc.u16(3))
	}

	var cmd, rtpp, video, start tlvWriter
	cmd.add(1, id)
	cmd.add(2, []byte{cmdStart})
	rtpp.add(1, []byte{99})
	rtpp.add(5, le16(400))
	video.add(4, rtpp.bytes())
	start.add(1, cmd.bytes())
	start.add(2, video.bytes())
	if err := lc.selectStream(start.bytes()); err != nil {
		t.Fatal(err)
	}

	// SPS, PPS and an IDR slice bigger than one packet, so it goes in pieces.
	idr := append([]byte{0x65}, bytes.Repeat([]byte{0xAB}, 1000)...)
	au := append([]byte{0, 0, 0, 1, 0x67, 0x42, 0, 0x1f, 0, 0, 0, 1, 0x68, 0xce, 0x3c, 0x80, 0, 0, 0, 1}, idr...)
	records <- frames.Record{Kind: frames.KindKey, Codec: frames.CodecH264, Micros: 1000, Payload: au}.Marshal()

	dec, _ := srtp.CreateContext(key, salt, srtp.ProtectionProfileAes128CmHmacSha1_80)
	var got []byte
	sawSPS := false
	buf := make([]byte, 2000)
	ctrl.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		n, _, err := ctrl.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("read: %v (rebuilt %d bytes of the IDR)", err, len(got))
		}
		if n > 400 {
			t.Fatalf("a %d byte packet for an MTU of 400", n)
		}
		plain, err := dec.DecryptRTP(nil, buf[:n], nil)
		if err != nil {
			continue // a sender report
		}
		var p rtp.Packet
		if err := p.Unmarshal(plain); err != nil || p.PayloadType != 99 {
			t.Fatalf("packet %v %v", p.Header, err)
		}
		switch p.Payload[0] & 0x1f {
		case 24: // STAP-A: SPS and PPS together
			sawSPS = bytes.Contains(p.Payload, []byte{0x67, 0x42})
		case 28: // FU-A
			if p.Payload[1]&0x80 != 0 {
				got = append(got, p.Payload[0]&0xe0|p.Payload[1]&0x1f)
			}
			got = append(got, p.Payload[2:]...)
		}
		if p.Marker {
			break
		}
	}
	if !sawSPS || !bytes.Equal(got, idr) {
		t.Fatalf("SPS %v, IDR rebuilt %d of %d bytes", sawSPS, len(got), len(idr))
	}

	var end, endCmd tlvWriter
	endCmd.add(1, id)
	endCmd.add(2, []byte{cmdEnd})
	end.add(1, endCmd.bytes())
	if err := lc.selectStream(end.bytes()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("the camera feed was kept after the end command")
	}
}

// A camera whose first choice is H.265 goes on to its next stream before
// anything is sent; one with nothing but H.265 is ended with the reason.
func TestLiveViewSkipsAnH265Stream(t *testing.T) {
	h265 := frames.Record{Kind: frames.KindKey, Codec: frames.CodecH265, Payload: []byte{0, 0, 0, 1, 0x40}}.Marshal()
	h264 := frames.Record{Kind: frames.KindKey, Codec: frames.CodecH264, Payload: []byte{0, 0, 0, 1, 0x65, 1, 2, 3}}.Marshal()
	session := func(t *testing.T) (*liveSession, *net.UDPConn) {
		ctrl, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		conn, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		aconn, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		s := &liveSession{camera: "x", conn: conn, aconn: aconn, peer: ctrl.LocalAddr().(*net.UDPAddr),
			key: make([]byte, 16), salt: make([]byte, 14), done: make(chan struct{})}
		t.Cleanup(func() { s.stop("test over"); ctrl.Close() })
		return s, ctrl
	}
	feedOf := func(streams ...[]byte) Feed {
		return func(_ string, choice int) (<-chan []byte, func(), bool) {
			if choice >= len(streams) {
				return nil, nil, false
			}
			ch := make(chan []byte, 1)
			ch <- streams[choice]
			return ch, func() {}, true
		}
	}

	s, ctrl := session(t)
	go s.send(feedOf(h265, h264), 99, 1378, audioParams{})
	ctrl.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := ctrl.ReadFromUDP(make([]byte, 2000)); err != nil {
		t.Fatalf("nothing sent from the H.264 stream after an H.265 one: %v", err)
	}

	s2, _ := session(t)
	if why := s2.send(feedOf(h265, h265), 99, 1378, audioParams{}); !strings.Contains(why, "H.265") {
		t.Fatalf("ended with %q", why)
	}
}

func TestTLVLongValuesAreSplitAndJoined(t *testing.T) {
	long := bytes.Repeat([]byte{5}, 600)
	var w tlvWriter
	w.add(1, long)
	w.add(2, []byte{3})
	got := parseTLV(w.bytes())
	if !bytes.Equal(got.get(1), long) || got.byte(2) != 3 {
		t.Fatalf("%d bytes back, type 2 %d", len(got.get(1)), got.byte(2))
	}
}

// Media asked for at an address no local network reaches goes to the
// HomeKit connection's own address when that one is local.
func TestMediaTargetFallsBackToTheConnection(t *testing.T) {
	lan := func(ip net.IP) bool {
		return ip.Equal(net.ParseIP("192.0.2.10")) || ip.Equal(net.ParseIP("2001:db8::10"))
	}
	cases := []struct{ asked, from, want string }{
		{"198.51.100.7", "192.0.2.10", "192.0.2.10"},     // VPN address: use the connection's
		{"192.0.2.10", "192.0.2.10", "192.0.2.10"},       // the same
		{"198.51.100.7", "203.0.113.5", "198.51.100.7"},  // neither local: as asked
		{"198.51.100.7", "2001:db8::10", "198.51.100.7"}, // another family: as asked
	}
	for _, c := range cases {
		if got := mediaTarget(net.ParseIP(c.asked), net.ParseIP(c.from), lan); !got.Equal(net.ParseIP(c.want)) {
			t.Errorf("asked %s from %s: %s, want %s", c.asked, c.from, got, c.want)
		}
	}
	if got := mediaTarget(net.ParseIP("198.51.100.7"), nil, lan); !got.Equal(net.ParseIP("198.51.100.7")) {
		t.Errorf("no connection address: %s", got)
	}
}

// A burst of packets is spread out: 40 packets take about 9 gaps.
func TestPacerSpreadsABurst(t *testing.T) {
	var p pacer
	start := time.Now()
	for i := 0; i < 40; i++ {
		p.wait()
	}
	if d := time.Since(start); d < 8*paceGap || d > 40*paceGap {
		t.Fatalf("40 packets took %v", d)
	}
}

// A session set up and never started is let go at the next setup once it
// is a minute old; a started one is kept.
func TestUnstartedSetupsAreDropped(t *testing.T) {
	lc := &liveCamera{name: "door", setup: map[string]*liveSession{}}
	stale := &liveSession{id: "stale", created: time.Now().Add(-2 * setupUnstarted), done: make(chan struct{})}
	stale.conn, _ = net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	stale.aconn, _ = net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	live := &liveSession{id: "live", created: stale.created, running: true, done: make(chan struct{})}
	lc.setup["stale"], lc.setup["live"] = stale, live
	if err := lc.setupEndpoints(setupRequest(t, "fresh"), nil); err != nil {
		t.Fatal(err)
	}
	if lc.setup["stale"] != nil || lc.setup["live"] == nil || lc.setup["fresh"] == nil {
		t.Fatalf("sessions after setup: %v", lc.setup)
	}
	select {
	case <-stale.done:
	default:
		t.Fatal("the stale session was not stopped")
	}
}

// setupRequest is a SetupEndpoints write for session id, media to loopback.
func setupRequest(t *testing.T, id string) []byte {
	t.Helper()
	var crypto, addr, req tlvWriter
	crypto.add(1, []byte{0})
	crypto.add(2, bytes.Repeat([]byte{7}, 16))
	crypto.add(3, bytes.Repeat([]byte{9}, 14))
	addr.add(1, []byte{0})
	addr.add(2, []byte("127.0.0.1"))
	addr.add(3, le16(40000))
	addr.add(4, le16(40001))
	req.add(1, []byte(id))
	req.add(3, addr.bytes())
	req.add(4, crypto.bytes())
	req.add(5, crypto.bytes())
	return req.bytes()
}
