package homekit

import (
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

// The HomeKit Data Stream (HDS) is the TCP side channel a home hub uses to
// pull HomeKit Secure Video fragments. The hub asks for it by writing
// SetupDataStreamTransport (see hksv.go) with 32 bytes of salt, reostream
// answers with a port and 32 bytes of its own, and the hub connects. Both
// ends then derive two ChaCha20-Poly1305 keys from the HAP session's shared
// secret and the two salts.
//
// Frame on the wire: 0x01, a 3 byte big-endian length n, n bytes of
// ciphertext, a 16 byte tag. The 4 header bytes are the authenticated
// data, and the nonce is a per-direction counter as 8 little-endian bytes.
// The plaintext is a 1 byte header length, the header dictionary, then the
// message dictionary (hdsdata.go).
//
// Written from the behaviour of HAP-NodeJS's datastream package (Apache-2.0),
// read as a reference, not copied.

const (
	hdsMaxPayload     = 1<<20 - 1
	hdsHelloTimeout   = 10 * time.Second
	hdsPrepareTimeout = 10 * time.Second
	hdsTag            = chacha20poly1305.Overhead
)

// HDS message kinds, from which key the header holds.
const (
	hdsEvent = iota + 1
	hdsRequest
	hdsResponse
)

// HDS status codes in a response header.
const (
	hdsOK             = 0
	hdsMissingProto   = 5
	hdsProtocolError  = 6
	hdsReasonNormal   = 0
	hdsReasonNotAllow = 1
	hdsReasonBusy     = 2
	hdsReasonCancel   = 3
	hdsReasonFailure  = 5
	hdsReasonTimeout  = 6
	hdsReasonBadData  = 7
	hdsReasonBadProto = 8
	hdsReasonBadConf  = 9
)

// hdsMessage is one decoded message.
type hdsMessage struct {
	kind     int
	protocol string
	topic    string
	id       int64
	status   int64
	body     map[string]any
}

// hdsKeys derives the key for each direction. toAccessory opens what the
// hub sends, toController seals what reostream sends.
func hdsKeys(shared [32]byte, controllerSalt, accessorySalt []byte) (toAccessory, toController []byte, err error) {
	salt := append(append([]byte(nil), controllerSalt...), accessorySalt...)
	derive := func(info string) ([]byte, error) {
		k := make([]byte, 32)
		_, err := io.ReadFull(hkdf.New(sha512.New, shared[:], salt, []byte(info)), k)
		return k, err
	}
	if toAccessory, err = derive("HDS-Write-Encryption-Key"); err != nil {
		return nil, nil, err
	}
	toController, err = derive("HDS-Read-Encryption-Key")
	return
}

// hdsConn is one encrypted HDS connection, from either end.
type hdsConn struct {
	nc   net.Conn
	open cipher.AEAD // reads
	seal cipher.AEAD // writes
	rn   uint64      // next read counter
	wn   uint64      // next write counter
	wmu  sync.Mutex

	closeOnce sync.Once
	closed    chan struct{}
}

func newHDSConn(nc net.Conn, readKey, writeKey []byte) (*hdsConn, error) {
	open, err := chacha20poly1305.New(readKey)
	if err != nil {
		return nil, err
	}
	seal, err := chacha20poly1305.New(writeKey)
	if err != nil {
		return nil, err
	}
	return &hdsConn{nc: nc, open: open, seal: seal, closed: make(chan struct{})}, nil
}

func hdsNonce(n uint64) []byte {
	var b [chacha20poly1305.NonceSize]byte
	binary.LittleEndian.PutUint64(b[4:], n)
	return b[:]
}

func (c *hdsConn) close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.nc.Close()
	})
}

func (c *hdsConn) done() <-chan struct{} { return c.closed }

// readFrame reads one frame's header and sealed payload.
func (c *hdsConn) readFrame() (hdr, sealed []byte, err error) {
	hdr = make([]byte, 4)
	if _, err = io.ReadFull(c.nc, hdr); err != nil {
		return nil, nil, err
	}
	if hdr[0] != 1 {
		return nil, nil, fmt.Errorf("hds: frame type %d", hdr[0])
	}
	n := int(hdr[1])<<16 | int(hdr[2])<<8 | int(hdr[3])
	if n > hdsMaxPayload {
		return nil, nil, errors.New("hds: frame too large")
	}
	sealed = make([]byte, n+hdsTag)
	if _, err = io.ReadFull(c.nc, sealed); err != nil {
		return nil, nil, err
	}
	return hdr, sealed, nil
}

// next reads, opens and decodes one message.
func (c *hdsConn) next() (hdsMessage, error) {
	hdr, sealed, err := c.readFrame()
	if err != nil {
		return hdsMessage{}, err
	}
	return c.decode(hdr, sealed)
}

func (c *hdsConn) decode(hdr, sealed []byte) (hdsMessage, error) {
	plain, err := c.open.Open(nil, hdsNonce(c.rn), sealed, hdr)
	if err != nil {
		return hdsMessage{}, errors.New("hds: a frame did not authenticate")
	}
	c.rn++
	return parseHDS(plain)
}

func parseHDS(plain []byte) (hdsMessage, error) {
	if len(plain) < 1 || int(plain[0]) > len(plain)-1 {
		return hdsMessage{}, errors.New("hds: short payload")
	}
	hl := int(plain[0])
	h, _, err := hdsDecode(plain[1 : 1+hl])
	if err != nil {
		return hdsMessage{}, fmt.Errorf("header: %w", err)
	}
	hm, ok := h.(map[string]any)
	if !ok {
		return hdsMessage{}, errors.New("hds: header is not a dictionary")
	}
	body := map[string]any{}
	if rest := plain[1+hl:]; len(rest) > 0 {
		v, _, err := hdsDecode(rest)
		if err != nil {
			return hdsMessage{}, fmt.Errorf("message: %w", err)
		}
		if body, ok = v.(map[string]any); !ok && v != nil {
			return hdsMessage{}, errors.New("hds: message is not a dictionary")
		}
	}
	m := hdsMessage{body: body}
	m.protocol, _ = hm["protocol"].(string)
	m.id, _ = hm["id"].(int64)
	m.status, _ = hm["status"].(int64)
	for k, kind := range map[string]int{"event": hdsEvent, "request": hdsRequest, "response": hdsResponse} {
		if t, ok := hm[k].(string); ok {
			m.kind, m.topic = kind, t
		}
	}
	if m.kind == 0 || m.protocol == "" {
		return hdsMessage{}, errors.New("hds: header names no protocol or topic")
	}
	return m, nil
}

// send seals and writes one message.
func (c *hdsConn) send(m hdsMessage) error {
	h := map[string]any{"protocol": m.protocol}
	switch m.kind {
	case hdsEvent:
		h["event"] = m.topic
	case hdsRequest:
		h["request"], h["id"] = m.topic, m.id
	case hdsResponse:
		h["response"], h["id"], h["status"] = m.topic, m.id, m.status
	}
	hb, err := hdsEncode(nil, h)
	if err != nil {
		return err
	}
	if m.body == nil {
		m.body = map[string]any{}
	}
	plain, err := hdsEncode(append([]byte{byte(len(hb))}, hb...), m.body)
	if err != nil {
		return err
	}
	if len(plain) > hdsMaxPayload {
		return errors.New("hds: message too large")
	}
	hdr := []byte{1, byte(len(plain) >> 16), byte(len(plain) >> 8), byte(len(plain))}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-c.closed:
		return net.ErrClosed
	default:
	}
	frame := c.seal.Seal(hdr, hdsNonce(c.wn), plain, hdr)
	c.wn++
	_, err = c.nc.Write(frame)
	return err
}

func (c *hdsConn) sendEvent(protocol, topic string, body map[string]any) error {
	return c.send(hdsMessage{kind: hdsEvent, protocol: protocol, topic: topic, body: body})
}

func (c *hdsConn) sendResponse(protocol, topic string, id, status int64, body map[string]any) error {
	return c.send(hdsMessage{kind: hdsResponse, protocol: protocol, topic: topic, id: id, status: status, body: body})
}

// hdsHandler takes the requests and events of one protocol: topic to func.
type hdsHandler struct {
	request map[string]func(c *hdsConn, id int64, body map[string]any)
	event   map[string]func(c *hdsConn, body map[string]any)
}

// hdsServer is one camera's HDS listener. It listens from the first
// session set up and stops with the bridge.
type hdsServer struct {
	name string

	mu       sync.Mutex
	ln       net.Listener
	pending  []*hdsPending
	conns    map[*hdsConn]bool
	handlers map[string]hdsHandler
	stopped  bool
}

type hdsPending struct {
	toAccessory, toController []byte
	timer                     *time.Timer
}

func newHDSServer(name string) *hdsServer {
	return &hdsServer{name: name, conns: map[*hdsConn]bool{}, handlers: map[string]hdsHandler{}}
}

// onRequest and onEvent register a handler; call them before the first
// session.
func (s *hdsServer) onRequest(protocol, topic string, fn func(c *hdsConn, id int64, body map[string]any)) {
	h := s.handlers[protocol]
	if h.request == nil {
		h.request = map[string]func(*hdsConn, int64, map[string]any){}
	}
	h.request[topic] = fn
	s.handlers[protocol] = h
}

func (s *hdsServer) onEvent(protocol, topic string, fn func(c *hdsConn, body map[string]any)) {
	h := s.handlers[protocol]
	if h.event == nil {
		h.event = map[string]func(*hdsConn, map[string]any){}
	}
	h.event[topic] = fn
	s.handlers[protocol] = h
}

// prepare reserves a session for the hub that is about to connect, and
// returns the port and reostream's half of the salt.
func (s *hdsServer) prepare(shared [32]byte, controllerSalt []byte) (port int, accessorySalt []byte, err error) {
	if len(controllerSalt) != 32 {
		return 0, nil, fmt.Errorf("controller salt is %d bytes, not 32", len(controllerSalt))
	}
	accessorySalt = make([]byte, 32)
	if _, err := rand.Read(accessorySalt); err != nil {
		return 0, nil, err
	}
	p := &hdsPending{}
	if p.toAccessory, p.toController, err = hdsKeys(shared, controllerSalt, accessorySalt); err != nil {
		return 0, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return 0, nil, errors.New("stopping")
	}
	if s.ln == nil {
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			return 0, nil, err
		}
		s.ln = ln
		go s.accept(ln)
	}
	p.timer = time.AfterFunc(hdsPrepareTimeout, func() { s.drop(p) })
	s.pending = append(s.pending, p)
	return s.ln.Addr().(*net.TCPAddr).Port, accessorySalt, nil
}

func (s *hdsServer) drop(p *hdsPending) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, q := range s.pending {
		if q == p {
			s.pending = append(s.pending[:i], s.pending[i+1:]...)
			return
		}
	}
}

func (s *hdsServer) accept(ln net.Listener) {
	for {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		go s.serve(nc)
	}
}

// claim finds the pending session whose key opens the connection's first
// frame. The hub does not say which session it is, and its salts are all
// that tell them apart.
func (s *hdsServer) claim(hdr, sealed []byte) *hdsPending {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, p := range s.pending {
		aead, err := chacha20poly1305.New(p.toAccessory)
		if err != nil {
			continue
		}
		if _, err := aead.Open(nil, hdsNonce(0), sealed, hdr); err == nil {
			p.timer.Stop()
			s.pending = append(s.pending[:i], s.pending[i+1:]...)
			return p
		}
	}
	return nil
}

func (s *hdsServer) serve(nc net.Conn) {
	defer nc.Close()
	nc.SetReadDeadline(time.Now().Add(hdsHelloTimeout))
	probe := &hdsConn{nc: nc}
	hdr, sealed, err := probe.readFrame()
	if err != nil {
		return
	}
	p := s.claim(hdr, sealed)
	if p == nil {
		log.Printf("homekit: %s: a data stream connection from %s matched no session", s.name, nc.RemoteAddr())
		return
	}
	c, err := newHDSConn(nc, p.toAccessory, p.toController)
	if err != nil {
		return
	}
	defer c.close()
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.conns[c] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()

	msg, err := c.decode(hdr, sealed)
	for first := true; ; first = false {
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				log.Printf("homekit: %s: data stream: %v", s.name, err)
			}
			return
		}
		if first {
			if msg.kind != hdsRequest || msg.protocol != "control" || msg.topic != "hello" {
				log.Printf("homekit: %s: data stream: first message was %s/%s, not hello", s.name, msg.protocol, msg.topic)
				return
			}
			nc.SetReadDeadline(time.Time{})
		}
		s.dispatch(c, msg)
		msg, err = c.next()
	}
}

func (s *hdsServer) dispatch(c *hdsConn, m hdsMessage) {
	if m.protocol == "control" && m.kind == hdsRequest && m.topic == "hello" {
		c.sendResponse("control", "hello", m.id, hdsOK, nil)
		return
	}
	h := s.handlers[m.protocol]
	switch m.kind {
	case hdsRequest:
		if fn := h.request[m.topic]; fn != nil {
			fn(c, m.id, m.body)
			return
		}
		c.sendResponse(m.protocol, m.topic, m.id, hdsMissingProto, nil)
	case hdsEvent:
		if fn := h.event[m.topic]; fn != nil {
			fn(c, m.body)
		}
	}
}

// stop closes the listener and every connection.
func (s *hdsServer) stop() {
	s.mu.Lock()
	s.stopped = true
	ln := s.ln
	var conns []*hdsConn
	for c := range s.conns {
		conns = append(conns, c)
	}
	for _, p := range s.pending {
		p.timer.Stop()
	}
	s.pending = nil
	s.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	for _, c := range conns {
		c.close()
	}
}
