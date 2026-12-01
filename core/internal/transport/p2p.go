package transport

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"mxpyrd/internal/dgram"

	"github.com/pion/ice/v2"
	"github.com/pion/logging"
	"github.com/pion/stun"
	kcp "github.com/xtaci/kcp-go/v5"
)

// Bytes exchanged over a fresh KCP stream to prove the direct path carries
// data both ways before the session commits to it.
var (
	p2pHello = []byte("LRDP2P1?")
	p2pReady = []byte("LRDP2P1!")
)

const kcpMTU = 1200

func quietLogger() logging.LoggerFactory {
	f := logging.NewDefaultLoggerFactory()
	f.DefaultLogLevel = logging.LogLevelDisabled
	return f
}

// newAgent creates the ICE agent; failed is how long checks may go without
// success: a little past the viewer's own p2p_timeout on the viewer side, and
// the longest any viewer may ask for on the host side, since the viewer
// decides when to give up.
func newAgent(cfg Config, logf Logf, failed time.Duration) (*ice.Agent, error) {
	var urls []*stun.URI
	for _, s := range cfg.stunURLs() {
		u, err := stun.ParseURI(s)
		if err == nil {
			urls = append(urls, u)
		}
	}
	disconnected := 6 * time.Second
	keepalive := 2 * time.Second
	types := []ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive}
	ifaceFilter, ipFilter, skipped := nicFilters(cfg)
	if len(skipped) > 0 {
		logf.printf("P2P 跳过虚拟网卡：%s（要用某块就在配置文件 [network] 里设 p2p_use_nics = 名称关键字，全部不跳过设 p2p_skip_virtual = no）", strings.Join(skipped, "、"))
	}
	return ice.NewAgent(&ice.AgentConfig{
		Urls:                urls,
		NetworkTypes:        []ice.NetworkType{ice.NetworkTypeUDP4, ice.NetworkTypeUDP6},
		CandidateTypes:      types,
		MulticastDNSMode:    ice.MulticastDNSModeDisabled,
		DisconnectedTimeout: &disconnected,
		FailedTimeout:       &failed,
		KeepaliveInterval:   &keepalive,
		IncludeLoopback:     cfg.IncludeLoopback,
		InterfaceFilter:     ifaceFilter,
		IPFilter:            ipFilter,
		LoggerFactory:       quietLogger(),
	})
}

// icePacketConn lets kcp-go run on top of an established ICE pair. The pair
// is a single 5-tuple, so the address arguments are fixed. Video datagrams
// (dgram.Magic) share the socket: ReadFrom hands them to dg instead of KCP.
type icePacketConn struct {
	c     *ice.Conn
	raddr net.Addr
	dg    *dgram.Queue
}

func newICEPacketConn(ic *ice.Conn) *icePacketConn {
	p := &icePacketConn{c: ic, raddr: ic.RemoteAddr()}
	p.dg = dgram.NewQueue(func(b []byte) error {
		_, err := ic.Write(b)
		return err
	})
	return p
}

func (p *icePacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, err := p.c.Read(b)
		if err == nil && dgram.IsVideo(b[:n]) {
			p.dg.Push(b[:n])
			continue
		}
		return n, p.raddr, err
	}
}
func (p *icePacketConn) WriteTo(b []byte, _ net.Addr) (int, error) { return p.c.Write(b) }

// Close is a no-op: the ICE agent owns the socket and is closed separately.
func (p *icePacketConn) Close() error                     { return nil }
func (p *icePacketConn) LocalAddr() net.Addr              { return p.c.LocalAddr() }
func (p *icePacketConn) SetDeadline(time.Time) error      { return nil }
func (p *icePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (p *icePacketConn) SetWriteDeadline(time.Time) error { return nil }

func tuneKCP(s *kcp.UDPSession) {
	s.SetStreamMode(true)
	s.SetWriteDelay(false)
	s.SetNoDelay(1, 10, 2, 1)
	s.SetWindowSize(2048, 2048)
	s.SetMtu(kcpMTU)
	s.SetACKNoDelay(true)
}

func randomConv() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

// kcpDial runs the viewer side of the KCP stream and verifies it.
func kcpDial(pc *icePacketConn, timeout time.Duration) (*kcp.UDPSession, error) {
	sess, err := kcp.NewConn3(randomConv(), pc.raddr, nil, 0, 0, pc)
	if err != nil {
		return nil, err
	}
	tuneKCP(sess)
	_ = sess.SetDeadline(time.Now().Add(timeout))
	if _, err := sess.Write(p2pHello); err != nil {
		_ = sess.Close()
		return nil, err
	}
	got := make([]byte, len(p2pReady))
	if _, err := io.ReadFull(sess, got); err != nil {
		_ = sess.Close()
		return nil, err
	}
	if string(got) != string(p2pReady) {
		_ = sess.Close()
		return nil, errors.New("p2p verification mismatch")
	}
	_ = sess.SetDeadline(time.Time{})
	return sess, nil
}

// kcpAccept runs the host side of the KCP stream and verifies it.
func kcpAccept(pc *icePacketConn, timeout time.Duration) (*kcp.UDPSession, *kcp.Listener, error) {
	l, err := kcp.ServeConn(nil, 0, 0, pc)
	if err != nil {
		return nil, nil, err
	}
	_ = l.SetReadDeadline(time.Now().Add(timeout))
	sess, err := l.AcceptKCP()
	if err != nil {
		_ = l.Close()
		return nil, nil, err
	}
	tuneKCP(sess)
	_ = sess.SetDeadline(time.Now().Add(timeout))
	got := make([]byte, len(p2pHello))
	if _, err := io.ReadFull(sess, got); err != nil || string(got) != string(p2pHello) {
		_ = sess.Close()
		_ = l.Close()
		if err == nil {
			err = errors.New("p2p verification mismatch")
		}
		return nil, nil, err
	}
	if _, err := sess.Write(p2pReady); err != nil {
		_ = sess.Close()
		_ = l.Close()
		return nil, nil, err
	}
	_ = sess.SetDeadline(time.Time{})
	return sess, l, nil
}

// signal serialises frame writes on a signalling connection; ICE candidate
// callbacks and the frame loop write concurrently.
type signal struct {
	mu   sync.Mutex
	conn net.Conn
}

func (s *signal) send(f frame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	err := writeFrame(s.conn, f)
	_ = s.conn.SetWriteDeadline(time.Time{})
	return err
}

// watchICE closes c once the ICE pair fails, so a dead direct path surfaces
// as a read error instead of a long session timeout.
func watchICE(agent *ice.Agent, closeFn func()) {
	_ = agent.OnConnectionStateChange(func(st ice.ConnectionState) {
		if st == ice.ConnectionStateFailed || st == ice.ConnectionStateClosed {
			go closeFn()
		}
	})
}

func selectedPairString(agent *ice.Agent) string {
	p, err := agent.GetSelectedCandidatePair()
	if err != nil || p == nil || p.Remote == nil {
		return ""
	}
	return net.JoinHostPort(p.Remote.Address(), itoa(p.Remote.Port()))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
