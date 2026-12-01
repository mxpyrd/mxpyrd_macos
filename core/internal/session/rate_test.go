package session

import "testing"

func TestEncoderKbpsCompensatesSlowCapture(t *testing.T) {
	v := &hostVideo{h: &Host{}}
	if got := v.encoderKbps(4000, 60); got != 4000 {
		t.Fatalf("no measurement: %d", got)
	}
	v.tickCost = 66.7 // ~15 fps against 60
	if got := v.encoderKbps(4000, 60); got != 16000 {
		t.Fatalf("15 fps: %d", got)
	}
	v.tickCost = 62.5 // 16 fps: 3.75x, within hysteresis -> stays 4x
	if got := v.encoderKbps(4000, 60); got != 16000 {
		t.Fatalf("hysteresis: %d", got)
	}
	v.tickCost = 10 // faster than target
	if got := v.encoderKbps(4000, 60); got != 4000 {
		t.Fatalf("fast: %d", got)
	}
	v.tickCost = 500 // capped
	if got := v.encoderKbps(4000, 60); got != 16000 {
		t.Fatalf("cap: %d", got)
	}
}
