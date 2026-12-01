package session

import (
	"fmt"
	"time"
)

// captureFailLog keeps a capture outage from flooding the log. While the
// screen is locked (or the secure desktop / UAC prompt is up) the normal
// session cannot read the desktop and every capture fails, about twice a
// second. Only the first failure is logged, then a reminder at most once a
// minute, and one line when capture recovers.
type captureFailLog struct {
	since   time.Time
	last    time.Time
	count   int
	lastErr string
}

const captureFailRemind = time.Minute

func (c *captureFailLog) fail(err error, logf func(string, ...any)) {
	c.failAt(time.Now(), err, logf)
}

func (c *captureFailLog) failAt(now time.Time, err error, logf func(string, ...any)) {
	msg := fmt.Sprint(err)
	c.count++
	if c.since.IsZero() {
		c.since, c.last, c.lastErr = now, now, msg
		logf("抓屏失败: %s（可能已锁屏、切换用户或弹出了 UAC 安全桌面；重复的失败不再逐条记录）", msg)
		return
	}
	if msg != c.lastErr {
		c.last, c.lastErr = now, msg
		logf("抓屏失败: %s", msg)
		return
	}
	if now.Sub(c.last) >= captureFailRemind {
		c.last = now
		logf("抓屏仍失败: %s（已持续 %s，失败 %d 次）", msg, roundDur(now.Sub(c.since)), c.count)
	}
}

func (c *captureFailLog) ok(logf func(string, ...any)) {
	c.okAt(time.Now(), logf)
}

func (c *captureFailLog) okAt(now time.Time, logf func(string, ...any)) {
	if c.since.IsZero() {
		return
	}
	if c.count > 1 {
		logf("抓屏已恢复（中断 %s，失败 %d 次）", roundDur(now.Sub(c.since)), c.count)
	} else {
		logf("抓屏已恢复")
	}
	*c = captureFailLog{}
}

func roundDur(d time.Duration) time.Duration {
	if d >= time.Minute {
		return d.Round(time.Second)
	}
	return d.Round(100 * time.Millisecond)
}
