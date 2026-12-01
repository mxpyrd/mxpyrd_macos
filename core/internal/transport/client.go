package transport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pion/ice/v2"
)

// Logf is an optional progress logger.
type Logf func(format string, args ...interface{})

func (l Logf) printf(format string, args ...interface{}) {
	if l != nil {
		l(format, args...)
	}
}

// ErrHostOffline is returned when no host is registered for the room.
var ErrHostOffline = errors.New("被控端不在线：请确认对方已启动服务，且 ID、服务器和配对凭据一致")

// Dial reaches the host registered under cfg's room and returns a byte
// stream to it, over P2P or the relay as cfg.Mode allows. The caller runs
// the normal password handshake on the result.
func Dial(ctx context.Context, cfg Config, logf Logf) (*Conn, error) {
	if !cfg.Mode.Public() {
		return nil, errors.New("transport.Dial 只用于公网模式")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	serverAddr, _, _ := cfg.serverAddr()

	sc, err := cfg.dialServer(ctx)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = sc.Close()
		}
	}()
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		select {
		case <-ctx.Done():
			_ = sc.Close()
		case <-quit:
		}
	}()

	br := bufio.NewReaderSize(sc, 32<<10)
	_ = sc.SetDeadline(time.Now().Add(30 * time.Second))
	if err := writeFrame(sc, cfg.withAccess(frame{T: tConnect, Key: cfg.roomKey(), Mode: string(cfg.Mode), Ver: protoVersion})); err != nil {
		return nil, fmt.Errorf("发送连接请求失败: %w", err)
	}
	f, err := readFrame(br)
	if err != nil {
		return nil, fmt.Errorf("等待被控端响应失败: %w", err)
	}
	switch f.T {
	case tPaired:
	case tError:
		if f.Msg == "offline" {
			return nil, ErrHostOffline
		}
		return nil, fmt.Errorf("服务器拒绝连接: %s", accessHint(f.Msg))
	default:
		return nil, fmt.Errorf("服务器返回了意外消息 %q", f.T)
	}
	_ = sc.SetDeadline(time.Time{})
	logf.printf("已通过服务器 %s 找到被控端", serverAddr)
	stage := func(t string) {
		if cfg.OnStage != nil {
			cfg.OnStage(t)
		}
	}

	sig := &signal{conn: sc}
	frames := make(chan frame, 64)
	readErr := make(chan error, 1)
	go func() {
		for {
			f, err := readFrame(br)
			if err != nil {
				readErr <- err
				close(frames)
				return
			}
			select {
			case frames <- f:
			case <-quit:
				return
			}
			if f.T == tRelayAck || f.T == tError || f.T == tRelayTo {
				// Raw bytes may follow; stop parsing.
				close(frames)
				return
			}
		}
	}()

	if cfg.Mode != ModeRelay {
		logf.printf("正在尝试 P2P 穿透……")
		if cfg.Mode == ModeP2P {
			stage(fmt.Sprintf("已找到对方，正在尝试 P2P 穿透（最多约 %d 秒）…", int(cfg.p2pTimeout().Seconds())))
		} else {
			stage(fmt.Sprintf("已找到对方，正在尝试 P2P 穿透（最多约 %d 秒，不通就改走服务器中转）…", int(cfg.p2pTimeout().Seconds())))
		}
		conn, perr := dialP2P(ctx, cfg, sig, frames, logf)
		if perr == nil {
			_ = sig.send(frame{T: tP2POK})
			_ = sc.Close()
			ok = true
			logf.printf("P2P 直连已建立：%s", conn.RemoteAddr())
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cfg.Mode == ModeP2P {
			return nil, fmt.Errorf("P2P 穿透失败（可改用“公网自动”或“服务器中转”）: %w", perr)
		}
		logf.printf("P2P 穿透失败（%v），改用服务器中转", perr)
		stage("P2P 穿透不通，正在改走服务器中转…")
	}

	if err := sig.send(frame{T: tRelay}); err != nil {
		return nil, fmt.Errorf("切换到服务器中转失败: %w", err)
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case f, more := <-frames:
			if !more {
				select {
				case err := <-readErr:
					return nil, fmt.Errorf("服务器中转中断: %w", err)
				default:
					return nil, errors.New("服务器中转中断")
				}
			}
			switch f.T {
			case tRelayAck:
				ok = true
				logf.printf("已通过服务器中转连接")
				return newConn(&bufConn{Conn: sc, r: br}, "relay", serverAddr), nil
			case tRelayTo:
				// The ID server hands the session to a relay server.
				logf.printf("服务器分配中继 %s", f.Addr)
				conn, err := joinRelay(ctx, cfg, f.Addr, f.Tok, "v")
				if err != nil {
					return nil, err
				}
				logf.printf("已通过中继 %s 连接", f.Addr)
				return conn, nil
			case tError:
				return nil, fmt.Errorf("服务器中转不可用: %s", f.Msg)
			}
			// Late ICE frames from the host: ignore.
		case <-timer.C:
			return nil, errors.New("等待服务器中转超时")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// dialP2P is the controlling ICE agent. Frames other than answer/cand are
// left for the caller only after failure, so it never consumes relay-ack.
func dialP2P(ctx context.Context, cfg Config, sig *signal, frames <-chan frame, logf Logf) (*Conn, error) {
	if cfg.disableP2P {
		return nil, errors.New("p2p disabled")
	}
	agent, err := newAgent(cfg, logf, cfg.p2pTimeout()+3*time.Second)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = agent.Close()
		}
	}()
	ufrag, pwd, err := agent.GetLocalUserCredentials()
	if err != nil {
		return nil, err
	}
	if err := agent.OnCandidate(func(c ice.Candidate) {
		if c != nil {
			_ = sig.send(frame{T: tCand, Cand: c.Marshal()})
		}
	}); err != nil {
		return nil, err
	}
	if err := sig.send(frame{T: tOffer, Ufrag: ufrag, Pwd: pwd, Mode: string(cfg.Mode)}); err != nil {
		return nil, err
	}
	if err := agent.GatherCandidates(); err != nil {
		return nil, err
	}

	pctx, cancel := context.WithTimeout(ctx, cfg.p2pTimeout())
	defer cancel()

	// Feed remote candidates while the ICE checks run.
	answered := make(chan [2]string, 1)
	refused := ""
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		for {
			select {
			case f, more := <-frames:
				if !more {
					cancel()
					return
				}
				switch f.T {
				case tAnswer:
					select {
					case answered <- [2]string{f.Ufrag, f.Pwd}:
					default:
					}
				case tCand:
					if c, err := ice.UnmarshalCandidate(f.Cand); err == nil {
						_ = agent.AddRemoteCandidate(c)
					}
				case tNoP2P:
					refused = f.Msg
					cancel()
					return
				case tError:
					cancel()
					return
				}
			case <-pctx.Done():
				return
			}
		}
	}()

	var creds [2]string
	select {
	case creds = <-answered:
	case <-pctx.Done():
		<-pumpDone
		if refused != "" {
			return nil, errors.New(refused)
		}
		return nil, errors.New("被控端未响应 P2P 协商")
	}
	ic, err := agent.Dial(pctx, creds[0], creds[1])
	if err != nil {
		cancel()
		<-pumpDone
		return nil, fmt.Errorf("ICE 打洞失败: %w", err)
	}
	remaining := time.Until(deadlineOf(pctx, 5*time.Second))
	if remaining < 3*time.Second {
		remaining = 3 * time.Second
	}
	pc := newICEPacketConn(ic)
	sess, err := kcpDial(pc, remaining)
	cancel()
	<-pumpDone
	if err != nil {
		return nil, fmt.Errorf("P2P 通道验证失败: %w", err)
	}
	keep = true
	conn := newConn(sess, "p2p", selectedPairString(agent), func() { _ = pc.dg.Close() }, func() { _ = agent.Close() })
	conn.dg = pc.dg
	watchICE(agent, func() { _ = conn.Close() })
	return conn, nil
}

func deadlineOf(ctx context.Context, def time.Duration) time.Time {
	if d, ok := ctx.Deadline(); ok {
		return d
	}
	return time.Now().Add(def)
}
