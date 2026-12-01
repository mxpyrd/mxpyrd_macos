package session

import (
	"testing"
	"time"
)

// simulate feeds one delay sample per second, as tick does, with the screen
// changing (dynamic) the whole time.
func simulate(q *qosController, now *time.Time, delays ...int) {
	for _, d := range delays {
		*now = now.Add(time.Second)
		q.mu.Lock()
		q.onDelay(d, *now)
		if now.Sub(q.lastAdjust) >= qosAdjustEvery {
			q.adjustRatio(true, *now)
		}
		q.mu.Unlock()
	}
}

func repeat(d, n int) []int {
	s := make([]int, n)
	for i := range s {
		s[i] = d
	}
	return s
}

func newTestQoS(capFPS int) (*qosController, time.Time) {
	q := newQoS()
	q.enabled = true
	q.capFPS = capFPS
	now := time.Now()
	q.lastAdjust = now
	return q, now
}

func TestQoSHighRTTIsNotCongestion(t *testing.T) {
	q, now := newTestQoS(15)
	simulate(q, &now, repeat(300, 30)...)
	if q.ratio < qosRatioMax {
		t.Fatalf("a steady 300 ms path cut the size: ratio %.2f", q.ratio)
	}
	if q.fps < 15 {
		t.Fatalf("a steady 300 ms path cut the frame rate: %d", q.fps)
	}
}

func TestQoSCongestionShrinksThenRecovers(t *testing.T) {
	q, now := newTestQoS(15)
	simulate(q, &now, repeat(40, 5)...)
	simulate(q, &now, repeat(900, 12)...)
	if q.ratio > 0.5 {
		t.Fatalf("sustained 860 ms excess left ratio at %.2f", q.ratio)
	}
	if q.fps >= 15 {
		t.Fatalf("sustained congestion left fps at %d", q.fps)
	}
	low := q.ratio
	simulate(q, &now, repeat(40, 30)...)
	if q.ratio <= low {
		t.Fatalf("clean link did not raise the ratio: %.2f", q.ratio)
	}
	if q.fps != 15 {
		t.Fatalf("clean link did not restore fps: %d", q.fps)
	}
}

func TestQoSSingleSpikeIsIgnored(t *testing.T) {
	q, now := newTestQoS(15)
	simulate(q, &now, repeat(40, 5)...)
	for i := 0; i < 10; i++ {
		simulate(q, &now, 800, 40, 40)
	}
	if q.ratio < qosRatioMax || q.fps < 15 {
		t.Fatalf("isolated spikes reduced quality: ratio %.2f fps %d", q.ratio, q.fps)
	}
}

func TestQoSStallBrake(t *testing.T) {
	q, now := newTestQoS(15)
	simulate(q, &now, repeat(40, 5)...)
	q.mu.Lock()
	q.onStall(3000, now)
	fps := q.fps
	q.mu.Unlock()
	if fps > 8 {
		t.Fatalf("3 s overdue ack should halve 15 fps, got %d", fps)
	}
}

func TestQoSEffectiveMapping(t *testing.T) {
	q := newQoS()
	if w, qq, f := q.effective(2560, 80, 15, 1920, 1); w != 2560 || qq != 80 || f != 15 {
		t.Fatalf("disabled QoS changed settings: %d %d %d", w, qq, f)
	}
	q.enabled = true
	q.ratio = 1
	if w, qq, _ := q.effective(2560, 80, 15, 1920, 1); w != 2560 || qq != 80 {
		t.Fatalf("full ratio: %d %d", w, qq)
	}
	q.ratio = 0.75
	if _, qq, _ := q.effective(2560, 80, 15, 1920, 1); qq != 60 {
		t.Fatalf("ratio 0.75 quality %d, want 60", qq)
	}
	q.ratio = 0.25
	if w, qq, _ := q.effective(0, 95, 15, 1920, 2); w != 960 || qq != 40 {
		t.Fatalf("ratio 0.25 native: width %d quality %d", w, qq)
	}
	q.ratio = qosRatioMin
	if w, _, _ := q.effective(0, 95, 15, 1920, 2); w != qosWidthFloor {
		t.Fatalf("width floor: %d", w)
	}
}

func TestQoSAckDelay(t *testing.T) {
	q := newQoS()
	q.onSend(1)
	time.Sleep(20 * time.Millisecond)
	q.onAck(1)
	if !q.enabled || q.winN != 1 || q.winSum < 15 {
		t.Fatalf("ack not measured: enabled %v n %d sum %d", q.enabled, q.winN, q.winSum)
	}
	q.onAck(1) // duplicate
	if q.winN != 1 {
		t.Fatalf("duplicate ack counted")
	}
}
