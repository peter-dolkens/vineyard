package mesh

import (
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// maxLine bounds a single inbound message; transcripts are chunked well below this.
const maxLine = 32 << 20

// The stream starts as newline-delimited JSON, as it always was. Two daemons whose hellos both list
// CapCompress switch to framed, compressed messages: each side, once it knows the other reads them,
// writes the line {"t":"z1"} and then only frames. A frame is one message:
//
//	flags (1 byte: 1 = deflate, 0 = stored) | uvarint length of the message | uvarint length of the
//	payload | CRC-32C of the message (4 bytes, big-endian) | payload
//
// Deflated payloads come from one compressor per direction that lives as long as the connection and
// is flushed at every message, so a message can refer back to the 32 KB of deflated messages before
// it: the repeated JSON keys, ids and paths of a snapshot cost almost nothing. The reader inflates
// each frame on its own with that 32 KB as the preset dictionary and checks the CRC before the
// message is used; a CRC failure, a bad frame or one that does not inflate drops the connection,
// and the usual reconnect follows. Messages under minDeflate bytes are stored, as compressing them
// gains nothing.
//
// Control traffic goes before bulk data: on a peer link (SetPriority) requests, responses and pings
// are always written before any queued snapshot, sync, fleet message or large payload such as a
// transcript page or a file chunk, so a slow link answers a ping or a request while a big send is
// queued. A message is never split, so a control message waits at most for the one bulk message
// being written.

// CapCompress is the hello capability for the framed, compressed stream.
const CapCompress = "z1"

const (
	zMarker      = `{"t":"z1"}`
	minDeflate   = 96
	deflateLevel = 3 // measured on frogmouth-sized snapshots: 4-8% bigger than level 6 at a quarter of the CPU
	dictSize     = 32 << 10
	// bulkOver is the size above which any message counts as bulk.
	bulkOver  = 32 << 10
	queueSize = 256
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ErrChecksum is the error a connection closes with when a frame fails its CRC.
var ErrChecksum = errors.New("frame checksum mismatch")

type outMsg struct {
	b      []byte // the message with its trailing newline
	marker bool   // switch this direction to frames after writing b
}

// Conn is a newline-delimited JSON connection with a non-blocking send queue. Slow readers are
// disconnected rather than allowed to back up the whole daemon.
type Conn struct {
	raw     net.Conn
	rd      *bufio.Reader
	control chan outMsg
	bulk    chan outMsg
	closed  chan struct{}
	once    sync.Once
	err     error
	mu      sync.Mutex

	priority atomic.Bool // separate bulk from control (peer links)
	zStarted atomic.Bool // the marker has been queued

	// Writer side, owned by the writer goroutine.
	framed bool
	zw     *flate.Writer
	zbuf   bytes.Buffer

	// Reader side, owned by Recv's caller.
	inFramed bool
	zr       io.ReadCloser
	dict     []byte

	stats ConnStats
}

// ConnStats counts what crossed a connection: message bytes (as JSON) and bytes on the wire.
type ConnStats struct {
	MsgOut, WireOut, MsgIn, WireIn atomic.Int64
}

func NewConn(raw net.Conn) *Conn {
	c := &Conn{
		raw:     raw,
		rd:      bufio.NewReaderSize(raw, 64<<10),
		control: make(chan outMsg, queueSize),
		bulk:    make(chan outMsg, queueSize),
		closed:  make(chan struct{}),
	}
	go c.writer()
	return c
}

// SetPriority turns on the separate bulk queue (see above). Off, every message goes out in the order
// it was sent, as viewers expect.
func (c *Conn) SetPriority(on bool) { c.priority.Store(on) }

// StartCompression switches what we write to frames, after everything already queued as control.
// Call it only when the far end listed CapCompress; reading frames needs no call: the far end's
// marker switches the reader.
func (c *Conn) StartCompression() {
	if c.zStarted.Swap(true) {
		return
	}
	_ = c.enqueue(outMsg{b: []byte(zMarker + "\n"), marker: true}, false)
}

// Stats returns the connection's counters.
func (c *Conn) Stats() *ConnStats { return &c.stats }

func (c *Conn) writer() {
	for {
		var m outMsg
		select {
		case <-c.closed:
			return
		case m = <-c.control:
		default:
			select {
			case <-c.closed:
				return
			case m = <-c.control:
			case m = <-c.bulk:
			}
		}
		if err := c.write(m); err != nil {
			c.closeWith(err)
			return
		}
	}
}

func (c *Conn) write(m outMsg) error {
	out := m.b
	if c.framed {
		frame, err := c.frame(m.b[:len(m.b)-1])
		if err != nil {
			return err
		}
		out = frame
	}
	c.stats.MsgOut.Add(int64(len(m.b)))
	c.stats.WireOut.Add(int64(len(out)))
	_ = c.raw.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.raw.Write(out); err != nil {
		return err
	}
	if m.marker {
		c.framed = true
	}
	return nil
}

// frame encodes one message (without its newline) as a frame.
func (c *Conn) frame(msg []byte) ([]byte, error) {
	flags := byte(0)
	payload := msg
	if len(msg) >= minDeflate {
		if c.zw == nil {
			zw, err := flate.NewWriter(&c.zbuf, deflateLevel)
			if err != nil {
				return nil, err
			}
			c.zw = zw
		}
		c.zbuf.Reset()
		if _, err := c.zw.Write(msg); err != nil {
			return nil, err
		}
		if err := c.zw.Flush(); err != nil {
			return nil, err
		}
		flags, payload = 1, c.zbuf.Bytes()
	}
	hdr := make([]byte, 0, 1+2*binary.MaxVarintLen64+4+len(payload))
	hdr = append(hdr, flags)
	hdr = binary.AppendUvarint(hdr, uint64(len(msg)))
	hdr = binary.AppendUvarint(hdr, uint64(len(payload)))
	hdr = binary.BigEndian.AppendUint32(hdr, crc32.Checksum(msg, castagnoli))
	return append(hdr, payload...), nil
}

// Send enqueues a message; it never blocks the caller. Returns an error only if the connection is
// closed or the queue is full (in which case the connection is dropped as unhealthy).
func (c *Conn) Send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	bulk := len(b) > bulkOver
	switch v.(type) {
	case protocol.SnapshotMsg, protocol.Sync, protocol.Fleet, protocol.Update, protocol.SnapFull, protocol.SnapDelta:
		bulk = true
	}
	return c.enqueue(outMsg{b: append(b, '\n')}, bulk)
}

// SendRaw enqueues one message already marshalled (without its newline). b may be shared with other
// links; it is copied. bulk marks it as bulk data rather than control traffic.
func (c *Conn) SendRaw(b []byte, bulk bool) error {
	if len(b) >= maxLine {
		return fmt.Errorf("message of %d bytes is over the %d-byte limit", len(b), maxLine)
	}
	line := make([]byte, len(b)+1)
	copy(line, b)
	line[len(b)] = '\n'
	return c.enqueue(outMsg{b: line}, bulk || len(b) > bulkOver)
}

func (c *Conn) enqueue(m outMsg, bulk bool) error {
	select {
	case <-c.closed:
		return c.Err()
	default:
	}
	q := c.control
	if bulk && c.priority.Load() {
		q = c.bulk
	}
	select {
	case q <- m:
		return nil
	default:
		err := errors.New("send queue full")
		c.closeWith(err)
		return err
	}
}

// Recv blocks for the next message. idle is how long to wait before treating the peer as dead.
func (c *Conn) Recv(idle time.Duration) ([]byte, error) {
	_ = c.raw.SetReadDeadline(time.Now().Add(idle))
	for {
		if c.inFramed {
			msg, err := c.readFrame()
			if err != nil {
				c.closeWith(err)
				return nil, err
			}
			return msg, nil
		}
		line, n, err := c.readLine()
		if err != nil {
			c.closeWith(err)
			return nil, err
		}
		c.stats.WireIn.Add(int64(n))
		if string(line) == zMarker {
			c.inFramed = true
			continue
		}
		c.stats.MsgIn.Add(int64(n))
		return line, nil
	}
}

func (c *Conn) readLine() ([]byte, int, error) {
	var line []byte
	n := 0
	for {
		chunk, isPrefix, err := c.rd.ReadLine()
		if err != nil {
			return nil, 0, err
		}
		n += len(chunk)
		line = append(line, chunk...)
		if len(line) > maxLine {
			return nil, 0, errors.New("message too large")
		}
		if !isPrefix {
			return line, n + 1, nil
		}
	}
}

func (c *Conn) readFrame() ([]byte, error) {
	flags, err := c.rd.ReadByte()
	if err != nil {
		return nil, err
	}
	msgLen, err := binary.ReadUvarint(c.rd)
	if err != nil {
		return nil, err
	}
	payLen, err := binary.ReadUvarint(c.rd)
	if err != nil {
		return nil, err
	}
	if flags > 1 || msgLen > maxLine || payLen > maxLine+(maxLine>>4)+1024 || (flags == 0 && payLen != msgLen) {
		return nil, fmt.Errorf("bad frame header (flags %d, %d/%d bytes)", flags, msgLen, payLen)
	}
	var sum [4]byte
	if _, err := io.ReadFull(c.rd, sum[:]); err != nil {
		return nil, err
	}
	payload := make([]byte, payLen)
	if _, err := io.ReadFull(c.rd, payload); err != nil {
		return nil, err
	}
	c.stats.WireIn.Add(int64(1 + uvarintLen(msgLen) + uvarintLen(payLen) + 4 + int(payLen)))
	msg := payload
	if flags == 1 {
		if c.zr == nil {
			c.zr = flate.NewReaderDict(bytes.NewReader(payload), c.dict)
		} else if err := c.zr.(flate.Resetter).Reset(bytes.NewReader(payload), c.dict); err != nil {
			return nil, err
		}
		msg = make([]byte, msgLen)
		if _, err := io.ReadFull(c.zr, msg); err != nil {
			return nil, fmt.Errorf("frame does not inflate: %w", err)
		}
	}
	if crc32.Checksum(msg, castagnoli) != binary.BigEndian.Uint32(sum[:]) {
		return nil, ErrChecksum
	}
	if flags == 1 {
		c.dict = appendWindow(c.dict, msg)
	}
	c.stats.MsgIn.Add(int64(len(msg)) + 1)
	return msg, nil
}

// appendWindow keeps the last dictSize bytes of everything deflated so far.
func appendWindow(dict, msg []byte) []byte {
	if len(msg) >= dictSize {
		return append(dict[:0], msg[len(msg)-dictSize:]...)
	}
	if keep := dictSize - len(msg); len(dict) > keep {
		dict = append(dict[:0], dict[len(dict)-keep:]...)
	}
	return append(dict, msg...)
}

func uvarintLen(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

func (c *Conn) closeWith(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.closed)
		_ = c.raw.Close()
	})
}

func (c *Conn) Close() { c.closeWith(errors.New("closed")) }

func (c *Conn) Done() <-chan struct{} { return c.closed }

func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *Conn) RemoteAddr() string { return c.raw.RemoteAddr().String() }
