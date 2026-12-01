package transport

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"time"
)

// Access key (v1.26, mxpy_rd_server [server] access_key): like RustDesk's
// server key, it keeps strangers from using a server's IDs and relay
// bandwidth. Clients that know the key add an HMAC of the request to it;
// the key itself never goes over the network. The proof carries the
// request's time (TS) and is accepted within sigWindow, like device
// signatures. A relay join (its ticket comes from the ID server) and a
// status probe need no proof, and neither does a host's accept (its session
// id was only handed to the registered host).

// Error texts the server sends; the client maps them to a hint.
const (
	errNeedAccessKey = "服务器需要准入密钥"
	errBadAccessKey  = "服务器准入密钥不正确"
)

func accessMessage(f frame) []byte {
	return []byte("mxpyrd-acc-v1\x00" + f.T + "\x00" + f.Key + "\x00" + f.Room + "\x00" + f.Pub + "\x00" +
		strconv.FormatInt(f.TS, 10))
}

func accessMAC(key []byte, f frame) string {
	m := hmac.New(sha256.New, key)
	m.Write(accessMessage(f))
	return hex.EncodeToString(m.Sum(nil))
}

// withAccess adds the proof when the client has an access key.
func (c Config) withAccess(f frame) frame {
	if c.AccessKey == "" {
		return f
	}
	if f.TS == 0 {
		f.TS = time.Now().Unix()
	}
	f.Acc = accessMAC([]byte(c.AccessKey), f)
	return f
}

// checkAccess verifies a request's proof against the server's key.
func (s *Server) checkAccess(f frame, now time.Time) error {
	if len(s.AccessKey) == 0 {
		return nil
	}
	if f.Acc == "" {
		if s.AllowNoAccessKey {
			return nil
		}
		return errors.New(errNeedAccessKey)
	}
	want := accessMAC(s.AccessKey, f)
	if !hmac.Equal([]byte(want), []byte(f.Acc)) {
		return errors.New(errBadAccessKey)
	}
	if d := now.Sub(time.Unix(f.TS, 0)); d > sigWindow || d < -sigWindow {
		return errors.New("设备时间与服务器相差超过 10 分钟，请校准时间")
	}
	return nil
}

// accessHint turns the server's refusal into what the user should do.
func accessHint(msg string) string {
	switch msg {
	case errNeedAccessKey:
		return "服务器需要准入密钥：请在「设置 → 网络 → 服务器密钥」填写（向服务器管理员要）"
	case errBadAccessKey:
		return "服务器密钥不正确：请检查「设置 → 网络 → 服务器密钥」"
	}
	return msg
}
