package transport

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mxpyrd/internal/dgram"
	"net"
	"strings"
	"sync"
	"time"
)

// Mode selects how a public connection is made.
type Mode string

const (
	ModeLAN   Mode = "lan"   // plain TCP to ip:port, no server involved
	ModeAuto  Mode = "auto"  // try P2P first, fall back to relay
	ModeP2P   Mode = "p2p"   // P2P only
	ModeRelay Mode = "relay" // relay only
)

// ParseMode accepts the config/CLI spelling of a mode.
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "lan", "local":
		return ModeLAN, nil
	case "auto", "public":
		return ModeAuto, nil
	case "p2p", "direct":
		return ModeP2P, nil
	case "relay", "server":
		return ModeRelay, nil
	}
	return "", fmt.Errorf("未知的连接方式 %q（可选 lan / auto / p2p / relay）", s)
}

// Public reports whether the mode goes through the coordination server.
func (m Mode) Public() bool { return m == ModeAuto || m == ModeP2P || m == ModeRelay }

// Label is the Chinese name shown in the UI and logs.
func (m Mode) Label() string {
	switch m {
	case ModeAuto:
		return "公网自动（P2P 优先）"
	case ModeP2P:
		return "公网 P2P 穿透"
	case ModeRelay:
		return "服务器中转"
	}
	return "局域网直连"
}

// Config describes how to reach the coordination server and which room to use.
type Config struct {
	Mode Mode
	// Server is "host:port" (plain TCP) or "tls://host:port".
	Server string
	// Room and Token must match on both ends. The server only ever sees a
	// hash of the two, so it cannot impersonate either side's room.
	Room  string
	Token string
	// STUN lists extra STUN servers ("stun:host:port"). The coordination
	// server also answers STUN on its own UDP port and is always tried first.
	STUN []string
	// InsecureTLS skips certificate verification (self-signed test servers).
	InsecureTLS bool

	// DeviceKey identifies this computer to an ID server (mxpy_rd_server).
	// When set, Listen first asks the server for this device's ID (keeping
	// Room when it is free or already ours) and signs its registration, so
	// nobody else can take the ID. Old servers ignore it.
	DeviceKey ed25519.PrivateKey
	// AccessKey is the server's access key ([server] access_key on
	// mxpy_rd_server, v1.26). A server with a key refuses registrations,
	// connections and ID requests that cannot prove it; it never travels
	// over the network, only an HMAC of each request does.
	AccessKey string `json:",omitempty"`
	// OnID is called when the server assigned a different ID than Room.
	OnID func(id string) `json:"-"`
	// OnStage, when set, gets a short line for each step of Dial (trying
	// P2P, falling back to the relay) so a UI can show it.
	OnStage func(text string) `json:"-"`

	// P2PTimeout bounds ICE + KCP verification; 0 means 12s.
	P2PTimeout time.Duration

	// IncludeLoopback also offers 127.0.0.1 / ::1 as ICE candidates. Only
	// useful for tests and for two instances on one machine.
	IncludeLoopback bool

	// P2P network adapters (v1.22.2), see nic.go. By default virtual
	// adapters (VMware, VirtualBox, Hyper-V / WSL / Docker, proxy TUN) are
	// not offered as candidates. AllowVirtualNICs offers them again;
	// UseNICs / SkipNICs are name or description keywords (comma
	// separated, case-insensitive) always used / always skipped.
	AllowVirtualNICs bool     `json:",omitempty"`
	UseNICs          []string `json:",omitempty"`
	SkipNICs         []string `json:",omitempty"`

	// Test hook: behave as if no direct path could be punched.
	disableP2P bool
}

// Validate checks the fields a public mode needs.
func (c Config) Validate() error {
	if !c.Mode.Public() {
		return nil
	}
	if strings.TrimSpace(c.Server) == "" {
		return errors.New("请填写中转服务器地址")
	}
	if _, _, err := c.serverAddr(); err != nil {
		return err
	}
	if strings.TrimSpace(c.Room) == "" {
		return errors.New("请填写本机 ID")
	}
	if len(c.Token) < 16 {
		return errors.New("配对凭据至少 16 个字符")
	}
	if len(c.Token) > 256 {
		return errors.New("配对凭据不能超过 256 个字符")
	}
	return nil
}

// roomKey is what the server indexes hosts by.
func (c Config) roomKey() string {
	h := sha256.New()
	h.Write([]byte("mxpyrd-room-v1\x00"))
	h.Write([]byte(strings.TrimSpace(c.Room)))
	h.Write([]byte{0})
	h.Write([]byte(c.Token))
	return hex.EncodeToString(h.Sum(nil))
}

// MinP2PTimeout and MaxP2PTimeout bound [network] p2p_timeout (v1.22.2).
const (
	MinP2PTimeout = 3 * time.Second
	MaxP2PTimeout = 60 * time.Second
)

func (c Config) p2pTimeout() time.Duration {
	switch {
	case c.P2PTimeout <= 0:
		return 12 * time.Second
	case c.P2PTimeout < MinP2PTimeout:
		return MinP2PTimeout
	case c.P2PTimeout > MaxP2PTimeout:
		return MaxP2PTimeout
	}
	return c.P2PTimeout
}

// serverAddr returns host:port and whether TLS is used.
func (c Config) serverAddr() (string, bool, error) {
	s := strings.TrimSpace(c.Server)
	useTLS := false
	switch {
	case strings.HasPrefix(s, "tls://"):
		useTLS = true
		s = strings.TrimPrefix(s, "tls://")
	case strings.HasPrefix(s, "tcp://"):
		s = strings.TrimPrefix(s, "tcp://")
	}
	s = strings.TrimSuffix(s, "/")
	if _, _, err := net.SplitHostPort(s); err != nil {
		return "", false, fmt.Errorf("服务器地址格式应为 主机:端口 或 tls://主机:端口：%v", err)
	}
	return s, useTLS, nil
}

// stunURLs is the list handed to ICE: the coordination server first.
func (c Config) stunURLs() []string {
	var out []string
	if addr, _, err := c.serverAddr(); err == nil {
		out = append(out, "stun:"+addr)
	}
	for _, s := range c.STUN {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.HasPrefix(s, "stun:") {
			s = "stun:" + s
		}
		out = append(out, s)
	}
	return out
}

func (c Config) dialServer(ctx context.Context) (net.Conn, error) {
	addr, useTLS, err := c.serverAddr()
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("无法连接中转服务器 %s: %w", addr, err)
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	if !useTLS {
		return raw, nil
	}
	host, _, _ := net.SplitHostPort(addr)
	tc := tls.Client(raw, &tls.Config{ServerName: host, InsecureSkipVerify: c.InsecureTLS, MinVersion: tls.VersionTLS12})
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("与中转服务器 TLS 握手失败: %w", err)
	}
	return tc, nil
}

// pathAddr labels the remote end of a session with the path it took.
type pathAddr struct {
	path string
	addr string
}

func (a pathAddr) Network() string { return a.path }
func (a pathAddr) String() string {
	if a.addr == "" {
		return a.path
	}
	return a.path + "/" + a.addr
}

// Conn is a session connection carried over P2P or the relay.
type Conn struct {
	net.Conn
	path    string
	remote  net.Addr
	closers []func()
	once    sync.Once
	dg      *dgram.Queue
}

// DatagramPath returns the unreliable path next to a P2P stream, nil for the
// relay. It implements dgram.Provider.
func (c *Conn) DatagramPath() dgram.Path {
	if c.dg == nil {
		return nil
	}
	return c.dg
}

// Path is "p2p" or "relay".
func (c *Conn) Path() string { return c.path }

// RemoteAddr includes the path, e.g. "p2p/203.0.113.4:51000".
func (c *Conn) RemoteAddr() net.Addr { return c.remote }

func (c *Conn) Close() error {
	err := net.ErrClosed
	c.once.Do(func() {
		err = c.Conn.Close()
		for i := len(c.closers) - 1; i >= 0; i-- {
			c.closers[i]()
		}
	})
	return err
}

func newConn(inner net.Conn, path, addr string, closers ...func()) *Conn {
	return &Conn{Conn: inner, path: path, remote: pathAddr{path: path, addr: addr}, closers: closers}
}

// bufConn reads through the bufio.Reader that already buffered bytes past
// the last signalling frame.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }
