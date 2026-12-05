package homekit

import (
	"bytes"
	"crypto/rand"
	"net"
	"reflect"
	"strconv"
	"testing"
	"time"
)

func TestHDSValueRoundTrip(t *testing.T) {
	big := make([]byte, 70000)
	rand.Read(big)
	long := map[string]any{}
	for i := 0; i < 20; i++ {
		long["k"+strconv.Itoa(i)] = int64(i * 1000)
	}
	for _, v := range []any{
		nil, true, false, int64(-1), int64(0), int64(38), int64(39), int64(-100), int64(300), int64(70000), int64(1) << 40,
		1.5, "", "streamId", string(bytes.Repeat([]byte("x"), 40)), string(bytes.Repeat([]byte("y"), 300)),
		[]byte{}, []byte{1, 2, 3}, bytes.Repeat([]byte{7}, 200), big,
		[]any{int64(1), "a", []any{}}, map[string]any{"a": int64(1), "b": map[string]any{"c": []byte{9}}}, long,
		func() []any {
			out := make([]any, 20)
			for i := range out {
				out[i] = int64(i)
			}
			return out
		}(),
	} {
		b, err := hdsEncode(nil, v)
		if err != nil {
			t.Fatalf("encode %v: %v", v, err)
		}
		got, rest, err := hdsDecode(b)
		if err != nil {
			t.Fatalf("decode %x: %v", b[:min(len(b), 32)], err)
		}
		if len(rest) != 0 {
			t.Errorf("%d bytes left over", len(rest))
		}
		if !reflect.DeepEqual(got, v) {
			t.Errorf("round trip of %T: got %v", v, got)
		}
	}
}

// Hand-written encodings, so the format is pinned by more than the
// encoder agreeing with itself.
func TestHDSKnownEncodings(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want []byte
	}{
		{map[string]any{"a": int64(1)}, []byte{0xe1, 0x41, 'a', 0x09}},
		{int64(-1), []byte{0x07}},
		{int64(100), []byte{0x30, 100}},
		{int64(1000), []byte{0x31, 0xe8, 0x03}},
		{[]byte{1, 2}, []byte{0x72, 1, 2}},
		{[]any{true, false, nil}, []byte{0xd3, 0x01, 0x02, 0x04}},
	} {
		got, err := hdsEncode(nil, tc.v)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Errorf("%v: %x, %v; want %x", tc.v, got, err, tc.want)
		}
	}
}

func TestHDSDecodeBackReferences(t *testing.T) {
	// {"type": "x", "kind": "x"} with the second "x" sent as a reference to
	// the second value seen: "type"(0), "x"(1), "kind"(2).
	b := []byte{0xe2, 0x44, 't', 'y', 'p', 'e', 0x41, 'x', 0x44, 'k', 'i', 'n', 'd', 0xa1}
	v, _, err := hdsDecode(b)
	if err != nil {
		t.Fatal(err)
	}
	if want := (map[string]any{"type": "x", "kind": "x"}); !reflect.DeepEqual(v, want) {
		t.Errorf("got %v", v)
	}
	// Terminated forms, as the hub sends long ones.
	b = []byte{0xef, 0x41, 'a', 0xdf, 0x09, 0x0a, 0x03, 0x03}
	v, _, err = hdsDecode(b)
	if err != nil {
		t.Fatal(err)
	}
	if want := (map[string]any{"a": []any{int64(1), int64(2)}}); !reflect.DeepEqual(v, want) {
		t.Errorf("got %v", v)
	}
}

func TestHDSDecodeRejectsGarbage(t *testing.T) {
	for _, b := range [][]byte{{}, {0x00}, {0x45, 'a'}, {0xa0}, {0x93, 0xff, 0xff, 0xff, 0x7f}, {0xe1, 0x09, 0x09}, bytes.Repeat([]byte{0xd1}, 40)} {
		if _, _, err := hdsDecode(b); err == nil {
			t.Errorf("%x decoded", b)
		}
	}
}

// testHub is the hub's end of a data stream: it connects to the server's
// port with its own keys, swapped.
func testHub(t *testing.T, s *hdsServer, shared [32]byte) *hdsConn {
	t.Helper()
	salt := make([]byte, 32)
	rand.Read(salt)
	port, asalt, err := s.prepare(shared, salt)
	if err != nil {
		t.Fatal(err)
	}
	toAcc, toCtl, err := hdsKeys(shared, salt, asalt)
	if err != nil {
		t.Fatal(err)
	}
	nc, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	c, err := newHDSConn(nc, toCtl, toAcc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.close)
	nc.SetDeadline(time.Now().Add(5 * time.Second))
	return c
}

func TestHDSHelloAndRequest(t *testing.T) {
	s := newHDSServer("test")
	defer s.stop()
	s.onRequest("dataSend", "open", func(c *hdsConn, id int64, body map[string]any) {
		c.sendResponse("dataSend", "open", id, hdsOK, map[string]any{"status": int64(0), "echo": body["streamId"]})
		c.sendEvent("dataSend", "data", map[string]any{"streamId": body["streamId"], "packets": []any{map[string]any{"data": bytes.Repeat([]byte{1}, 300000)}}})
	})
	var shared [32]byte
	rand.Read(shared[:])
	hub := testHub(t, s, shared)

	if err := hub.send(hdsMessage{kind: hdsRequest, protocol: "control", topic: "hello", id: 1}); err != nil {
		t.Fatal(err)
	}
	m, err := hub.next()
	if err != nil {
		t.Fatal(err)
	}
	if m.kind != hdsResponse || m.topic != "hello" || m.id != 1 || m.status != hdsOK {
		t.Fatalf("hello answered with %+v", m)
	}
	hub.send(hdsMessage{kind: hdsRequest, protocol: "dataSend", topic: "open", id: 2, body: map[string]any{"streamId": int64(7)}})
	m, err = hub.next()
	if err != nil {
		t.Fatal(err)
	}
	if m.topic != "open" || m.id != 2 || m.body["echo"] != int64(7) {
		t.Fatalf("open answered with %+v", m)
	}
	m, err = hub.next()
	if err != nil {
		t.Fatal(err)
	}
	pk := m.body["packets"].([]any)[0].(map[string]any)
	if m.kind != hdsEvent || len(pk["data"].([]byte)) != 300000 {
		t.Fatalf("data event %v", m.topic)
	}
	// A request nobody handles is answered, not dropped.
	hub.send(hdsMessage{kind: hdsRequest, protocol: "nope", topic: "x", id: 3})
	if m, err = hub.next(); err != nil || m.status != hdsMissingProto {
		t.Fatalf("unknown protocol answered with %+v, %v", m, err)
	}
}

func TestHDSWrongKeyIsRefused(t *testing.T) {
	s := newHDSServer("test")
	defer s.stop()
	var shared [32]byte
	rand.Read(shared[:])
	salt := make([]byte, 32)
	port, _, err := s.prepare(shared, salt)
	if err != nil {
		t.Fatal(err)
	}
	// Keys from a different accessory salt: what a stranger would have.
	toAcc, toCtl, _ := hdsKeys(shared, salt, make([]byte, 32))
	nc, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := newHDSConn(nc, toCtl, toAcc)
	defer c.close()
	nc.SetDeadline(time.Now().Add(5 * time.Second))
	c.send(hdsMessage{kind: hdsRequest, protocol: "control", topic: "hello", id: 1})
	if _, err := c.next(); err == nil {
		t.Fatal("a stranger's hello was answered")
	}
}

func TestHDSFirstMessageMustBeHello(t *testing.T) {
	s := newHDSServer("test")
	defer s.stop()
	called := false
	s.onRequest("dataSend", "open", func(*hdsConn, int64, map[string]any) { called = true })
	var shared [32]byte
	hub := testHub(t, s, shared)
	hub.send(hdsMessage{kind: hdsRequest, protocol: "dataSend", topic: "open", id: 1})
	if _, err := hub.next(); err == nil {
		t.Fatal("the server answered before hello")
	}
	if called {
		t.Error("open ran before hello")
	}
}

func TestHDSKeysAreDirectional(t *testing.T) {
	var shared [32]byte
	a, b, err := hdsKeys(shared, make([]byte, 32), make([]byte, 32))
	if err != nil || bytes.Equal(a, b) || len(a) != 32 {
		t.Fatalf("keys %x %x %v", a, b, err)
	}
}
