package session

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestCaptureFailLogThrottles(t *testing.T) {
	var lines []string
	logf := func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }
	var c captureFailLog
	t0 := time.Unix(1000, 0)
	e := errors.New("抓屏失败 (BitBlt)")
	for i := 0; i < 600; i++ { // 5 minutes at 2/s
		c.failAt(t0.Add(time.Duration(i)*500*time.Millisecond), e, logf)
	}
	if len(lines) != 5 {
		t.Fatalf("got %d lines: %q", len(lines), lines)
	}
	c.okAt(t0.Add(300*time.Second), logf)
	if len(lines) != 6 {
		t.Fatalf("no recovery line: %q", lines)
	}
	c.okAt(t0.Add(301*time.Second), logf)
	if len(lines) != 6 {
		t.Fatalf("extra line after recovery")
	}
	t.Log(lines)
}
