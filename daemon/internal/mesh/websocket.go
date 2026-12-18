package mesh

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// A minimal WebSocket (RFC 6455) transport for public mesh addresses (config/publicmesh.go): just
// enough to carry the fleet's TLS byte stream through an HTTPS proxy such as a Cloudflare tunnel.
// Binary frames only; no extensions or subprotocols. The fleet TLS handshake runs inside, so this
// layer needs to be a faithful pipe, not a secure one.

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// wsPingEvery keeps a quiet link alive through proxies that close idle WebSockets (Cloudflare
	// does after 100 s). Only the dialling side pings, and only on public links.
	wsPingEvery   = 30 * time.Second
	wsMaxControl  = 125
	wsMaxFrame    = 1 << 24 // a frame header claiming more than this is not ours
	opContinue    = 0x0
	opBinary      = 0x2
	opClose       = 0x8
	opPing        = 0x9
	opPong        = 0xA
	wsUserAgentPf = "vineyardd/"
)

func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// publicAddr names a public link's far end. It is not an IP address, so nothing mistakes a link
// arriving through the proxy for one from this machine.
type publicAddr string

func (a publicAddr) Network() string { return "wss" }
func (a publicAddr) String() string  { return string(a) }

// wsDial opens a WebSocket to rawURL (wss:// or ws://) and returns it as a byte stream. header is
// added to the upgrade request (the mesh gate).
func wsDial(ctx context.Context, rawURL string, header http.Header, version string) (net.Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	port := u.Port()
	var raw net.Conn
	d := &net.Dialer{Timeout: dialTimeout}
	switch u.Scheme {
	case "wss":
		if port == "" {
			port = "443"
		}
		td := &tls.Dialer{NetDialer: d, Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}}
		raw, err = td.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	case "ws":
		if port == "" {
			port = "80"
		}
		raw, err = d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	default:
		return nil, fmt.Errorf("not a WebSocket URL: %s", rawURL)
	}
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = raw.SetDeadline(dl)
	}
	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	key := base64.StdEncoding.EncodeToString(keyBytes)
	req := &http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: http.Header{}, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("User-Agent", wsUserAgentPf+version)
	// Write by hand: http.Request.Write would rewrite the scheme for us and add nothing useful.
	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: %s\r\n", u.RequestURI(), u.Host)
	_ = req.Header.Write(&b)
	b.WriteString("\r\n")
	if _, err := io.WriteString(raw, b.String()); err != nil {
		raw.Close()
		return nil, err
	}
	br := bufio.NewReader(raw)
	res, err := http.ReadResponse(br, req)
	if err != nil {
		raw.Close()
		return nil, err
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		res.Body.Close()
		raw.Close()
		return nil, fmt.Errorf("public address answered %s", res.Status)
	}
	if res.Header.Get("Sec-WebSocket-Accept") != wsAccept(key) {
		raw.Close()
		return nil, errors.New("public address: bad WebSocket handshake")
	}
	_ = raw.SetDeadline(time.Time{})
	c := newWSConn(raw, br, true, publicAddr(u.Host))
	go c.keepalive()
	return c, nil
}

// AcceptWebSocket completes a WebSocket upgrade on an HTTP request and returns the byte stream. The
// caller has already decided the request may connect.
func AcceptWebSocket(w http.ResponseWriter, r *http.Request) (net.Conn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || !headerHasToken(r.Header, "Connection", "upgrade") {
		http.Error(w, "WebSocket upgrade required", http.StatusUpgradeRequired)
		return nil, errors.New("not a WebSocket request")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" || r.Header.Get("Sec-WebSocket-Version") != "13" {
		http.Error(w, "unsupported WebSocket version", http.StatusBadRequest)
		return nil, errors.New("bad WebSocket request")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "cannot upgrade", http.StatusInternalServerError)
		return nil, errors.New("connection cannot be hijacked")
	}
	raw, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + wsAccept(key) + "\r\n\r\n"
	if _, err := io.WriteString(raw, resp); err != nil {
		raw.Close()
		return nil, err
	}
	from := r.Header.Get("CF-Connecting-IP")
	if from == "" {
		from = r.RemoteAddr
	}
	return newWSConn(raw, brw.Reader, false, publicAddr("public:"+from)), nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// wsConn is a WebSocket as a net.Conn: each Write is one binary frame, Reads return frame payloads
// in order. Pings are answered; a close frame ends the stream.
type wsConn struct {
	raw    net.Conn
	rd     *bufio.Reader
	client bool // the dialling side masks what it sends and expects unmasked frames
	remote net.Addr

	rmu       sync.Mutex
	remaining int64 // payload bytes left in the current data frame
	mask      [4]byte
	masked    bool
	maskPos   int

	wmu    sync.Mutex
	closed chan struct{}
	once   sync.Once
}

func newWSConn(raw net.Conn, rd *bufio.Reader, client bool, remote net.Addr) *wsConn {
	return &wsConn{raw: raw, rd: rd, client: client, remote: remote, closed: make(chan struct{})}
}

func (c *wsConn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	for c.remaining == 0 {
		if err := c.nextFrame(); err != nil {
			return 0, err
		}
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.rd.Read(p)
	if c.masked {
		for i := 0; i < n; i++ {
			p[i] ^= c.mask[c.maskPos&3]
			c.maskPos++
		}
	}
	c.remaining -= int64(n)
	return n, err
}

// nextFrame reads frame headers until a data frame with payload starts, handling control frames.
func (c *wsConn) nextFrame() error {
	var h [2]byte
	if _, err := io.ReadFull(c.rd, h[:]); err != nil {
		return err
	}
	op := h[0] & 0x0F
	masked := h[1]&0x80 != 0
	if masked == c.client { // a server must not mask; a client must
		return errors.New("websocket: bad masking")
	}
	n := int64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.rd, b[:]); err != nil {
			return err
		}
		n = int64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.rd, b[:]); err != nil {
			return err
		}
		n = int64(binary.BigEndian.Uint64(b[:]))
	}
	if n < 0 || n > wsMaxFrame {
		return errors.New("websocket: frame too large")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.rd, mask[:]); err != nil {
			return err
		}
	}
	switch op {
	case opBinary, opContinue, 0x1:
		c.remaining, c.mask, c.masked, c.maskPos = n, mask, masked, 0
		return nil
	case opClose, opPing, opPong:
		if n > wsMaxControl {
			return errors.New("websocket: control frame too large")
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(c.rd, payload); err != nil {
			return err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i&3]
			}
		}
		switch op {
		case opPing:
			_ = c.writeFrame(opPong, payload)
		case opClose:
			_ = c.writeFrame(opClose, nil)
			return io.EOF
		}
		return nil
	}
	return fmt.Errorf("websocket: unexpected opcode %d", op)
}

// wsMaxWrite bounds one outgoing frame (well under the wsMaxFrame a reader accepts). Write splits
// anything longer into several binary frames, which the reading side joins back into one stream.
const wsMaxWrite = 1 << 20

func (c *wsConn) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		chunk := p[:min(len(p), wsMaxWrite)]
		if err := c.writeFrame(opBinary, chunk); err != nil {
			return written, err
		}
		written += len(chunk)
		p = p[len(chunk):]
	}
	return written, nil
}

func (c *wsConn) writeFrame(op byte, p []byte) error {
	if len(p) > wsMaxWrite {
		return errors.New("websocket: frame too large")
	}
	hdr := make([]byte, 0, 14+len(p))
	hdr = append(hdr, 0x80|op)
	var mbit byte
	if c.client {
		mbit = 0x80
	}
	switch n := len(p); {
	case n < 126:
		hdr = append(hdr, mbit|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, mbit|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, mbit|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	frame := hdr
	if c.client {
		var mask [4]byte
		_, _ = rand.Read(mask[:])
		frame = append(frame, mask[:]...)
		start := len(frame)
		frame = append(frame, p...)
		for i := range p {
			frame[start+i] ^= mask[i&3]
		}
	} else {
		frame = append(frame, p...)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.raw.Write(frame) // one write, so a TLS-wrapped socket sends one record
	return err
}

// keepalive pings until the connection closes (dialling side only; see wsPingEvery).
func (c *wsConn) keepalive() {
	t := time.NewTicker(wsPingEvery)
	defer t.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-t.C:
			if c.writeFrame(opPing, nil) != nil {
				return
			}
		}
	}
}

func (c *wsConn) Close() error {
	var err error
	c.once.Do(func() {
		close(c.closed)
		_ = c.raw.SetWriteDeadline(time.Now().Add(time.Second))
		_ = c.writeFrame(opClose, nil)
		err = c.raw.Close()
	})
	return err
}

func (c *wsConn) LocalAddr() net.Addr                { return c.raw.LocalAddr() }
func (c *wsConn) RemoteAddr() net.Addr               { return c.remote }
func (c *wsConn) SetDeadline(t time.Time) error      { return c.raw.SetDeadline(t) }
func (c *wsConn) SetReadDeadline(t time.Time) error  { return c.raw.SetReadDeadline(t) }
func (c *wsConn) SetWriteDeadline(t time.Time) error { return c.raw.SetWriteDeadline(t) }
