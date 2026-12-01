package transport

import (
	"encoding/json"
	"testing"
)

func TestConfigJSON(t *testing.T) {
	c := Config{Mode: ModeAuto, Server: "s:9528", Room: "123456789", Token: "0123456789abcdef", DeviceKey: NewDeviceKey(), OnID: func(string) {}}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var d Config
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	if d.Server != c.Server || d.Room != c.Room || d.Token != c.Token || string(d.DeviceKey) != string(c.DeviceKey) {
		t.Fatalf("round trip lost fields: %+v", d)
	}
}
