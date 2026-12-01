package session

import "testing"

func TestStreamSettingsMaxKbps(t *testing.T) {
	in := StreamSettings{MaxWidth: 1920, Quality: 80, FPS: 60, MaxKbps: 8000}
	out, err := decodeStreamSettings(encodeStreamSettings(in))
	if err != nil || out != in {
		t.Fatalf("round trip: %+v %v", out, err)
	}
	// An older viewer sends 5 bytes: no cap.
	old := encodeStreamSettings(in)[:5]
	out, err = decodeStreamSettings(old)
	if err != nil || out.MaxKbps != 0 || out.FPS != 60 {
		t.Fatalf("old payload: %+v %v", out, err)
	}
}
