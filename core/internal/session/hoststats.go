package session

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// HostStats is what the host reports about its own pipeline once a second
// (MsgHostStats), so the viewer can show where picture quality is lost.
// It travels as JSON: fields can be added without breaking older peers.
type HostStats struct {
	NativeW int `json:"nw"` // captured area at native resolution
	NativeH int `json:"nh"`
	SentW   int `json:"sw"` // picture actually encoded and sent
	SentH   int `json:"sh"`

	Codec    string `json:"c"`            // JPEG / H.264 / H.265
	Encoder  string `json:"e,omitempty"`  // encoder name (video)
	Hardware bool   `json:"hw,omitempty"` // hardware encoder
	Kbps     int    `json:"k,omitempty"`  // video target bitrate
	JPEGQ    int    `json:"q,omitempty"`  // JPEG quality in use
	UserQ    int    `json:"uq,omitempty"` // JPEG quality the viewer chose

	Level    int     `json:"l"`            // quality preset 0 fluent, 1 balanced, 2 sharp
	UserW    int     `json:"uw"`           // viewer's width limit, 0 native
	WidthCap int     `json:"wc,omitempty"` // encoder width limit after a refused size
	UserFPS  int     `json:"uf"`           // viewer's frame-rate limit
	FPS      int     `json:"f"`            // frame rate the host aims for now
	Ratio    float64 `json:"r"`            // QoS ratio, 1 = no cut
	QoS      bool    `json:"qe"`           // adaptive control active
	QueueMs  int     `json:"qm"`           // ack delay above the baseline

	CaptureMs float64 `json:"cm"` // average capture time per frame
	EncodeMs  float64 `json:"em"` // average encode time per frame
	Encoded   float64 `json:"ef"` // frames encoded per second
	Backend   string  `json:"b,omitempty"`
}

func encodeHostStats(s HostStats) []byte {
	b, _ := json.Marshal(s)
	return b
}

func decodeHostStats(p []byte) (HostStats, error) {
	var s HostStats
	err := json.Unmarshal(p, &s)
	return s, err
}

// pipeTimer accumulates per-stage durations between two stats reports.
type pipeTimer struct {
	ns    atomic.Int64
	count atomic.Int64
}

func (t *pipeTimer) add(d time.Duration) {
	t.ns.Add(int64(d))
	t.count.Add(1)
}

// take returns the average in ms and the count, and resets.
func (t *pipeTimer) take() (float64, int64) {
	ns, n := t.ns.Swap(0), t.count.Swap(0)
	if n == 0 {
		return 0, 0
	}
	return float64(ns) / float64(n) / 1e6, n
}

func presetName(level int) string {
	switch level {
	case 0:
		return "流畅"
	case 2:
		return "清晰"
	}
	return "均衡"
}

// Bottleneck explains, in one short phrase, what limits the picture right
// now. displayScale is how much the viewer's window shrinks the picture
// (1 = shown 1:1); actualFPS is what the viewer receives.
func (s HostStats) Bottleneck(actualFPS, displayScale float64) string {
	var reasons []string
	video := s.Codec != "" && s.Codec != "JPEG"
	shrunk := s.NativeW > 0 && s.SentW > 0 && s.SentW < s.NativeW-8
	switch {
	case shrunk && s.WidthCap > 0 && s.SentW <= s.WidthCap:
		reasons = append(reasons, fmt.Sprintf("编码器只接受宽 %d，画面被缩小", s.WidthCap))
	case shrunk && s.QoS && s.Ratio < 0.5:
		reasons = append(reasons, fmt.Sprintf("网络拥堵，分辨率降到 %d×%d", s.SentW, s.SentH))
	case shrunk && s.UserW > 0:
		reasons = append(reasons, fmt.Sprintf("分辨率设置限制为宽 %d", s.UserW))
	}
	frameBudget := 1000.0
	if s.FPS > 0 {
		frameBudget = 1000.0 / float64(s.FPS)
	}
	slowEncode := s.EncodeMs > frameBudget*0.8
	slowCapture := s.CaptureMs > frameBudget*0.8
	switch {
	case s.QoS && s.Ratio < 0.95:
		if video {
			reasons = append(reasons, fmt.Sprintf("网络拥堵（排队 %d ms），码率降到 %.0f%%", s.QueueMs, s.Ratio*100))
		} else {
			reasons = append(reasons, fmt.Sprintf("网络拥堵（排队 %d ms），JPEG 质量降到 %d", s.QueueMs, s.JPEGQ))
		}
	case slowEncode:
		kind := "JPEG"
		if video {
			kind = "软件编码"
			if s.Hardware {
				kind = "硬件编码"
			}
		}
		reasons = append(reasons, fmt.Sprintf("%s太慢（%.0f ms/帧）", kind, s.EncodeMs))
	case slowCapture:
		reasons = append(reasons, fmt.Sprintf("采集太慢（%.0f ms/帧）", s.CaptureMs))
	case video && len(reasons) == 0:
		reasons = append(reasons, fmt.Sprintf("码率上限 %.1f Mbps（%s档）", float64(s.Kbps)/1000, presetName(s.Level)))
	case !video && len(reasons) == 0:
		reasons = append(reasons, fmt.Sprintf("JPEG 质量 %d（%s档）", s.JPEGQ, presetName(s.Level)))
	}
	if displayScale > 0 && displayScale < 0.97 {
		reasons = append(reasons, fmt.Sprintf("窗口缩小显示 %.0f%%", displayScale*100))
	}
	return strings.Join(reasons, "；")
}

// Advice is the matching hint for the tooltip.
func (s HostStats) Advice(displayScale float64) string {
	video := s.Codec != "" && s.Codec != "JPEG"
	var tips []string
	if s.QoS && s.Ratio < 0.95 {
		tips = append(tips, "网络跟不上：自适应在降码率/画质，换更好的网络或用直连（局域网 / P2P）代替中转")
	} else if video && s.Level < 2 {
		tips = append(tips, "带宽有富余时把画质切到「清晰」（码率 ×1.5）")
	}
	if video && !s.Hardware && s.EncodeMs > 30 {
		tips = append(tips, "被控端在用软件编码，CPU 吃紧；显卡硬件编码不可用时可试 codec = jpeg")
	}
	if displayScale > 0 && displayScale < 0.97 {
		tips = append(tips, "窗口比远程屏幕小，缩放本身会变糊：最大化 / 全屏，或分辨率设为与窗口相近")
	}
	return strings.Join(tips, "\n")
}
