package session

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"

	"mxpyrd/internal/dgram"

	"github.com/klauspost/reedsolomon"
)

// Video over UDP (v1.14).
//
// The reliable message stream (TCP on a LAN, KCP on P2P, TCP through the
// relay) keeps carrying control, input, cursor and acknowledgements. Once
// both peers agree, H.264 / H.265 access units travel as encrypted UDP
// datagrams instead: each frame is cut into shards, Reed-Solomon parity is
// added per block, and a frame that cannot be repaired is skipped rather than
// retransmitted. A skipped delta frame makes the viewer wait for (and ask for)
// the next keyframe. Nothing ever waits behind a lost packet.
//
// Negotiation, all inside the encrypted stream:
//
//	viewer -> host  MsgUDPOffer   [version]
//	host -> viewer  MsgUDPAccept  [version][kind][port u16]
//	                kind 0: no datagram path, 1: the P2P socket, 2: LAN UDP port
//	viewer -> host  hello datagrams until the host answers with helloAck
//	viewer -> host  MsgUDPReady   once a helloAck arrived (both directions work)
//	host -> viewer  video datagrams from the next keyframe on
//	viewer -> host  MsgUDPStats   once a second (shards, repairs, lost frames)
//	host -> viewer  MsgUDPSent    [last frame id] while frames may be missing
//	host -> viewer  MsgUDPOff     [last frame id] when it returns to the stream
//	viewer -> host  MsgRFI        [first][last] lost frames (v1.18, when both
//	                sides set udpFlagRFI): the host invalidates them in the
//	                encoder and flags the next frame videoFlagRecovery, or
//	                sends a keyframe when its encoder cannot
//
// Older peers never send MsgUDPOffer or ignore it, so they keep streaming over
// the reliable connection.

const (
	udpVersion = 1

	udpKindNone = 0
	udpKindP2P  = 1
	udpKindLAN  = 2

	// Datagram plaintext types.
	udpHello     = 1 // viewer -> host [nonce 8]
	udpHelloAck  = 2 // host -> viewer [nonce 8]
	udpShard     = 3 // host -> viewer, see shardHeader
	udpKeepalive = 4 // viewer -> host

	// udpShardSize keeps every datagram (magic, sequence, header, shard and
	// GCM tag: 1143 bytes) under the 1200 byte budget KCP uses on the same
	// path, well clear of fragmentation on PPPoE and VPN links.
	udpShardSize = 1100
	// udpMaxBlockData bounds the data shards per Reed-Solomon block.
	udpMaxBlockData = 48
	udpSeqSize      = 8
	shardHeaderSize = 14
	udpMaxPacket    = 1500
)

var errUDPPacket = errors.New("bad udp packet")

// udpCrypto seals datagrams with per-direction AES-256-GCM keys derived from
// the session master key. The nonce is the packet's sequence number, sent in
// clear; a forged or replayed-from-another-session packet fails to open.
type udpCrypto struct {
	send, recv cipher.AEAD
	seq        atomic.Uint64
}

func newUDPCrypto(master []byte, server bool) (*udpCrypto, error) {
	mk := func(label string) (cipher.AEAD, error) {
		b, err := aes.NewCipher(hmacSHA256(master, label))
		if err != nil {
			return nil, err
		}
		return cipher.NewGCM(b)
	}
	s2c, err := mk("mxpyrd-udp-s2c")
	if err != nil {
		return nil, err
	}
	c2s, err := mk("mxpyrd-udp-c2s")
	if err != nil {
		return nil, err
	}
	if server {
		return &udpCrypto{send: s2c, recv: c2s}, nil
	}
	return &udpCrypto{send: c2s, recv: s2c}, nil
}

func udpNonce(seq uint64) []byte {
	var n [12]byte
	binary.BigEndian.PutUint64(n[4:], seq)
	return n[:]
}

// seal appends magic, sequence number and ciphertext of plain to dst.
func (u *udpCrypto) seal(dst, plain []byte) []byte {
	seq := u.seq.Add(1)
	dst = append(dst, dgram.Magic[:]...)
	var s [udpSeqSize]byte
	binary.BigEndian.PutUint64(s[:], seq)
	dst = append(dst, s[:]...)
	return u.send.Seal(dst, udpNonce(seq), plain, nil)
}

// open verifies and decrypts one datagram in place.
func (u *udpCrypto) open(pkt []byte) ([]byte, error) {
	h := len(dgram.Magic) + udpSeqSize
	if len(pkt) < h+u.recv.Overhead()+1 || !dgram.IsVideo(pkt) {
		return nil, errUDPPacket
	}
	seq := binary.BigEndian.Uint64(pkt[len(dgram.Magic):h])
	plain, err := u.recv.Open(pkt[h:h], udpNonce(seq), pkt[h:], nil)
	if err != nil || len(plain) == 0 {
		return nil, errUDPPacket
	}
	return plain, nil
}

// shardHeader precedes every video shard.
//
//	[type 3][frame id u32][frame length u32][block][blocks][data][parity][index]
//
// All shards of a frame have the same size; the frame's data shards are split
// evenly over its blocks (see frameLayout).
type shardHeader struct {
	frameID  uint32
	frameLen uint32
	block    uint8
	blocks   uint8
	data     uint8
	parity   uint8
	index    uint8
}

func (s shardHeader) put(b []byte) {
	b[0] = udpShard
	binary.BigEndian.PutUint32(b[1:], s.frameID)
	binary.BigEndian.PutUint32(b[5:], s.frameLen)
	b[9], b[10], b[11], b[12], b[13] = s.block, s.blocks, s.data, s.parity, s.index
}

func parseShardHeader(b []byte) (shardHeader, []byte, bool) {
	if len(b) <= shardHeaderSize || b[0] != udpShard {
		return shardHeader{}, nil, false
	}
	s := shardHeader{
		frameID:  binary.BigEndian.Uint32(b[1:]),
		frameLen: binary.BigEndian.Uint32(b[5:]),
		block:    b[9], blocks: b[10], data: b[11], parity: b[12], index: b[13],
	}
	if s.blocks == 0 || s.block >= s.blocks || s.data == 0 || s.data > udpMaxBlockData ||
		int(s.index) >= int(s.data)+int(s.parity) || s.frameLen == 0 || s.frameLen > maxMessageSize {
		return shardHeader{}, nil, false
	}
	return s, b[shardHeaderSize:], true
}

// frameLayout returns how a frame of n bytes is cut: the shard size, the
// total number of data shards, the number of blocks and the data shards per
// block (the last block may hold fewer).
func frameLayout(n int) (shard, total, blocks, per int) {
	total = (n + udpShardSize - 1) / udpShardSize
	if total < 1 {
		total = 1
	}
	blocks = (total + udpMaxBlockData - 1) / udpMaxBlockData
	per = (total + blocks - 1) / blocks
	shard = (n + total - 1) / total
	return
}

// layoutFor recomputes the layout on the receiving side from the frame length,
// the shard size of the packet and the block count.
func layoutFor(frameLen, shard, blocks int) (total, per int, ok bool) {
	if shard <= 0 || blocks <= 0 {
		return 0, 0, false
	}
	total = (frameLen + shard - 1) / shard
	per = (total + blocks - 1) / blocks
	if per <= 0 || per > udpMaxBlockData || (blocks-1)*per >= total {
		return 0, 0, false
	}
	return total, per, true
}

func blockData(total, per, block int) int {
	n := total - block*per
	if n > per {
		n = per
	}
	return n
}

// parityFor returns the parity shards for a block of data shards at the
// given FEC level (parity per thousand data shards).
func parityFor(data, permille int) int {
	if permille <= 0 {
		return 0
	}
	p := (data*permille + 999) / 1000
	if p < 1 {
		p = 1
	}
	return p
}

// rsCache keeps one Reed-Solomon codec per (data, parity) shape.
type rsCache struct {
	mu sync.Mutex
	m  map[int]reedsolomon.Encoder
}

func (c *rsCache) get(data, parity int) (reedsolomon.Encoder, error) {
	key := data<<8 | parity
	c.mu.Lock()
	defer c.mu.Unlock()
	if enc, ok := c.m[key]; ok {
		return enc, nil
	}
	enc, err := reedsolomon.New(data, parity)
	if err != nil {
		return nil, err
	}
	if c.m == nil {
		c.m = make(map[int]reedsolomon.Encoder)
	}
	c.m[key] = enc
	return enc, nil
}

var sharedRS rsCache

// buildShardPackets cuts one frame into sealed datagrams with parity added at
// the given FEC level.
func buildShardPackets(u *udpCrypto, frameID uint32, frame []byte, permille int) ([][]byte, int, error) {
	shard, total, blocks, per := frameLayout(len(frame))
	var out [][]byte
	parityTotal := 0
	plain := make([]byte, shardHeaderSize+shard)
	for b := 0; b < blocks; b++ {
		data := blockData(total, per, b)
		parity := parityFor(data, permille)
		shards := make([][]byte, data+parity)
		for i := 0; i < data; i++ {
			s := make([]byte, shard)
			off := (b*per + i) * shard
			if off < len(frame) {
				copy(s, frame[off:])
			}
			shards[i] = s
		}
		for i := data; i < data+parity; i++ {
			shards[i] = make([]byte, shard)
		}
		if parity > 0 {
			enc, err := sharedRS.get(data, parity)
			if err != nil {
				return nil, 0, err
			}
			if err := enc.Encode(shards); err != nil {
				return nil, 0, err
			}
		}
		parityTotal += parity
		for i, s := range shards {
			shardHeader{
				frameID: frameID, frameLen: uint32(len(frame)),
				block: uint8(b), blocks: uint8(blocks), data: uint8(data), parity: uint8(parity), index: uint8(i),
			}.put(plain)
			copy(plain[shardHeaderSize:], s)
			out = append(out, u.seal(make([]byte, 0, len(dgram.Magic)+udpSeqSize+len(plain)+u.send.Overhead()), plain))
		}
	}
	return out, parityTotal, nil
}

// udpFlagRFI in MsgUDPOffer (byte 1) says the viewer sends MsgRFI and
// understands videoFlagRecovery; in MsgUDPAccept (byte 4) that the host
// accepts MsgRFI. Older peers send and read neither byte.
const udpFlagRFI = 1 << 0

func encodeUDPOffer(flags byte) []byte { return []byte{udpVersion, flags} }

func decodeUDPOffer(b []byte) (flags byte) {
	if len(b) >= 2 {
		return b[1]
	}
	return 0
}

func encodeUDPAccept(kind byte, port int, flags ...byte) []byte {
	b := []byte{udpVersion, kind, byte(port >> 8), byte(port)}
	if len(flags) > 0 && flags[0] != 0 {
		b = append(b, flags[0])
	}
	return b
}

func decodeUDPAccept(b []byte) (kind byte, port int, ok bool) {
	kind, port, _, ok = decodeUDPAcceptFlags(b)
	return
}

func decodeUDPAcceptFlags(b []byte) (kind byte, port int, flags byte, ok bool) {
	if len(b) < 4 || b[0] < 1 {
		return 0, 0, 0, false
	}
	if len(b) >= 5 {
		flags = b[4]
	}
	return b[1], int(b[2])<<8 | int(b[3]), flags, true
}

func encodeRFI(first, last uint32) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b, first)
	binary.BigEndian.PutUint32(b[4:], last)
	return b
}

func decodeRFI(b []byte) (first, last uint32, ok bool) {
	if len(b) < 8 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint32(b), binary.BigEndian.Uint32(b[4:]), true
}

// udpStats is the viewer's cumulative report (MsgUDPStats).
type udpStats struct {
	Shards    uint32 // datagrams with a valid shard
	Repaired  uint32 // frames that needed parity
	Lost      uint32 // frames given up
	Delivered uint32 // frames handed to the decoder
}

func (s udpStats) encode() []byte {
	b := make([]byte, 16)
	binary.BigEndian.PutUint32(b[0:], s.Shards)
	binary.BigEndian.PutUint32(b[4:], s.Repaired)
	binary.BigEndian.PutUint32(b[8:], s.Lost)
	binary.BigEndian.PutUint32(b[12:], s.Delivered)
	return b
}

func decodeUDPStats(b []byte) (udpStats, bool) {
	if len(b) < 16 {
		return udpStats{}, false
	}
	return udpStats{
		Shards:    binary.BigEndian.Uint32(b[0:]),
		Repaired:  binary.BigEndian.Uint32(b[4:]),
		Lost:      binary.BigEndian.Uint32(b[8:]),
		Delivered: binary.BigEndian.Uint32(b[12:]),
	}, true
}

func encodeU32(v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return b[:]
}

// pathOf returns the datagram path a stream connection carries, if any.
func pathOf(raw interface{}) dgram.Path {
	if p, ok := raw.(dgram.Provider); ok {
		if dp := p.DatagramPath(); dp != nil {
			return dp
		}
	}
	return nil
}
