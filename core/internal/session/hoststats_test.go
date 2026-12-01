package session

import (
	"strings"
	"testing"
	"time"
)

func TestHostStatsReachViewer(t *testing.T) {
	src := &fakeSource{img: testImage(128, 64)}
	host := NewHost(src, &fakeSink{}, HostOptions{Password: "pw-123456"})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()
	client, err := Dial(host.Addr(), "pw-123456", ClientOptions{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	client.Start()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if st := client.Stats(); st.HasHost {
			h := st.Host
			if h.Codec != "JPEG" || h.SentW != 128 || h.NativeW != 128 || h.FPS < 1 {
				t.Fatalf("unexpected stats %+v", h)
			}
			if b := h.Bottleneck(st.FPS, 1); !strings.Contains(b, "JPEG 质量") {
				t.Fatalf("bottleneck %q", b)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no host stats received")
}

func TestBottleneckOrder(t *testing.T) {
	base := HostStats{NativeW: 1920, NativeH: 1080, SentW: 1920, SentH: 1080, Codec: "H.264",
		Hardware: true, Kbps: 2073, Level: 1, FPS: 30, UserFPS: 30, Ratio: 1, QoS: true, EncodeMs: 5, CaptureMs: 3}
	cases := []struct {
		mod   func(*HostStats)
		scale float64
		want  string
	}{
		{func(s *HostStats) {}, 1, "码率上限 2.1 Mbps（均衡档）"},
		{func(s *HostStats) {}, 0.6, "窗口缩小显示 60%"},
		{func(s *HostStats) { s.Ratio = 0.6; s.QueueMs = 120 }, 1, "网络拥堵"},
		{func(s *HostStats) { s.Hardware = false; s.EncodeMs = 60 }, 1, "软件编码太慢"},
		{func(s *HostStats) { s.SentW, s.SentH, s.WidthCap = 1280, 720, 1280 }, 1, "编码器只接受宽 1280"},
		{func(s *HostStats) { s.SentW, s.SentH, s.UserW = 1280, 720, 1280 }, 1, "分辨率设置限制为宽 1280"},
	}
	for i, c := range cases {
		s := base
		c.mod(&s)
		if got := s.Bottleneck(30, c.scale); !strings.Contains(got, c.want) {
			t.Errorf("case %d: %q does not contain %q", i, got, c.want)
		}
	}
}
