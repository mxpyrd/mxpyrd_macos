package hostnet

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strconv"
	"strings"
)

// Peer is what the user typed in the single "对方 ID 或 IP" field.
type Peer struct {
	// LAN is true for an IP address or host name (optionally with a port):
	// connect directly over TCP.
	LAN  bool
	Addr string // host:port, LAN only
	// ID is the peer's ID on the public server, public only.
	ID string
}

// ParsePeer classifies the input. An IP, an IP:port, or anything with a dot
// (a host name) is a LAN address; everything else is an ID on the server.
// Spaces inside an ID are dropped, so "123 456 789" works as copied.
func ParsePeer(s, defaultPort string) (Peer, error) {
	s = CleanPeerInput(s)
	if s == "" {
		return Peer{}, errors.New("请输入对方 ID 或 IP")
	}
	if host, port, err := net.SplitHostPort(s); err == nil {
		if host == "" {
			return Peer{}, errors.New("地址无效")
		}
		if err := checkPort(port); err != nil {
			return Peer{}, err
		}
		return Peer{LAN: true, Addr: net.JoinHostPort(host, port)}, nil
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = strings.Trim(s, "[]")
	}
	if net.ParseIP(s) != nil || strings.Contains(s, ".") {
		if err := checkPort(defaultPort); err != nil {
			return Peer{}, err
		}
		return Peer{LAN: true, Addr: net.JoinHostPort(s, defaultPort)}, nil
	}
	id := s
	if d := strings.ReplaceAll(s, "-", ""); d != "" && strings.Trim(d, "0123456789") == "" {
		id = d // "503-465-471"
	}
	return Peer{ID: id}, nil
}

// CleanPeerInput tidies what was typed or pasted into the peer field:
// every space (also full-width and tabs) is removed, full-width digits,
// dots and colons become ASCII, and a leading label such as "ID：" or
// "IP:" copied along with the value is dropped.
func CleanPeerInput(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= '０' && r <= '９':
			return r - '０' + '0'
		case r == '．' || r == '。':
			return '.'
		case r == '：':
			return ':'
		case r == '－' || r == '—' || r == '–':
			return '-'
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), "")
	for _, p := range []string{"对方ID", "对方IP", "本机ID", "ID:", "IP:", "id:", "ip:", "ID", "IP"} {
		if strings.HasPrefix(s, p) {
			rest := strings.TrimPrefix(strings.TrimPrefix(s, p), ":")
			if rest != "" && (rest[0] >= '0' && rest[0] <= '9' || rest[0] == '[') {
				s = rest
				break
			}
		}
	}
	return s
}

// ParseShareText reads the block the 复制 button produces ("ID：123 456 789",
// "密码：xxx", or "IP：…" on LAN-only) and returns the peer and the password.
// ok is false when the text is not such a block.
func ParseShareText(text string) (peer, pwd string, ok bool) {
	for _, raw := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		line := strings.TrimSpace(raw)
		key, val, found := cutLabel(line)
		if !found {
			continue
		}
		switch key {
		case "ID", "IP":
			if peer == "" {
				peer = CleanPeerInput(val)
			}
		case "密码":
			if pwd == "" {
				pwd = strings.TrimSpace(val)
			}
		}
	}
	return peer, pwd, peer != "" && pwd != ""
}

func cutLabel(line string) (key, val string, ok bool) {
	for _, sep := range []string{"：", ":"} {
		if i := strings.Index(line, sep); i > 0 {
			key = strings.ToUpper(strings.TrimSpace(line[:i]))
			if key == "ID" || key == "IP" || key == "密码" {
				return key, line[i+len(sep):], true
			}
		}
	}
	return "", "", false
}

func checkPort(p string) error {
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("端口无效：%s", p)
	}
	return nil
}

// NewID returns a random 9 digit ID that never starts with 0.
func NewID() string {
	n, err := rand.Int(rand.Reader, big.NewInt(900000000))
	if err != nil {
		return "100000000"
	}
	return strconv.FormatInt(n.Int64()+100000000, 10)
}

// FormatID groups a 9 digit numeric ID as "123 456 789" for display; other
// IDs are returned unchanged.
func FormatID(id string) string {
	if len(id) != 9 {
		return id
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return id
		}
	}
	return id[:3] + " " + id[3:6] + " " + id[6:]
}
