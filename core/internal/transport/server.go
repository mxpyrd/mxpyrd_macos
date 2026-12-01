package transport

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/stun"
)

// Server is the coordination + relay server. It pairs hosts and viewers by
// room key, forwards ICE signalling between them and, on request, turns the
// viewer's connection into a raw relay pipe to the host.
type Server struct {
	// AccessKey (v1.26): when set, registrations, connections and ID
	// requests must prove they know it (access.go). AllowNoAccessKey still
	// lets clients without a key in (for the switch-over period).
	AccessKey        []byte
	AllowNoAccessKey bool
	// Logf receives one line per notable event; nil discards.
	Logf Logf
	// PairTimeout is how long a viewer waits for the host to pick up.
	PairTimeout time.Duration
	// MaxRelays caps concurrent relayed sessions; 0 means unlimited.
	MaxRelays int

	// The fields below are set by mxpy_rd_server; left zero, the server
	// behaves exactly like the classic all-in-one mxpyrd-relay.

	// Registry hands out device IDs and guards registrations. nil = clients
	// pick their own IDs and the first live host keeps a room.
	Registry Registry
	// Balancer picks the relay for a session whose two ends both speak
	// protocol v2. nil = this server relays every session itself.
	Balancer Balancer
	// RelaySecret verifies join tickets from clients sent here by an ID
	// server; empty = this server does not act as a remote relay.
	RelaySecret []byte
	// RelayOnly refuses registrations and connects: a pure relay node.
	RelayOnly bool

	mu      sync.Mutex
	hosts   map[string]*hostEntry
	pending map[string]*pendingSess
	joins   map[string]*joinWait
	relays  atomic.Int32
	nextID  atomic.Uint64
}

type hostEntry struct {
	id   uint64
	inst string // the registering Listener's instance id ("" for old clients)
	sig  *signal
	// seen is the unix-nano time of the last frame from the host; it pings
	// every 20 s, so an entry silent for hostStaleAfter is presumed dead.
	seen atomic.Int64
}

// hostStaleAfter is how long a silent registration still holds its room
// against a different host instance.
const hostStaleAfter = 45 * time.Second

// msgRoomBusy is shown to the operator whose host lost the room race.
const msgRoomBusy = "该 ID 已有另一台被控端在线，请换一个 ID"

// Registry is the ID server's device database.
type Registry interface {
	// RequestID returns the ID bound to pub: want when it is free or already
	// pub's, otherwise a newly allocated one.
	RequestID(pub, want string) (string, error)
	// ClaimKey is asked before a host registers room key. pub is "" for old
	// clients without a device key. An error refuses the registration.
	ClaimKey(key, room, pub string) error
}

// Balancer chooses where a session is relayed.
type Balancer interface {
	// Pick returns the relay address for session sid, or self=true to relay
	// here. ok=false means no relay has room.
	Pick(sid string) (addr string, self bool, ok bool)
	// Done tells the balancer a session sent to addr has been handed off
	// (used for optimistic load accounting until the next poll).
	Done(addr string)
}

type hostSide struct {
	conn net.Conn
	br   *bufio.Reader
	ver  int
}

type pendingSess struct {
	key string
	ch  chan hostSide
}

// joinWait is one end of a remote-relay session waiting for the other.
type joinWait struct {
	side string
	conn net.Conn
	br   *bufio.Reader
	peer chan *joinWait
}

func (s *Server) init() {
	s.mu.Lock()
	if s.hosts == nil {
		s.hosts = map[string]*hostEntry{}
		s.pending = map[string]*pendingSess{}
		s.joins = map[string]*joinWait{}
	}
	s.mu.Unlock()
}

// Relays reports the number of active relayed sessions.
func (s *Server) Relays() int { return int(s.relays.Load()) }

// Serve accepts connections on ln until it is closed.
func (s *Server) Serve(ln net.Listener) error {
	s.init()
	for {
		c, err := ln.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		go s.handle(c)
	}
}

func (s *Server) handle(c net.Conn) {
	if tcp, ok := c.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(30 * time.Second)
	}
	owned := true
	defer func() {
		if owned {
			_ = c.Close()
		}
	}()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	br := bufio.NewReaderSize(c, 32<<10)
	f, err := readFrame(br)
	if err != nil {
		return
	}
	switch f.T {
	case tStatus:
		_ = writeFrame(c, frame{T: tStatus, N: s.Relays(), Max: s.MaxRelays, Ver: protoVersion})
		return
	case tJoin:
		owned = !s.serveJoin(c, br, f)
		return
	case tRequestID:
		s.serveRequestID(c, f)
		return
	}
	if s.RelayOnly {
		_ = writeFrame(c, frame{T: tError, Msg: "该服务器只做中继，请在客户端填写 ID 服务器地址"})
		return
	}
	if f.T == tRegister || f.T == tConnect {
		if err := s.checkAccess(f, time.Now()); err != nil {
			s.Logf.printf("%s from %s refused: %v", f.T, c.RemoteAddr(), err)
			_ = writeFrame(c, frame{T: tError, Msg: err.Error()})
			return
		}
	}
	if len(f.Key) != 64 {
		_ = writeFrame(c, frame{T: tError, Msg: "bad key"})
		return
	}
	switch f.T {
	case tRegister:
		s.serveHost(c, br, f)
	case tConnect:
		s.serveViewer(c, br, f)
	case tAccept:
		owned = !s.acceptSession(c, br, f)
	default:
		_ = writeFrame(c, frame{T: tError, Msg: "unknown request"})
	}
}

// serveRequestID answers a device asking for its ID.
func (s *Server) serveRequestID(c net.Conn, f frame) {
	if s.Registry == nil || s.RelayOnly {
		_ = writeFrame(c, frame{T: tError, Msg: "unknown request"})
		return
	}
	if err := s.checkAccess(f, time.Now()); err != nil {
		s.Logf.printf("id request from %s refused: %v", c.RemoteAddr(), err)
		_ = writeFrame(c, frame{T: tError, Msg: err.Error()})
		return
	}
	if err := verifySig(f.Pub, idMessage(f.Pub, f.Room, f.TS), f.Sig, f.TS, time.Now()); err != nil {
		_ = writeFrame(c, frame{T: tError, Msg: err.Error()})
		return
	}
	id, err := s.Registry.RequestID(f.Pub, strings.TrimSpace(f.Room))
	if err != nil {
		s.Logf.printf("id request from %s refused: %v", c.RemoteAddr(), err)
		_ = writeFrame(c, frame{T: tError, Msg: err.Error()})
		return
	}
	s.Logf.printf("id %s -> device %s from %s", id, short(f.Pub), c.RemoteAddr())
	_ = writeFrame(c, frame{T: tAssigned, Room: id, Ver: protoVersion})
}

func (s *Server) serveHost(c net.Conn, br *bufio.Reader, req frame) {
	key := req.Key
	if s.Registry != nil {
		pub := ""
		if req.Pub != "" {
			if err := verifySig(req.Pub, regMessage(key, req.Room, req.TS), req.Sig, req.TS, time.Now()); err != nil {
				_ = writeFrame(c, frame{T: tError, Msg: err.Error()})
				return
			}
			pub = req.Pub
		}
		if err := s.Registry.ClaimKey(key, strings.TrimSpace(req.Room), pub); err != nil {
			s.Logf.printf("host refused %s from %s: %v", short(key), c.RemoteAddr(), err)
			_ = writeFrame(c, frame{T: tError, Msg: err.Error()})
			return
		}
	}
	e := &hostEntry{id: s.nextID.Add(1), inst: req.ID, sig: &signal{conn: c}}
	e.seen.Store(time.Now().UnixNano())
	s.mu.Lock()
	old := s.hosts[key]
	if old != nil && (req.ID == "" || old.inst != req.ID) &&
		time.Since(time.Unix(0, old.seen.Load())) < hostStaleAfter {
		// A different, live host already holds the room. Replacing it
		// would make the two kick each other off forever, so the newcomer
		// is refused instead.
		s.mu.Unlock()
		s.Logf.printf("host refused %s from %s: room busy", short(key), c.RemoteAddr())
		_ = writeFrame(c, frame{T: tError, Msg: msgRoomBusy})
		return
	}
	s.hosts[key] = e
	s.mu.Unlock()
	if old != nil {
		// The same host reconnecting, or a dead registration: replace it.
		_ = old.sig.conn.Close()
	}
	defer func() {
		s.mu.Lock()
		if s.hosts[key] == e {
			delete(s.hosts, key)
		}
		s.mu.Unlock()
	}()
	s.Logf.printf("host online %s from %s", short(key), c.RemoteAddr())
	defer s.Logf.printf("host offline %s", short(key))

	if err := e.sig.send(frame{T: tRegistered}); err != nil {
		return
	}
	for {
		_ = c.SetReadDeadline(time.Now().Add(90 * time.Second))
		f, err := readFrame(br)
		if err != nil {
			return
		}
		e.seen.Store(time.Now().UnixNano())
		if f.T == tPing {
			if e.sig.send(frame{T: tPong}) != nil {
				return
			}
		}
	}
}

func (s *Server) serveViewer(c net.Conn, br *bufio.Reader, req frame) {
	s.mu.Lock()
	host := s.hosts[req.Key]
	s.mu.Unlock()
	if host == nil {
		_ = writeFrame(c, frame{T: tError, Msg: "offline"})
		return
	}
	sid := randomID()
	p := &pendingSess{key: req.Key, ch: make(chan hostSide, 1)}
	viewerVer := req.Ver
	s.mu.Lock()
	s.pending[sid] = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, sid)
		s.mu.Unlock()
	}()
	if err := host.sig.send(frame{T: tIncoming, SID: sid, Mode: req.Mode}); err != nil {
		_ = writeFrame(c, frame{T: tError, Msg: "offline"})
		return
	}
	timeout := s.PairTimeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	var hs hostSide
	select {
	case hs = <-p.ch:
	case <-time.After(timeout):
		_ = writeFrame(c, frame{T: tError, Msg: "被控端未响应"})
		return
	}
	defer hs.conn.Close()

	_ = c.SetDeadline(time.Time{})
	_ = hs.conn.SetDeadline(time.Time{})
	if writeFrame(c, frame{T: tPaired}) != nil || writeFrame(hs.conn, frame{T: tPaired}) != nil {
		return
	}
	s.Logf.printf("session %s paired %s <-> %s", short(sid), c.RemoteAddr(), hs.conn.RemoteAddr())
	s.bridge(sid, c, br, hs.conn, hs.br, viewerVer >= 2 && hs.ver >= 2)
}

func (s *Server) acceptSession(c net.Conn, br *bufio.Reader, f frame) bool {
	s.mu.Lock()
	p := s.pending[f.SID]
	if p != nil && p.key == f.Key {
		delete(s.pending, f.SID)
	} else {
		p = nil
	}
	s.mu.Unlock()
	if p == nil {
		_ = writeFrame(c, frame{T: tError, Msg: "no such session"})
		return false
	}
	p.ch <- hostSide{conn: c, br: br, ver: f.Ver}
	return true
}

// bridge forwards signalling frames until each side switches to raw bytes.
// Only the viewer may start the relay (tRelay) and only the host completes
// it (tRelayAck); everything after those frames is copied verbatim.
// When canRedirect (both ends speak v2) and a Balancer is set, the viewer's
// relay request is answered with relay-to instead, sending both ends to the
// relay the balancer picked.
func (s *Server) bridge(sid string, v net.Conn, vbr *bufio.Reader, h net.Conn, hbr *bufio.Reader, canRedirect bool) {
	var relayed atomic.Bool
	var counted atomic.Bool
	done := make(chan struct{}, 2)
	var bytesV2H, bytesH2V int64

	vw, hw := &signal{conn: v}, &signal{conn: h}
	pump := func(src net.Conn, sbr *bufio.Reader, srcW, dstW *signal, switchOn string, fromViewer bool, n *int64) {
		defer func() { done <- struct{}{} }()
		for {
			if !relayed.Load() {
				_ = src.SetReadDeadline(time.Now().Add(90 * time.Second))
			}
			f, err := readFrame(sbr)
			if err != nil {
				return
			}
			switch f.T {
			case tOffer, tAnswer, tCand, tP2POK, tNoP2P:
			case tRelay:
				if !fromViewer {
					continue
				}
				if s.Balancer != nil {
					addr, self, ok := s.Balancer.Pick(sid)
					switch {
					case !ok:
						_ = srcW.send(frame{T: tError, Msg: "所有中继服务器都已满，请稍后再试"})
						return
					case !self && canRedirect:
						tok := MakeRelayTicket(s.RelaySecret, sid, time.Now().Add(60*time.Second))
						_ = srcW.send(frame{T: tRelayTo, Addr: addr, Tok: tok})
						_ = dstW.send(frame{T: tRelayTo, Addr: addr, Tok: tok})
						s.Balancer.Done(addr)
						s.Logf.printf("session %s sent to relay %s", short(sid), addr)
						return
					case !self:
						// An old client cannot follow relay-to: relay here.
						s.Logf.printf("session %s relayed here (old client cannot use relay %s)", short(sid), addr)
					}
				}
				if s.MaxRelays > 0 && int(s.relays.Load()) >= s.MaxRelays {
					_ = srcW.send(frame{T: tError, Msg: "服务器中转连接数已满"})
					return
				}
				if counted.CompareAndSwap(false, true) {
					s.relays.Add(1)
				}
				relayed.Store(true)
			case tRelayAck:
				if fromViewer || !relayed.Load() {
					continue
				}
			default:
				continue
			}
			if err := dstW.send(f); err != nil {
				return
			}
			if f.T == switchOn {
				break
			}
		}
		_ = src.SetReadDeadline(time.Time{})
		*n, _ = io.Copy(lockedWriter{dstW}, sbr)
	}
	go pump(v, vbr, vw, hw, tRelay, true, &bytesV2H)
	go pump(h, hbr, hw, vw, tRelayAck, false, &bytesH2V)
	<-done
	_ = v.Close()
	_ = h.Close()
	<-done
	if counted.Load() {
		s.relays.Add(-1)
		s.Logf.printf("relay %s closed: %d bytes up, %d bytes down", short(sid), bytesV2H, bytesH2V)
	}
}

// serveJoin pairs the two ends of a session an ID server sent here. It
// returns true when it took ownership of c.
func (s *Server) serveJoin(c net.Conn, br *bufio.Reader, f frame) bool {
	if len(s.RelaySecret) == 0 {
		_ = writeFrame(c, frame{T: tError, Msg: "该服务器未开启中继（未配置 secret）"})
		return false
	}
	sid, err := checkRelayTicket(s.RelaySecret, f.Tok, time.Now())
	if err != nil || (f.Mode != "v" && f.Mode != "h") {
		if err == nil {
			err = errors.New("bad side")
		}
		_ = writeFrame(c, frame{T: tError, Msg: err.Error()})
		return false
	}
	me := &joinWait{side: f.Mode, conn: c, br: br, peer: make(chan *joinWait, 1)}
	s.mu.Lock()
	other := s.joins[sid]
	if other != nil && other.side == me.side {
		s.mu.Unlock()
		_ = writeFrame(c, frame{T: tError, Msg: "重复的中继请求"})
		return false
	}
	if other == nil {
		s.joins[sid] = me
		s.mu.Unlock()
		select {
		case <-me.peer:
			return true // the other end's goroutine bridges both
		case <-time.After(20 * time.Second):
			s.mu.Lock()
			if s.joins[sid] == me {
				delete(s.joins, sid)
				s.mu.Unlock()
				_ = writeFrame(c, frame{T: tError, Msg: "对方未连到中继"})
				return false
			}
			s.mu.Unlock()
			<-me.peer
			return true
		}
	}
	delete(s.joins, sid)
	s.mu.Unlock()
	other.peer <- me
	defer other.conn.Close()
	defer c.Close()
	if s.MaxRelays > 0 && int(s.relays.Load()) >= s.MaxRelays {
		_ = writeFrame(c, frame{T: tError, Msg: "服务器中转连接数已满"})
		_ = writeFrame(other.conn, frame{T: tError, Msg: "服务器中转连接数已满"})
		return true
	}
	_ = c.SetDeadline(time.Time{})
	_ = other.conn.SetDeadline(time.Time{})
	if writeFrame(c, frame{T: tRelayAck}) != nil || writeFrame(other.conn, frame{T: tRelayAck}) != nil {
		return true
	}
	s.relays.Add(1)
	defer s.relays.Add(-1)
	s.Logf.printf("relay %s joined %s <-> %s", short(sid), c.RemoteAddr(), other.conn.RemoteAddr())
	done := make(chan int64, 2)
	cp := func(dst net.Conn, src *bufio.Reader) {
		n, _ := io.Copy(dst, src)
		_ = dst.Close()
		done <- n
	}
	go cp(other.conn, br)
	go cp(c, other.br)
	a := <-done
	_ = c.Close()
	_ = other.conn.Close()
	b := <-done
	s.Logf.printf("relay %s closed: %d + %d bytes", short(sid), a, b)
	return true
}

// ServeSTUN answers STUN binding requests on pc so clients can learn their
// public (server-reflexive) address without any third-party STUN server.
func ServeSTUN(pc net.PacketConn) error {
	buf := make([]byte, 1500)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			return err
		}
		ua, ok := addr.(*net.UDPAddr)
		if !ok || !stun.IsMessage(buf[:n]) {
			continue
		}
		m := &stun.Message{Raw: append([]byte(nil), buf[:n]...)}
		if err := m.Decode(); err != nil || m.Type != stun.BindingRequest {
			continue
		}
		resp, err := stun.Build(
			stun.NewTransactionIDSetter(m.TransactionID),
			stun.BindingSuccess,
			&stun.XORMappedAddress{IP: ua.IP, Port: ua.Port},
			stun.Fingerprint,
		)
		if err != nil {
			continue
		}
		_, _ = pc.WriteTo(resp.Raw, addr)
	}
}

func randomID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// lockedWriter shares a signal's write lock so raw relay bytes never
// interleave with a frame written by the other direction.
type lockedWriter struct{ s *signal }

func (w lockedWriter) Write(p []byte) (int, error) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	return w.s.conn.Write(p)
}
