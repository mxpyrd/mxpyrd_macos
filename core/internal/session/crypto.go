// Package session implements the wire protocol of the LAN remote assistance
// tool: password authenticated key exchange, an encrypted message channel,
// the controlled side (host) and the controlling side (client).
//
// The package is platform independent on purpose. The Windows specific
// screen capture and input injection live in internal/platform and are glued
// to this package through the ScreenSource and InputSink interfaces, which
// keeps the whole protocol testable on any operating system.
package session

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	protocolMagic = "LRD1"
	// fileMagic opens a file-transfer-only session (v1.17.0+): same
	// password handshake and encryption, but the host starts no capture and
	// accepts no input on it, see filexfer_host.go. Older hosts reject the
	// unknown magic by closing the connection.
	fileMagic = "LRF1"

	// handshakeTimeout bounds every step of the authentication handshake.
	handshakeTimeout = 15 * time.Second

	// maxMessageSize protects both sides against a malicious peer that
	// announces an absurd frame length.
	maxMessageSize = 16 << 20

	// pbkdf2Iterations stretches the password into the session key. The
	// value is a compromise between resistance to offline guessing and
	// startup latency on old Windows 7 machines.
	pbkdf2Iterations = 40000

	nonceSize = 12
)

// Authentication status bytes sent by the host after the client proof.
const (
	statusOK          byte = 0
	statusBadPassword byte = 1
	statusBusy        byte = 2
	statusShutdown    byte = 3
	// v1.18: the host asks its user to accept the connection. The viewer
	// answers with its ViewerInfo and waits for the final status (statusOK,
	// statusRejected or statusApproveTimeout). Viewers before v1.18 do not
	// know the byte and report a protocol error.
	statusPending        byte = 4
	statusRejected       byte = 5
	statusApproveTimeout byte = 6
)

// ApproveTimeout is how long the host's user has to accept a connection.
const ApproveTimeout = 30 * time.Second

var (
	// ErrBadPassword is returned when the password does not match.
	ErrBadPassword = errors.New("密码错误")
	// ErrBusy is returned when the host already serves another viewer.
	ErrBusy = errors.New("对方已有连接，请稍后再试")
	// ErrRejected is returned when the host's user refused the connection.
	ErrRejected = errors.New("对方拒绝了连接")
	// ErrApproveTimeout is returned when nobody accepted in time.
	ErrApproveTimeout = errors.New("对方没有在 30 秒内接受，连接已取消")
	// ErrShuttingDown is returned when the host is stopping.
	ErrShuttingDown = errors.New("对方服务已停止")
	// ErrProtocol is returned for malformed or incompatible traffic.
	ErrProtocol = errors.New("协议错误或版本不兼容")
	// ErrTimeout is returned when the peer stops responding.
	ErrTimeout = errors.New("连接超时")
	// ErrClosed is returned when the connection was closed by either side.
	ErrClosed = errors.New("连接已关闭")
)

// Conn is an authenticated, encrypted, message oriented connection.
//
// Every message is framed as a 4 byte big endian length followed by an
// AES-256-GCM ciphertext. Each direction uses its own key and a strictly
// increasing nonce, so replayed or reordered messages fail to decrypt.
type Conn struct {
	raw      net.Conn
	r        *bufio.Reader
	sendAEAD cipher.AEAD
	recvAEAD cipher.AEAD
	sendIV   [nonceSize]byte
	recvIV   [nonceSize]byte
	sendMu   sync.Mutex
	closeMu  sync.Mutex
	closed   atomic.Bool
	// udp seals video datagrams (udpvideo.go) with keys from the same
	// master key.
	udp *udpCrypto
}

func hmacSHA256(key []byte, parts ...string) []byte {
	m := hmac.New(sha256.New, key)
	for _, p := range parts {
		_, _ = m.Write([]byte(p))
	}
	return m.Sum(nil)
}

// pbkdf2SHA256 implements PBKDF2 with HMAC-SHA256 (RFC 8018) using only the
// standard library, so the tool has no dependencies beyond the GUI library.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	blocks := (keyLen + hashLen - 1) / hashLen

	dk := make([]byte, 0, blocks*hashLen)
	u := make([]byte, hashLen)
	t := make([]byte, hashLen)
	var counter [4]byte

	for block := 1; block <= blocks; block++ {
		prf.Reset()
		_, _ = prf.Write(salt)
		binary.BigEndian.PutUint32(counter[:], uint32(block))
		_, _ = prf.Write(counter[:])
		u = prf.Sum(u[:0])
		copy(t, u)

		for n := 2; n <= iter; n++ {
			prf.Reset()
			_, _ = prf.Write(u)
			u = prf.Sum(u[:0])
			for i := range t {
				t[i] ^= u[i]
			}
		}
		dk = append(dk, t...)
	}

	return dk[:keyLen]
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return nil, fmt.Errorf("生成随机数失败: %w", err)
	}
	return b, nil
}

// deriveMasterKey turns the shared password and the two nonces into the
// session master key. Both peers contribute a random nonce, so the key is
// unique per connection.
func deriveMasterKey(password string, clientNonce, serverNonce []byte) []byte {
	salt := make([]byte, 0, len(clientNonce)+len(serverNonce))
	salt = append(salt, clientNonce...)
	salt = append(salt, serverNonce...)
	return pbkdf2SHA256([]byte(password), salt, pbkdf2Iterations, 32)
}

func authProof(master []byte, label string, clientNonce, serverNonce []byte) []byte {
	m := hmac.New(sha256.New, master)
	_, _ = m.Write([]byte(label))
	_, _ = m.Write(clientNonce)
	_, _ = m.Write(serverNonce)
	return m.Sum(nil)
}

// newConn splits the master key into directional keys and wraps the raw
// connection. server selects which direction is used for sending.
func newConn(raw net.Conn, r *bufio.Reader, master []byte, server bool) (*Conn, error) {
	keyC2S := hmacSHA256(master, "mxpyrd-c2s")
	keyS2C := hmacSHA256(master, "mxpyrd-s2c")

	blockC2S, err := aes.NewCipher(keyC2S)
	if err != nil {
		return nil, err
	}
	blockS2C, err := aes.NewCipher(keyS2C)
	if err != nil {
		return nil, err
	}

	aeadC2S, err := cipher.NewGCM(blockC2S)
	if err != nil {
		return nil, err
	}
	aeadS2C, err := cipher.NewGCM(blockS2C)
	if err != nil {
		return nil, err
	}

	c := &Conn{raw: raw, r: r}
	c.udp, _ = newUDPCrypto(master, server)
	if server {
		c.sendAEAD, c.recvAEAD = aeadS2C, aeadC2S
	} else {
		c.sendAEAD, c.recvAEAD = aeadC2S, aeadS2C
	}

	return c, nil
}

func incrementNonce(iv *[nonceSize]byte) {
	for i := nonceSize - 1; i >= 0; i-- {
		iv[i]++
		if iv[i] != 0 {
			return
		}
	}
}

// WriteMsg encrypts and sends one message.
func (c *Conn) WriteMsg(typ byte, payload []byte) error {
	plain := make([]byte, 1+len(payload))
	plain[0] = typ
	copy(plain[1:], payload)

	c.sendMu.Lock()
	defer c.sendMu.Unlock()

	if c.closed.Load() {
		return ErrClosed
	}

	sealed := c.sendAEAD.Seal(nil, c.sendIV[:], plain, nil)
	incrementNonce(&c.sendIV)

	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(sealed)))

	if err := c.raw.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}

	bufs := net.Buffers{header[:], sealed}
	if _, err := bufs.WriteTo(c.raw); err != nil {
		return err
	}

	return nil
}

// ReadMsg reads and decrypts one message.
func (c *Conn) ReadMsg() (byte, []byte, error) {
	var header [4]byte
	if err := c.raw.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return 0, nil, err
	}
	if _, err := io.ReadFull(c.r, header[:]); err != nil {
		return 0, nil, err
	}

	n := binary.BigEndian.Uint32(header[:])
	if n < uint32(c.recvAEAD.Overhead()+1) || n > maxMessageSize {
		return 0, nil, ErrProtocol
	}

	sealed := make([]byte, n)
	if _, err := io.ReadFull(c.r, sealed); err != nil {
		return 0, nil, err
	}

	plain, err := c.recvAEAD.Open(sealed[:0], c.recvIV[:], sealed, nil)
	if err != nil {
		// A broken tag means the stream is not trustworthy any more.
		return 0, nil, ErrProtocol
	}
	incrementNonce(&c.recvIV)

	return plain[0], plain[1:], nil
}

// SetReadDeadline adjusts the deadline for the next ReadMsg call.
func (c *Conn) SetReadDeadline(t time.Time) error {
	return c.raw.SetReadDeadline(t)
}

// RemoteAddr returns the peer address.
func (c *Conn) RemoteAddr() net.Addr {
	return c.raw.RemoteAddr()
}

// Close closes the underlying connection. It is safe to call multiple times.
func (c *Conn) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed.Load() {
		return nil
	}
	c.closed.Store(true)
	return c.raw.Close()
}

// ServerHandshake authenticates an incoming viewer. When busy is true the
// password is still verified, but the connection is rejected afterwards with
// the busy status, so the viewer can show a precise message.
func ServerHandshake(raw net.Conn, password string, busy bool) (*Conn, error) {
	c, files, err := serverHandshake(raw, password, func(bool) bool { return busy }, nil)
	if err == nil && files {
		_ = c.Close()
		return nil, ErrProtocol
	}
	return c, err
}

// serverHandshake accepts both a remote desktop viewer and a file transfer
// client (fileMagic); files reports which one connected. busy is asked after
// the password was verified, with the kind of session.
func serverHandshake(raw net.Conn, password string, busy func(files bool) bool, approve approveFunc) (*Conn, bool, error) {
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	_ = raw.SetDeadline(time.Now().Add(handshakeTimeout))

	r := bufio.NewReaderSize(raw, 16<<10)

	magic := make([]byte, len(protocolMagic))
	if _, err := io.ReadFull(r, magic); err != nil {
		return nil, false, err
	}
	files := false
	switch string(magic) {
	case protocolMagic:
	case fileMagic:
		files = true
	default:
		return nil, false, ErrProtocol
	}

	clientNonce := make([]byte, 16)
	if _, err := io.ReadFull(r, clientNonce); err != nil {
		return nil, files, err
	}

	serverNonce, err := randomBytes(16)
	if err != nil {
		return nil, files, err
	}
	if _, err := raw.Write(serverNonce); err != nil {
		return nil, files, err
	}

	master := deriveMasterKey(password, clientNonce, serverNonce)

	got := make([]byte, sha256.Size)
	if _, err := io.ReadFull(r, got); err != nil {
		return nil, files, err
	}
	want := authProof(master, "mxpyrd-client-auth", clientNonce, serverNonce)
	if !hmac.Equal(got, want) {
		_, _ = raw.Write([]byte{statusBadPassword})
		// Slow down online guessing a little.
		time.Sleep(700 * time.Millisecond)
		return nil, files, ErrBadPassword
	}

	if busy != nil && busy(files) {
		_, _ = raw.Write([]byte{statusBusy})
		return nil, files, ErrBusy
	}

	if approve != nil {
		if err := serverApprove(raw, r, master, files, approve); err != nil {
			return nil, files, err
		}
	}

	serverProof := authProof(master, "mxpyrd-server-auth", clientNonce, serverNonce)
	reply := make([]byte, 0, 1+sha256.Size)
	reply = append(reply, statusOK)
	reply = append(reply, serverProof...)
	if _, err := raw.Write(reply); err != nil {
		return nil, files, err
	}

	_ = raw.SetDeadline(time.Time{})

	c, err := newConn(raw, r, master, true)
	return c, files, err
}

// ClientHandshake authenticates against a host and returns the encrypted
// connection.
func ClientHandshake(raw net.Conn, password string) (*Conn, error) {
	return clientHandshake(raw, password, protocolMagic, nil, nil)
}

func clientHandshake(raw net.Conn, password, magic string, info *ViewerInfo, onWait func()) (*Conn, error) {
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	_ = raw.SetDeadline(time.Now().Add(handshakeTimeout))

	r := bufio.NewReaderSize(raw, 16<<10)

	clientNonce, err := randomBytes(16)
	if err != nil {
		return nil, err
	}

	hello := make([]byte, 0, len(magic)+len(clientNonce))
	hello = append(hello, magic...)
	hello = append(hello, clientNonce...)
	if _, err := raw.Write(hello); err != nil {
		return nil, earlyHandshakeErr(magic, err)
	}

	serverNonce := make([]byte, 16)
	if _, err := io.ReadFull(r, serverNonce); err != nil {
		return nil, earlyHandshakeErr(magic, err)
	}

	master := deriveMasterKey(password, clientNonce, serverNonce)

	proof := authProof(master, "mxpyrd-client-auth", clientNonce, serverNonce)
	if _, err := raw.Write(proof); err != nil {
		return nil, err
	}

	status, err := r.ReadByte()
	if err != nil {
		return nil, err
	}
	if status == statusPending {
		if status, err = clientWaitApproval(raw, r, master, info, onWait); err != nil {
			return nil, err
		}
	}
	switch status {
	case statusRejected:
		return nil, ErrRejected
	case statusApproveTimeout:
		return nil, ErrApproveTimeout
	case statusBadPassword:
		return nil, ErrBadPassword
	case statusBusy:
		return nil, ErrBusy
	case statusShutdown:
		return nil, ErrShuttingDown
	case statusOK:
	default:
		return nil, ErrProtocol
	}

	serverProof := make([]byte, sha256.Size)
	if _, err := io.ReadFull(r, serverProof); err != nil {
		return nil, err
	}
	want := authProof(master, "mxpyrd-server-auth", clientNonce, serverNonce)
	if !hmac.Equal(serverProof, want) {
		return nil, ErrProtocol
	}

	_ = raw.SetDeadline(time.Time{})

	return newConn(raw, r, master, false)
}

// errHelloRejected marks a file transfer hello that the host hung up on
// before answering: hosts before v1.17.0 do not know fileMagic.
var errHelloRejected = errors.New("对方在握手开始时断开")

func earlyHandshakeErr(magic string, err error) error {
	if magic != fileMagic {
		return err
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return err
	}
	return fmt.Errorf("%w: %v", errHelloRejected, err)
}
