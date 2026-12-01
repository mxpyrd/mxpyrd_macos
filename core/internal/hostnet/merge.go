// Package hostnet holds the small, platform independent helpers behind the
// simplified main window: one listener that accepts viewers from the LAN and
// from the public server at the same time, and the parsing of the single
// "对方 ID 或 IP" field.
package hostnet

import (
	"errors"
	"net"
	"sync"
)

// Merged fans several listeners into one, so a session.Host can serve LAN
// viewers and public (P2P / relay) viewers at once. Listeners can be added
// after the host started serving; the first one added is the primary and
// decides Addr (the host opens its LAN UDP socket next to that address).
type Merged struct {
	conns chan net.Conn
	done  chan struct{}

	mu     sync.Mutex
	lns    []net.Listener
	closed bool
	once   sync.Once
	// OnLost, when set, is called (from a background goroutine) when a
	// listener other than the merged one itself stops accepting.
	OnLost func(ln net.Listener, err error)
}

// ErrClosed is returned by Accept after Close.
var ErrClosed = errors.New("listener closed")

// NewMerged returns an empty merged listener.
func NewMerged() *Merged {
	return &Merged{conns: make(chan net.Conn), done: make(chan struct{})}
}

// Add starts accepting from ln. It closes ln and returns false when the
// merged listener is already closed.
func (m *Merged) Add(ln net.Listener) bool {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = ln.Close()
		return false
	}
	m.lns = append(m.lns, ln)
	m.mu.Unlock()
	go m.loop(ln)
	return true
}

// Remove closes ln and stops accepting from it.
func (m *Merged) Remove(ln net.Listener) {
	m.mu.Lock()
	for i, l := range m.lns {
		if l == ln {
			m.lns = append(m.lns[:i], m.lns[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	_ = ln.Close()
}

// Len reports how many listeners are active.
func (m *Merged) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.lns)
}

func (m *Merged) loop(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			m.mu.Lock()
			closed := m.closed
			present := false
			for i, l := range m.lns {
				if l == ln {
					present = true
					m.lns = append(m.lns[:i], m.lns[i+1:]...)
					break
				}
			}
			m.mu.Unlock()
			_ = ln.Close()
			if !closed && present && m.OnLost != nil {
				m.OnLost(ln, err)
			}
			return
		}
		select {
		case m.conns <- c:
		case <-m.done:
			_ = c.Close()
			return
		}
	}
}

// Accept returns the next connection from any listener.
func (m *Merged) Accept() (net.Conn, error) {
	select {
	case c := <-m.conns:
		return c, nil
	case <-m.done:
		return nil, ErrClosed
	}
}

// Close closes every listener.
func (m *Merged) Close() error {
	m.once.Do(func() {
		m.mu.Lock()
		m.closed = true
		lns := m.lns
		m.lns = nil
		m.mu.Unlock()
		close(m.done)
		for _, ln := range lns {
			_ = ln.Close()
		}
	})
	return nil
}

// Addr is the address of the first listener still open, or an empty TCP
// address when there is none.
func (m *Merged) Addr() net.Addr {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.lns) > 0 {
		return m.lns[0].Addr()
	}
	return &net.TCPAddr{}
}
