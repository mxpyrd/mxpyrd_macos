package transport

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrIDUnsupported means the server is an old mxpyrd-relay that does not
// hand out IDs; the caller keeps its locally generated ID.
var ErrIDUnsupported = errors.New("服务器不支持分配 ID")

// sigWindow is how far a signed request's time may be from the server's.
const sigWindow = 10 * time.Minute

// NewDeviceKey makes a fresh device identity.
func NewDeviceKey() ed25519.PrivateKey {
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return k
}

// DeviceKeyHex is the form saved in the INI file (the 32 byte seed).
func DeviceKeyHex(k ed25519.PrivateKey) string { return hex.EncodeToString(k.Seed()) }

// ParseDeviceKey reads DeviceKeyHex output.
func ParseDeviceKey(s string) (ed25519.PrivateKey, error) {
	b, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != ed25519.SeedSize {
		return nil, errors.New("设备密钥格式错误")
	}
	return ed25519.NewKeyFromSeed(b), nil
}

// DevicePub is the hex public key the server stores.
func DevicePub(k ed25519.PrivateKey) string {
	return hex.EncodeToString(k.Public().(ed25519.PublicKey))
}

func idMessage(pub, want string, ts int64) []byte {
	return []byte("mxpyrd-id-v1\x00" + pub + "\x00" + want + "\x00" + strconv.FormatInt(ts, 10))
}

func regMessage(key, room string, ts int64) []byte {
	return []byte("mxpyrd-reg-v1\x00" + key + "\x00" + room + "\x00" + strconv.FormatInt(ts, 10))
}

func sign(k ed25519.PrivateKey, msg []byte) string { return hex.EncodeToString(ed25519.Sign(k, msg)) }

// verifySig checks a device signature and that it is recent.
func verifySig(pubHex string, msg []byte, sigHex string, ts int64, now time.Time) error {
	pub, err := hex.DecodeString(pubHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("设备公钥格式错误")
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), msg, sig) {
		return errors.New("设备签名无效")
	}
	if d := now.Sub(time.Unix(ts, 0)); d > sigWindow || d < -sigWindow {
		return errors.New("设备时间与服务器相差超过 10 分钟，请校准时间")
	}
	return nil
}

// RequestID asks the ID server for this device's ID. want is the ID the
// device already uses; the server keeps it when it is free or already bound
// to this key, otherwise it hands out a new one.
func RequestID(ctx context.Context, cfg Config, want string) (string, error) {
	if cfg.DeviceKey == nil {
		return "", errors.New("没有设备密钥")
	}
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, err := cfg.dialServer(dctx)
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	pub := DevicePub(cfg.DeviceKey)
	ts := time.Now().Unix()
	want = strings.TrimSpace(want)
	if err := writeFrame(c, cfg.withAccess(frame{T: tRequestID, Room: want, Pub: pub, TS: ts, Sig: sign(cfg.DeviceKey, idMessage(pub, want, ts)), Ver: protoVersion})); err != nil {
		return "", fmt.Errorf("申请 ID 失败: %w", err)
	}
	f, err := readFrame(bufio.NewReader(c))
	if err != nil {
		return "", fmt.Errorf("申请 ID 失败: %w", err)
	}
	switch {
	case f.T == tAssigned && f.Room != "":
		return f.Room, nil
	case f.T == tError && (f.Msg == "bad key" || f.Msg == "unknown request"):
		return "", ErrIDUnsupported
	case f.T == tError:
		return "", fmt.Errorf("服务器拒绝分配 ID: %s", accessHint(f.Msg))
	}
	return "", fmt.Errorf("服务器返回了意外消息 %q", f.T)
}

// MakeRelayTicket lets both ends of session sid join a relay sharing secret
// until exp. Format: sid.exp.mac (hex).
func MakeRelayTicket(secret []byte, sid string, exp time.Time) string {
	e := strconv.FormatInt(exp.Unix(), 10)
	return sid + "." + e + "." + ticketMAC(secret, sid, e)
}

func ticketMAC(secret []byte, sid, exp string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("mxpyrd-relay-v1\x00" + sid + "\x00" + exp))
	return hex.EncodeToString(m.Sum(nil))
}

// checkRelayTicket returns the session id of a valid, unexpired ticket.
func checkRelayTicket(secret []byte, tok string, now time.Time) (string, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] == "" {
		return "", errors.New("中继凭证格式错误")
	}
	if !hmac.Equal([]byte(ticketMAC(secret, parts[0], parts[1])), []byte(parts[2])) {
		return "", errors.New("中继凭证无效（ID 服务和中继的 secret 不一致？）")
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || now.Unix() > exp {
		return "", errors.New("中继凭证已过期")
	}
	return parts[0], nil
}

// joinRelay continues a session on the relay the ID server picked. side is
// "v" (viewer) or "h" (host); both present the same ticket and the relay
// pairs them.
func joinRelay(ctx context.Context, cfg Config, addr, tok, side string) (*Conn, error) {
	rc := cfg
	rc.Server = addr
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, err := rc.dialServer(dctx)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = c.Close()
		}
	}()
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-quit:
		}
	}()
	_ = c.SetDeadline(time.Now().Add(25 * time.Second))
	if err := writeFrame(c, frame{T: tJoin, Tok: tok, Mode: side, Ver: protoVersion}); err != nil {
		return nil, fmt.Errorf("连接中继 %s 失败: %w", addr, err)
	}
	br := bufio.NewReaderSize(c, 32<<10)
	f, err := readFrame(br)
	if err != nil {
		return nil, fmt.Errorf("等待中继 %s 配对失败: %w", addr, err)
	}
	if f.T != tRelayAck {
		return nil, fmt.Errorf("中继 %s 拒绝: %s", addr, f.Msg)
	}
	_ = c.SetDeadline(time.Time{})
	ok = true
	hp, _, _ := rc.serverAddr()
	return newConn(&bufConn{Conn: c, r: br}, "relay", hp), nil
}

// RelayStatus is a relay's answer to a status probe.
type RelayStatus struct {
	N, Max, Ver int
}

// ProbeRelay asks the relay at addr ("host:port" or "tls://host:port") for
// its load. Used by the ID server's balancer.
func ProbeRelay(ctx context.Context, addr string, insecureTLS bool) (RelayStatus, error) {
	return Config{Server: addr, InsecureTLS: insecureTLS}.statusOfCtx(ctx, addr)
}

func (c Config) statusOf(addr string) (RelayStatus, error) {
	return c.statusOfCtx(context.Background(), addr)
}

func (c Config) statusOfCtx(ctx context.Context, addr string) (RelayStatus, error) {
	rc := c
	rc.Server = addr
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := rc.dialServer(dctx)
	if err != nil {
		return RelayStatus{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeFrame(conn, frame{T: tStatus, Ver: protoVersion}); err != nil {
		return RelayStatus{}, err
	}
	f, err := readFrame(bufio.NewReader(conn))
	if err != nil {
		return RelayStatus{}, err
	}
	if f.T != tStatus {
		return RelayStatus{}, fmt.Errorf("不是 mxpy_rd 中继：%s %s", f.T, f.Msg)
	}
	return RelayStatus{N: f.N, Max: f.Max, Ver: f.Ver}, nil
}
