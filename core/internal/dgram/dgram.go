// Package dgram defines the unreliable datagram path a session may use for
// video next to its reliable message stream, and the wire marker that keeps
// those datagrams apart from KCP traffic on a shared P2P socket.
package dgram

import (
	"errors"
	"sync"
)

// Path sends and receives whole datagrams to and from the peer. Packets may
// be lost, duplicated or reordered. Implementations are safe for one reader
// and several writers.
type Path interface {
	WritePacket(b []byte) error
	// ReadPacket blocks for the next packet and copies it into b.
	ReadPacket(b []byte) (int, error)
	Close() error
}

// Provider is implemented by connections that carry a datagram path to the
// same peer (the P2P transport).
type Provider interface {
	DatagramPath() Path
}

// Magic starts every video datagram. Its fifth byte is zero: a KCP segment
// carries its command (81..84) there, so the two can share one UDP socket
// without ever being confused.
var Magic = [5]byte{'L', 'R', 'V', '1', 0}

// IsVideo reports whether b starts with Magic.
func IsVideo(b []byte) bool {
	return len(b) >= len(Magic) && b[0] == Magic[0] && b[1] == Magic[1] &&
		b[2] == Magic[2] && b[3] == Magic[3] && b[4] == Magic[4]
}

// ErrClosed is returned by a closed path.
var ErrClosed = errors.New("datagram path closed")

// Queue is a Path fed by a demultiplexer: Push hands it packets, the session
// reads them with ReadPacket, and writes go to send. A full queue drops the
// packet, which is exactly what UDP would do.
type Queue struct {
	ch   chan []byte
	send func([]byte) error
	once sync.Once
	done chan struct{}
}

// NewQueue returns a Queue that sends with send.
func NewQueue(send func([]byte) error) *Queue {
	return &Queue{ch: make(chan []byte, 1024), send: send, done: make(chan struct{})}
}

// Push queues a copy of b for ReadPacket.
func (q *Queue) Push(b []byte) {
	select {
	case <-q.done:
		return
	default:
	}
	c := make([]byte, len(b))
	copy(c, b)
	select {
	case q.ch <- c:
	default:
	}
}

func (q *Queue) WritePacket(b []byte) error {
	select {
	case <-q.done:
		return ErrClosed
	default:
	}
	return q.send(b)
}

func (q *Queue) ReadPacket(b []byte) (int, error) {
	select {
	case <-q.done:
		return 0, ErrClosed
	case p := <-q.ch:
		return copy(b, p), nil
	}
}

func (q *Queue) Close() error {
	q.once.Do(func() { close(q.done) })
	return nil
}
