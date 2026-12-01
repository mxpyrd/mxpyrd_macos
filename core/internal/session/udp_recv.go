package session

import (
	"sync"
	"time"
)

// Viewer side reassembly of video datagrams.

const (
	// udpReorderWait is how long a complete frame waits for an older one
	// that is still missing before the older one is given up.
	udpReorderWait = 40 * time.Millisecond
	// udpFrameTimeout gives up a frame whose first shard arrived this long
	// ago without the frame becoming decodable.
	udpFrameTimeout = 150 * time.Millisecond
	// udpSentGrace gives up frames the host announced (MsgUDPSent) when not
	// a single shard of them arrived within this time.
	udpSentGrace = 150 * time.Millisecond
)

type blockAsm struct {
	data, parity int
	shards       [][]byte
	have         int
	done         bool
}

type frameAsm struct {
	frameLen, shard, total, per int
	blocks                      []blockAsm
	doneBlocks                  int
	repaired                    bool
	first                       time.Time
}

type readyFrame struct {
	payload []byte
	at      time.Time
}

// udpEvent hands one frame (or a given-up frame, payload nil) to the decoder.
type udpEvent struct {
	id      uint32
	payload []byte
	gap     bool // frames before this one were lost
}

type udpReassembler struct {
	mu       sync.Mutex
	started  bool
	last     uint32 // newest frame delivered or given up
	asm      map[uint32]*frameAsm
	ready    map[uint32]readyFrame
	sent     uint32 // host's newest frame id (MsgUDPSent)
	sentAt   time.Time
	pendGap  bool
	stats    udpStats
	emit     func(udpEvent)
	nowFunc  func() time.Time
	rsShapes rsCache
}

func newUDPReassembler(emit func(udpEvent)) *udpReassembler {
	return &udpReassembler{
		asm: make(map[uint32]*frameAsm), ready: make(map[uint32]readyFrame),
		emit: emit, nowFunc: time.Now,
	}
}

func newer(a, b uint32) bool { return int32(a-b) > 0 }

// addShard takes one decrypted shard datagram.
func (r *udpReassembler) addShard(plain []byte) {
	h, body, ok := parseShardHeader(plain)
	if !ok {
		return
	}
	now := r.nowFunc()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.Shards++
	if !r.started {
		r.started = true
		r.last = h.frameID - 1
		r.pendGap = true // the stream may start mid-GOP
	}
	if !newer(h.frameID, r.last) {
		return
	}
	if _, done := r.ready[h.frameID]; done {
		return
	}
	fa := r.asm[h.frameID]
	if fa == nil {
		total, per, ok := layoutFor(int(h.frameLen), len(body), int(h.blocks))
		if !ok {
			return
		}
		fa = &frameAsm{frameLen: int(h.frameLen), shard: len(body), total: total, per: per,
			blocks: make([]blockAsm, h.blocks), first: now}
		r.asm[h.frameID] = fa
	}
	if fa.frameLen != int(h.frameLen) || fa.shard != len(body) || len(fa.blocks) != int(h.blocks) {
		return
	}
	b := &fa.blocks[h.block]
	if b.shards == nil {
		if int(h.data) != blockData(fa.total, fa.per, int(h.block)) {
			return
		}
		b.data, b.parity = int(h.data), int(h.parity)
		b.shards = make([][]byte, b.data+b.parity)
	}
	if b.done || b.data != int(h.data) || b.parity != int(h.parity) || b.shards[h.index] != nil {
		r.flush(now)
		return
	}
	s := make([]byte, len(body))
	copy(s, body)
	b.shards[h.index] = s
	b.have++
	if b.have >= b.data {
		missing := !allData(b)
		if r.finishBlock(b) {
			if missing {
				fa.repaired = true
			}
			b.done = true
			fa.doneBlocks++
		}
	}
	if fa.doneBlocks == len(fa.blocks) {
		out := make([]byte, 0, fa.total*fa.shard)
		for i := range fa.blocks {
			for j := 0; j < fa.blocks[i].data; j++ {
				out = append(out, fa.blocks[i].shards[j]...)
			}
		}
		if fa.repaired {
			r.stats.Repaired++
		}
		delete(r.asm, h.frameID)
		r.ready[h.frameID] = readyFrame{payload: out[:fa.frameLen], at: now}
	}
	r.flush(now)
}

func allData(b *blockAsm) bool {
	for i := 0; i < b.data; i++ {
		if b.shards[i] == nil {
			return false
		}
	}
	return true
}

// finishBlock restores missing data shards from parity when needed.
func (r *udpReassembler) finishBlock(b *blockAsm) bool {
	if allData(b) {
		return true
	}
	enc, err := r.rsShapes.get(b.data, b.parity)
	if err != nil {
		return false
	}
	if err := enc.ReconstructData(b.shards); err != nil {
		return false
	}
	return true
}

// noteSent records the host's newest frame id (MsgUDPSent).
func (r *udpReassembler) noteSent(id uint32) {
	now := r.nowFunc()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.started {
		return
	}
	if newer(id, r.sent) || r.sentAt.IsZero() {
		r.sent, r.sentAt = id, now
	}
	r.flush(now)
}

// tick gives up frames that waited too long.
func (r *udpReassembler) tick() {
	now := r.nowFunc()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flush(now)
}

// flush delivers frames in order and gives up the oldest missing one when
// it is clearly not coming. Called with r.mu held.
func (r *udpReassembler) flush(now time.Time) {
	for r.started {
		next := r.last + 1
		if f, ok := r.ready[next]; ok {
			delete(r.ready, next)
			r.last = next
			r.stats.Delivered++
			r.emit(udpEvent{id: next, payload: f.payload, gap: r.pendGap})
			r.pendGap = false
			continue
		}
		if !r.late(next, now) {
			break
		}
		delete(r.asm, next)
		r.last = next
		r.stats.Lost++
		r.pendGap = true
		// Tell the decoder now when nothing newer is waiting, so the host
		// gets the acknowledgement (and the keyframe request) at once.
		if !r.anyNewer(next) {
			r.emit(udpEvent{id: next, gap: true})
			r.pendGap = false
		}
	}
	// Forget partial frames that can no longer matter.
	for id, fa := range r.asm {
		if !newer(id, r.last) || now.Sub(fa.first) > time.Second {
			delete(r.asm, id)
		}
	}
}

func (r *udpReassembler) anyNewer(id uint32) bool {
	for k := range r.ready {
		if newer(k, id) {
			return true
		}
	}
	for k := range r.asm {
		if newer(k, id) {
			return true
		}
	}
	return false
}

// late reports whether frame id should be given up.
func (r *udpReassembler) late(id uint32, now time.Time) bool {
	if fa, ok := r.asm[id]; ok {
		if now.Sub(fa.first) >= udpFrameTimeout {
			return true
		}
	}
	for k, f := range r.ready {
		if newer(k, id) && now.Sub(f.at) >= udpReorderWait {
			return true
		}
	}
	for k, fa := range r.asm {
		if newer(k, id) && now.Sub(fa.first) >= udpFrameTimeout {
			return true
		}
	}
	if !r.sentAt.IsZero() && !newer(id, r.sent) {
		if _, partial := r.asm[id]; !partial && now.Sub(r.sentAt) >= udpSentGrace {
			return true
		}
	}
	return false
}

func (r *udpReassembler) snapshot() udpStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}
