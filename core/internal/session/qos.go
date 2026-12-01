package session

import (
	"sync"
	"time"
)

// Network adaptive quality control, ported from RustDesk's video QoS
// (src/server/video_qos.rs, 1.5.0, AGPL-3.0) and adapted to mxpy_rd's JPEG
// pipeline.
//
// Measurement: the host stamps every MsgFrame it writes and the viewer
// acknowledges every frame after painting it (MsgFrameAck). The time from
// writing a frame to receiving its acknowledgement is the "delay". Like
// RustDesk's TestDelay it shares the video path, so it measures the queue in
// front of the video (socket buffers, relay, KCP window, viewer decode) plus
// the path RTT, not the RTT alone. No protocol change is needed and older
// viewers, which never acknowledge, simply leave QoS disabled.
//
// The delay above a slowly learned baseline ("excess") drives two knobs:
//
//   - ratio (0.15..1): the size of each frame. RustDesk scales the encoder
//     bitrate; here it lowers JPEG quality first (down to 40) and then the
//     capture width (down to 800 px). Lowering it is the first answer to
//     congestion because fewer frames alone do not drain a queue of large
//     frames fast enough.
//   - fps: the capture rate, capped by the viewer's chosen frame rate.
//
// Rules kept from RustDesk: one sample per second, a 150 ms excess threshold,
// three bad samples in a row before the frame rate drops (at most by a fifth,
// halved at once for a full second of excess), size reductions of 0.95..0.5
// by severity once two bad samples confirm congestion, slow increases every
// three seconds only while the screen is actually changing, a fast return to
// the level held before congestion after two good samples (rolled back if it
// congests again at once), doubling at startup on a clean link, and a brake
// that halves the frame rate for every second an acknowledgement is overdue.

const (
	qosDelayGood    = 150 // ms of excess delay still considered healthy
	qosInitFPS      = 15
	qosMinAutoFPS   = 5
	qosSampleEvery  = time.Second
	qosAdjustEvery  = 3 * time.Second
	qosRatioMin     = 0.15
	qosRatioMax     = 1.0
	qosRestoreGuard = 5
	qosHistoryLen   = 2
	qosSendRing     = 64

	qosQualityFloor = 40
	qosWidthFloor   = 800
	qosWidthStep    = 160
)

// rttBaseline follows the lowest delay seen, the delay of an empty queue.
// Lower samples are adopted at once; a higher floor is learned gradually and
// only once it has stopped rising, since a rising floor can be a growing queue.
type rttBaseline struct {
	base    int
	have    bool
	samples []int
}

func (r *rttBaseline) update(d int) {
	const window = 20
	if len(r.samples) >= window {
		r.samples = r.samples[1:]
	}
	r.samples = append(r.samples, d)
	if !r.have || d < r.base {
		r.base, r.have = d, true
	}
	if len(r.samples) < window {
		return
	}
	older := qMinOf(r.samples[:window/2])
	recent := qMinOf(r.samples[window/2:])
	if recent > older+10 {
		return
	}
	if rise := qMin(older, recent) - r.base; rise > 0 {
		r.base += qClamp(rise/2, 1, 50)
	}
}

func (r *rttBaseline) get() int {
	if !r.have {
		return 0
	}
	return r.base
}

// A nil *qosController is valid and leaves every setting unchanged.
type qosController struct {
	mu sync.Mutex

	enabled bool // an acknowledgement has been seen

	sendAt   [qosSendRing]time.Time
	sentSeq  uint32
	ackedSeq uint32

	winSum, winN int
	sentInWindow int

	base rttBaseline
	hist []int

	level  int // quality level 0 fluent, 1 balanced, 2 sharp
	capFPS int // the viewer's frame-rate choice
	fps    int // 0 until the first sample

	quickInc, incCount int
	consecBad, fpsBad  int
	good               int
	repliesAfterCut    int // -1 none
	fpsBefore          int // 0 none
	sinceRestore       int // -1 none
	stallTicks         int
	stallRef           int // 0 none
	startupGood        int // -1 ends startup acceleration

	ratio      float64
	lastAdjust time.Time
}

func newQoS() *qosController {
	return &qosController{
		ratio:           qosRatioMax,
		capFPS:          qosInitFPS,
		level:           1,
		repliesAfterCut: -1,
		sinceRestore:    -1,
		lastAdjust:      time.Now(),
	}
}

// onSend records the moment frame seq (1-based, cumulative) was written.
func (q *qosController) onSend(seq uint32) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.sendAt[seq%qosSendRing] = time.Now()
	q.sentSeq = seq
	q.sentInWindow++
	q.mu.Unlock()
}

// onAck takes the viewer's cumulative acknowledgement.
func (q *qosController) onAck(n uint32) {
	if q == nil {
		return
	}
	now := time.Now()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.enabled = true
	if int32(n-q.ackedSeq) <= 0 || int32(q.sentSeq-n) < 0 || q.sentSeq-n >= qosSendRing {
		return
	}
	q.ackedSeq = n
	if t := q.sendAt[n%qosSendRing]; !t.IsZero() {
		q.winSum += int(now.Sub(t) / time.Millisecond)
		q.winN++
	}
}

// resetRatio follows a quality choice made by the viewer: start again from
// the full size of the new setting.
func (q *qosController) resetRatio() {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.ratio = qosRatioMax
	q.mu.Unlock()
}

// tick runs once a second: it turns the acknowledgements of the last second
// into one sample, applies the overdue brake when none arrived, and makes the
// periodic size adjustment.
func (q *qosController) tick(now time.Time) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.enabled {
		return
	}
	if q.winN > 0 {
		d := q.winSum / q.winN
		q.winSum, q.winN = 0, 0
		q.onDelay(d, now)
	} else if q.sentSeq != q.ackedSeq {
		if t := q.sendAt[(q.ackedSeq+1)%qosSendRing]; !t.IsZero() {
			q.onStall(int(now.Sub(t)/time.Millisecond), now)
		}
	}
	if now.Sub(q.lastAdjust) >= qosAdjustEvery {
		q.adjustRatio(q.sentInWindow >= 2*int(qosAdjustEvery/time.Second), now)
	}
}

// effective returns the capture width, JPEG quality and frame rate to use
// for the viewer's chosen settings. nativeW is the source width used when
// baseW is 0 (native resolution).
func (q *qosController) effective(baseW, baseQ, baseFPS, nativeW, level int) (int, int, int) {
	if q == nil {
		return baseW, baseQ, qMax(baseFPS, 1)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if baseFPS < 1 {
		baseFPS = 1
	}
	q.capFPS = baseFPS
	q.level = level
	if !q.enabled {
		return baseW, baseQ, baseFPS
	}
	w, quality := baseW, baseQ
	floorQ := qMin(baseQ, qosQualityFloor)
	if q.ratio >= 0.5 {
		quality = floorQ + int(float64(baseQ-floorQ)*(q.ratio-0.5)/0.5+0.5)
	} else {
		quality = floorQ
		bw := baseW
		if bw == 0 {
			bw = nativeW
		}
		if bw > 0 {
			nw := int(float64(bw) * q.ratio / 0.5)
			nw = nw / qosWidthStep * qosWidthStep
			if nw < qosWidthFloor {
				nw = qosWidthFloor
			}
			if nw < bw {
				w = nw
			}
		}
	}
	fps := baseFPS
	if q.fps > 0 && q.fps < fps {
		fps = q.fps
	}
	return w, quality, fps
}

// status reports the learned baseline and the current excess for logging.
func (q *qosController) status() (enabled bool, baseMs, excessMs int, ratio float64) {
	if q == nil {
		return false, 0, 0, qosRatioMax
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.enabled, q.base.get(), q.avgDelay(), q.ratio
}

func (q *qosController) addHist(d int) {
	if len(q.hist) >= qosHistoryLen {
		q.hist = q.hist[1:]
	}
	q.hist = append(q.hist, d)
}

// avgDelay is the average delay above the baseline.
func (q *qosController) avgDelay() int {
	if len(q.hist) == 0 {
		return qosDelayGood
	}
	sum := 0
	for _, d := range q.hist {
		sum += d
	}
	return qMax(sum/len(q.hist)-q.base.get(), 0)
}

func (q *qosController) canReduceRatio() bool {
	return q.ratio > qosRatioMin*1.02
}

func (q *qosController) needsCut() bool {
	return q.consecBad >= 2 || q.stallTicks >= 2
}

func (q *qosController) curFPS() int {
	if q.fps > 0 {
		return q.fps
	}
	return qMin(qosInitFPS, q.capFPS)
}

func (q *qosController) onDelay(delay int, now time.Time) {
	// For a bad network a small fps means quick reaction and higher quality.
	minFPS, normalFPS := 10, 20
	switch q.level {
	case 2:
		minFPS, normalFPS = 8, 16
	case 0:
		minFPS, normalFPS = 12, 24
	}
	bitrateFirst := q.canReduceRatio()
	dividend := qosDelayGood * minFPS

	delay = qMax(delay, 10)
	q.stallTicks = 0
	braked := q.stallRef != 0
	q.stallRef = 0
	oldAvg := q.avgDelay()
	if !braked {
		q.base.update(delay)
	}
	q.addHist(delay)
	avg := qMax(q.avgDelay(), 10)
	userCap := q.capFPS
	cur := q.curFPS()
	fps := cur

	switch {
	case avg < 50:
		q.quickInc++
		step := 0
		if fps < normalFPS {
			step = 1
		}
		if q.quickInc >= 3 {
			q.quickInc = 0
			step = 5
		}
		fps = qMax(minFPS, fps+step)
	case avg < 100:
		step := 0
		if avg < oldAvg && fps < normalFPS {
			step = 1
		}
		fps = qMax(minFPS, fps+step)
	case avg < qosDelayGood:
		fps = qMax(minFPS, fps)
	default:
		divided := int(float64(fps)/(float64(avg)/qosDelayGood) + 0.999)
		switch {
		case avg < 200:
			fps = qMax(minFPS, divided)
		case avg < 300:
			fps = qMin(minFPS, divided)
		case avg < 600:
			fps = dividend / avg
		default:
			fps = qMin(dividend/avg, divided)
		}
	}
	if avg < qosDelayGood {
		q.incCount++
	} else {
		q.incCount = 0
	}
	if q.incCount >= 3 {
		q.incCount = 0
		fps++
	}
	if avg > 50 {
		q.quickInc = 0
	}
	if bitrateFirst {
		// While the frames can still shrink, the frame rate keeps its floor.
		fps = qMax(fps, minFPS)
	}
	fps = qMax(fps, qMin(qosMinAutoFPS, userCap))
	fps = q.limitFPSChange(cur, fps, delay, bitrateFirst, braked)
	fps = q.accelerateStartup(cur, fps, userCap, delay, braked)
	reduce := bitrateFirst && q.needsCut() && q.repliesAfterCut < 0
	fps = qClamp(fps, 1, userCap)
	first := q.fps == 0
	q.fps = fps

	if (first || reduce) && now.Sub(q.lastAdjust) >= qosAdjustEvery {
		q.adjustRatio(false, now)
	}
}

func (q *qosController) limitFPSChange(cur, fps, delay int, bitrateFirst, braked bool) int {
	delay = qMax(delay-q.base.get(), 0)
	if q.sinceRestore >= 0 {
		q.sinceRestore++
	}
	if delay < qosDelayGood {
		q.consecBad, q.fpsBad = 0, 0
		q.repliesAfterCut = -1
		q.good = qMin(q.good+1, 3)
		return q.recover(cur, fps)
	}
	q.consecBad = qMin(q.consecBad+1, 3)
	q.fpsBad = qMin(q.fpsBad+1, 3)
	if q.repliesAfterCut >= 0 {
		q.repliesAfterCut = qMin(q.repliesAfterCut+1, 2)
	}
	recentRestore := q.sinceRestore >= 0 && q.sinceRestore <= qosRestoreGuard
	failedRestore := delay >= 600 && recentRestore
	// A level that congests right after being restored is not the level to return to.
	if recentRestore && (failedRestore || q.consecBad >= 3) {
		q.fpsBefore = cur - cur/4
		q.sinceRestore = -1
	}
	if fps >= cur || braked {
		return cur
	}
	// An extra second of delay cannot wait for another confirmation.
	if !failedRestore && delay < 1000 &&
		(q.fpsBad < 3 || (bitrateFirst && qMax(q.repliesAfterCut, 0) < 2)) {
		return cur
	}
	divisor := 5
	if delay >= 1000 || failedRestore {
		divisor = 2
	}
	q.onReduction(cur)
	return qMax(fps, cur-qMax(cur/divisor, 1))
}

// recover lets fresh good samples raise the rate: a little at first, then
// back to the level held before congestion.
func (q *qosController) recover(cur, fps int) int {
	gradual := cur + qMax(cur/10, 1)
	level := 0
	if q.fpsBefore > cur {
		level = q.fpsBefore
	}
	switch {
	case q.good >= 2 && level > 0:
		q.fpsBefore = 0
		q.sinceRestore = 0
		return qMax(fps, level)
	case q.good == 3:
		q.fpsBefore = 0
		return qMax(fps, cur+qMax(cur/5, 2))
	}
	return gradual
}

func (q *qosController) accelerateStartup(cur, fps, userCap, delay int, braked bool) int {
	if q.startupGood < 0 {
		return fps
	}
	excess := qMax(delay-q.base.get(), 0)
	if braked || excess >= 50 || cur >= userCap {
		q.startupGood = -1
		return fps
	}
	q.startupGood++
	if q.startupGood < 2 {
		return fps
	}
	q.startupGood = 0
	acc := qMin(qMax(fps, cur*2), userCap)
	if acc >= userCap {
		q.startupGood = -1
	}
	return acc
}

func (q *qosController) onReduction(cur int) {
	q.startupGood = -1
	q.good = 0
	q.fpsBad = 0
	if q.fpsBefore == 0 {
		q.fpsBefore = cur
	}
}

// ratioReduction is the size step this viewer's evidence calls for.
func (q *qosController) ratioReduction() (float64, bool) {
	if !q.needsCut() {
		return 0, false
	}
	excess := q.avgDelay()
	confirmed := q.consecBad >= 3
	switch {
	case excess < 200:
		return 0.95, true
	case excess < 300:
		return 0.9, true
	case excess < 500:
		if confirmed {
			return 0.7, true
		}
		return 0.85, true
	case confirmed:
		return 0.5, true
	default:
		return 0.8, true
	}
}

func (q *qosController) adjustRatio(dynamic bool, now time.Time) {
	maxDelay := q.avgDelay()
	factor, cut := q.ratioReduction()
	if !cut && maxDelay >= qosDelayGood {
		// Elevated but unconfirmed: no change and no cooldown either.
		q.sentInWindow = 0
		return
	}
	v := q.ratio
	switch {
	case cut:
		v *= factor
	case !dynamic:
	case maxDelay < 50:
		v *= 1.15
	case maxDelay < 100:
		v *= 1.1
	default:
		v *= 1.05
	}
	nv := qClampF(v, qosRatioMin, qosRatioMax)
	if cut && q.needsCut() && q.repliesAfterCut < 0 {
		// One outstanding sample may predate the change.
		if nv < q.ratio {
			q.repliesAfterCut = 0
		} else {
			q.repliesAfterCut = 2
		}
	}
	q.ratio = nv
	q.sentInWindow = 0
	q.lastAdjust = now
}

// onStall halves the frame rate for every second the oldest frame stays
// unacknowledged beyond the first, down to qosMinAutoFPS.
func (q *qosController) onStall(elapsed int, now time.Time) {
	if elapsed <= 2000 {
		return
	}
	q.stallTicks = qMin(q.stallTicks+1, 255)
	q.addHist(elapsed)
	ref := q.stallRef
	if ref == 0 {
		ref = q.curFPS()
		q.stallRef = ref
		q.onReduction(ref)
	}
	shift := qMin(qMax(elapsed/1000-1, 0), 5)
	userCap := q.capFPS
	cur := q.curFPS()
	fps := qClamp(ref>>uint(shift), qMin(qosMinAutoFPS, userCap), userCap)
	q.fps = qMin(fps, cur)
}

func qMinOf(s []int) int {
	m := s[0]
	for _, v := range s[1:] {
		if v < m {
			m = v
		}
	}
	return m
}

func qMin(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func qMax(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func qClamp(v, lo, hi int) int {
	if hi < lo {
		hi = lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func qClampF(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
