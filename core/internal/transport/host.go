package transport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v2"
)

// Listener keeps the host registered with the coordination server and yields
// one *Conn per viewer, whichever path it arrived by. It satisfies
// net.Listener so the session host can serve it like a TCP listener.
type Listener struct {
	cfg  Config
	logf Logf

	ctx    context.Context
	cancel context.CancelFunc
	conns  chan net.Conn
	wg     sync.WaitGroup

	mu      sync.Mutex
	ctrl    net.Conn
	online  bool
	closeMu sync.Once
	inst    string // identifies this listener across reconnects
	idDone  bool   // the ID server was asked for this device's ID
}

// Listen registers cfg's room with the server. The first registration is
// done synchronously so a wrong address or token-free config fails right away;
// afterwards the listener reconnects on its own with backoff.
func Listen(cfg Config, logf Logf) (*Listener, error) {
	if !cfg.Mode.Public() {
		return nil, errors.New("transport.Listen 只用于公网模式")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &Listener{cfg: cfg, logf: logf, ctx: ctx, cancel: cancel, conns: make(chan net.Conn), inst: randomID()}

	ctrl, br, err := l.register()
	if err != nil {
		cancel()
		return nil, err
	}
	l.wg.Add(1)
	go l.run(ctrl, br)
	return l, nil
}

// Online reports whether the control connection to the server is up.
func (l *Listener) Online() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.online
}

// ensureID asks an ID server for this device's ID once per listener. An old
// server that cannot assign IDs keeps the local one.
func (l *Listener) ensureID() error {
	if l.cfg.DeviceKey == nil || l.idDone {
		return nil
	}
	id, err := RequestID(l.ctx, l.cfg, l.cfg.Room)
	switch {
	case errors.Is(err, ErrIDUnsupported):
		l.logf.printf("服务器为旧版，不分配 ID，继续使用本机 ID %s", l.cfg.Room)
	case err != nil:
		return err
	case id != strings.TrimSpace(l.cfg.Room):
		if strings.TrimSpace(l.cfg.Room) != "" {
			l.logf.printf("ID %s 已被其他设备使用，服务器分配了新 ID %s", l.cfg.Room, id)
		} else {
			l.logf.printf("服务器分配的 ID：%s", id)
		}
		l.cfg.Room = id
		if l.cfg.OnID != nil {
			l.cfg.OnID(id)
		}
	}
	l.idDone = true
	return nil
}

func (l *Listener) register() (net.Conn, *bufio.Reader, error) {
	if err := l.ensureID(); err != nil {
		return nil, nil, err
	}
	dctx, cancel := context.WithTimeout(l.ctx, 15*time.Second)
	defer cancel()
	c, err := l.cfg.dialServer(dctx)
	if err != nil {
		return nil, nil, err
	}
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReaderSize(c, 8<<10)
	reg := frame{T: tRegister, Key: l.cfg.roomKey(), Ver: protoVersion, ID: l.inst}
	if k := l.cfg.DeviceKey; k != nil {
		reg.Room = strings.TrimSpace(l.cfg.Room)
		reg.Pub = DevicePub(k)
		reg.TS = time.Now().Unix()
		reg.Sig = sign(k, regMessage(reg.Key, reg.Room, reg.TS))
	}
	if err := writeFrame(c, l.cfg.withAccess(reg)); err != nil {
		_ = c.Close()
		return nil, nil, fmt.Errorf("注册到服务器失败: %w", err)
	}
	f, err := readFrame(br)
	if err != nil {
		_ = c.Close()
		return nil, nil, fmt.Errorf("注册到服务器失败: %w", err)
	}
	if f.T != tRegistered {
		_ = c.Close()
		return nil, nil, fmt.Errorf("服务器拒绝注册: %s", accessHint(f.Msg))
	}
	_ = c.SetDeadline(time.Time{})
	l.mu.Lock()
	l.ctrl = c
	l.online = true
	l.mu.Unlock()
	return c, br, nil
}

func (l *Listener) run(ctrl net.Conn, br *bufio.Reader) {
	defer l.wg.Done()
	backoff := time.Second
	for {
		if ctrl != nil {
			addr, _, _ := l.cfg.serverAddr()
			l.logf.printf("已在服务器 %s 上线，ID %s（%s）", addr, l.cfg.Room, l.cfg.Mode.Label())
			backoff = time.Second
			err := l.serveControl(ctrl, br)
			_ = ctrl.Close()
			l.mu.Lock()
			l.online = false
			l.ctrl = nil
			l.mu.Unlock()
			if l.ctx.Err() != nil {
				return
			}
			l.logf.printf("与服务器的连接断开（%v），稍后重连", err)
		}
		select {
		case <-l.ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
		var err error
		ctrl, br, err = l.register()
		if err != nil {
			if l.ctx.Err() != nil {
				return
			}
			l.logf.printf("重连服务器失败: %v", err)
			ctrl = nil
		}
	}
}

func (l *Listener) serveControl(ctrl net.Conn, br *bufio.Reader) error {
	sig := &signal{conn: ctrl}
	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if err := sig.send(frame{T: tPing}); err != nil {
					_ = ctrl.Close()
					return
				}
			case <-pingDone:
				return
			}
		}
	}()
	for {
		_ = ctrl.SetReadDeadline(time.Now().Add(75 * time.Second))
		f, err := readFrame(br)
		if err != nil {
			return err
		}
		switch f.T {
		case tIncoming:
			l.wg.Add(1)
			go func(sid, mode string) {
				defer l.wg.Done()
				l.handleIncoming(sid, Mode(mode))
			}(f.SID, f.Mode)
		case tError:
			return fmt.Errorf("服务器: %s", f.Msg)
		}
	}
}

// handleIncoming opens the per-session signalling connection for sid and
// answers whichever path the viewer drives.
func (l *Listener) handleIncoming(sid string, mode Mode) {
	dctx, cancel := context.WithTimeout(l.ctx, 15*time.Second)
	sc, err := l.cfg.dialServer(dctx)
	cancel()
	if err != nil {
		l.logf.printf("响应连接请求失败: %v", err)
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			_ = sc.Close()
		}
	}()
	stopWatch := make(chan struct{})
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(stopWatch) }) }
	defer stop()
	go func() {
		select {
		case <-l.ctx.Done():
			_ = sc.Close()
		case <-stopWatch:
		}
	}()

	br := bufio.NewReaderSize(sc, 32<<10)
	_ = sc.SetDeadline(time.Now().Add(15 * time.Second))
	if err := writeFrame(sc, frame{T: tAccept, Key: l.cfg.roomKey(), SID: sid, Ver: protoVersion}); err != nil {
		return
	}
	f, err := readFrame(br)
	if err != nil || f.T != tPaired {
		return
	}
	_ = sc.SetDeadline(time.Time{})
	sig := &signal{conn: sc}

	var (
		agent     *ice.Agent
		p2pCancel context.CancelFunc = func() {}
		p2pMu     sync.Mutex
		p2pConn   *Conn
	)
	defer func() { p2pCancel() }()
	cleanupAgent := func() {
		p2pMu.Lock()
		delivered := p2pConn != nil
		p2pMu.Unlock()
		if agent != nil && !delivered {
			_ = agent.Close()
		}
	}

	for {
		// Signalling should never sit idle for long: the viewer either
		// finishes P2P, asks for the relay, or gives up.
		_ = sc.SetReadDeadline(time.Now().Add(60 * time.Second))
		f, err := readFrame(br)
		if err != nil {
			cleanupAgent()
			return
		}
		switch f.T {
		case tOffer:
			if agent != nil {
				continue
			}
			if l.cfg.Mode == ModeRelay || l.cfg.disableP2P {
				// This host only accepts relayed sessions.
				_ = sig.send(frame{T: tNoP2P, Msg: "被控端设置为仅服务器中转"})
				continue
			}
			a, err := newAgent(l.cfg, l.logf, MaxP2PTimeout+5*time.Second)
			if err != nil {
				l.logf.printf("创建 P2P 代理失败: %v", err)
				continue
			}
			agent = a
			ufrag, pwd, _ := agent.GetLocalUserCredentials()
			_ = agent.OnCandidate(func(c ice.Candidate) {
				if c != nil {
					_ = sig.send(frame{T: tCand, Cand: c.Marshal()})
				}
			})
			if err := sig.send(frame{T: tAnswer, Ufrag: ufrag, Pwd: pwd}); err != nil {
				cleanupAgent()
				return
			}
			_ = agent.GatherCandidates()
			pctx, pcancel := context.WithTimeout(l.ctx, MaxP2PTimeout+5*time.Second)
			p2pCancel = pcancel
			go func(a *ice.Agent, rufrag, rpwd string, pctx context.Context) {
				ic, err := a.Accept(pctx, rufrag, rpwd)
				if err != nil {
					return
				}
				pc := newICEPacketConn(ic)
				sess, kl, err := kcpAccept(pc, time.Until(deadlineOf(pctx, 5*time.Second)))
				if err != nil {
					return
				}
				conn := newConn(sess, "p2p", selectedPairString(a), func() { _ = kl.Close() }, func() { _ = pc.dg.Close() }, func() { _ = a.Close() })
				conn.dg = pc.dg
				watchICE(a, func() { _ = conn.Close() })
				p2pMu.Lock()
				p2pConn = conn
				p2pMu.Unlock()
				if !l.deliver(conn) {
					_ = conn.Close()
				}
			}(agent, f.Ufrag, f.Pwd, pctx)
		case tCand:
			if agent != nil {
				if c, err := ice.UnmarshalCandidate(f.Cand); err == nil {
					_ = agent.AddRemoteCandidate(c)
				}
			}
		case tP2POK:
			// The direct path is verified on the viewer side; the session
			// is (or is about to be) delivered by the accept goroutine.
			return
		case tRelayTo:
			// The ID server moved the session to a relay server.
			p2pCancel()
			cleanupAgent()
			l.logf.printf("服务器分配中继 %s", f.Addr)
			conn, err := joinRelay(l.ctx, l.cfg, f.Addr, f.Tok, "h")
			if err != nil {
				l.logf.printf("连接中继失败: %v", err)
				return
			}
			if !l.deliver(conn) {
				_ = conn.Close()
			}
			return
		case tRelay:
			p2pCancel()
			p2pMu.Lock()
			stale := p2pConn
			p2pMu.Unlock()
			if stale != nil {
				_ = stale.Close()
			} else if agent != nil {
				_ = agent.Close()
			}
			if err := sig.send(frame{T: tRelayAck}); err != nil {
				return
			}
			_ = sc.SetDeadline(time.Time{})
			addr, _, _ := l.cfg.serverAddr()
			conn := newConn(&bufConn{Conn: sc, r: br}, "relay", addr)
			handedOff = true
			stop()
			if !l.deliver(conn) {
				_ = conn.Close()
			}
			return
		}
	}
}

func (l *Listener) deliver(c net.Conn) bool {
	select {
	case l.conns <- c:
		return true
	case <-l.ctx.Done():
		return false
	case <-time.After(30 * time.Second):
		return false
	}
}

// Accept waits for the next viewer.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
}

// Close unregisters from the server and stops accepting.
func (l *Listener) Close() error {
	l.closeMu.Do(func() {
		l.cancel()
		l.mu.Lock()
		if l.ctrl != nil {
			_ = l.ctrl.Close()
		}
		l.mu.Unlock()
	})
	return nil
}

// Addr describes the room rather than a socket.
func (l *Listener) Addr() net.Addr {
	return pathAddr{path: string(l.cfg.Mode), addr: l.cfg.Room}
}
