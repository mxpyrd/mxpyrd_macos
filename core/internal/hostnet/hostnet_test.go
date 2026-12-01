package hostnet

import (
	"net"
	"testing"
	"time"
)

func TestParsePeer(t *testing.T) {
	cases := []struct {
		in   string
		lan  bool
		addr string
		id   string
	}{
		{"192.168.1.10", true, "192.168.1.10:9527", ""},
		{" 192.168.1.10:1234 ", true, "192.168.1.10:1234", ""},
		{"pc.local", true, "pc.local:9527", ""},
		{"fe80::1", true, "[fe80::1]:9527", ""},
		{"[fe80::1]:99", true, "[fe80::1]:99", ""},
		{"123 456 789", false, "", "123456789"},
		{"office-pc", false, "", "office-pc"},
		{"111", false, "", "111"},
		{"503 465 471 ", false, "", "503465471"},
		{"５０３　４６５　４７１", false, "", "503465471"},
		{"503-465-471", false, "", "503465471"},
		{"ID：503 465 471", false, "", "503465471"},
		{"192.168.15. 166", true, "192.168.15.166:9527", ""},
		{"IP：192.168.15.166", true, "192.168.15.166:9527", ""},
		{"192.168.15.166：9600", true, "192.168.15.166:9600", ""},
	}
	for _, c := range cases {
		p, err := ParsePeer(c.in, "9527")
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if p.LAN != c.lan || p.Addr != c.addr || p.ID != c.id {
			t.Fatalf("%q: got %+v", c.in, p)
		}
	}
	for _, bad := range []string{"", "  ", "1.2.3.4:0", "1.2.3.4:x", ":80"} {
		if _, err := ParsePeer(bad, "9527"); err == nil {
			t.Fatalf("%q: want error", bad)
		}
	}
}

func TestParseShareText(t *testing.T) {
	peer, pwd, ok := ParseShareText("远程协助\r\nID：503 465 471\r\n密码：123456\r\n（同一局域网也可输入 IP：192.168.15.166）")
	if !ok || peer != "503465471" || pwd != "123456" {
		t.Fatalf("got %q %q %v", peer, pwd, ok)
	}
	peer, pwd, ok = ParseShareText("远程协助（局域网）\nIP：192.168.1.5:9600\n密码：abc def")
	if !ok || peer != "192.168.1.5:9600" || pwd != "abc def" {
		t.Fatalf("lan: got %q %q %v", peer, pwd, ok)
	}
	if _, _, ok := ParseShareText("503 465 471"); ok {
		t.Fatal("plain id is not a share block")
	}
}

func TestNewID(t *testing.T) {
	for i := 0; i < 100; i++ {
		id := NewID()
		if len(id) != 9 || id[0] == '0' {
			t.Fatalf("bad id %q", id)
		}
	}
	if FormatID("123456789") != "123 456 789" || FormatID("office") != "office" {
		t.Fatal("FormatID")
	}
}

func TestMerged(t *testing.T) {
	a, _ := net.Listen("tcp", "127.0.0.1:0")
	b, _ := net.Listen("tcp", "127.0.0.1:0")
	m := NewMerged()
	lost := make(chan net.Listener, 1)
	m.OnLost = func(ln net.Listener, err error) { lost <- ln }
	m.Add(a)
	if m.Addr().String() != a.Addr().String() {
		t.Fatal("primary addr")
	}
	m.Add(b)
	for _, ln := range []net.Listener{a, b} {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		s, err := m.Accept()
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		c.Close()
	}
	// A listener that dies on its own is reported and dropped.
	b.Close()
	select {
	case ln := <-lost:
		if ln != b {
			t.Fatal("wrong listener lost")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnLost not called")
	}
	if m.Len() != 1 {
		t.Fatalf("len %d", m.Len())
	}
	// Removing is not reported.
	m.Remove(a)
	select {
	case <-lost:
		t.Fatal("Remove reported as lost")
	case <-time.After(100 * time.Millisecond):
	}
	m.Close()
	if _, err := m.Accept(); err != ErrClosed {
		t.Fatal("accept after close")
	}
	c, _ := net.Listen("tcp", "127.0.0.1:0")
	if m.Add(c) {
		t.Fatal("add after close")
	}
}
